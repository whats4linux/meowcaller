package meowcaller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/purpshell/meowcaller/signaling"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var (
	// ErrVoiceChatOver: no such voice chat was announced, or it has ended.
	ErrVoiceChatOver = errors.New("meowcaller: the voice chat is over")
	// ErrVoiceChatJoined: this client is in the voice chat, on its way in, or rung by it.
	ErrVoiceChatJoined = errors.New("meowcaller: the voice chat is a call of this client already")
)

// VoiceChatRefusedError is the server's refusal to let this client into a voice chat.
type VoiceChatRefusedError struct {
	Code string
}

func (e *VoiceChatRefusedError) Error() string {
	return "meowcaller: the server refused the voice chat: " + e.Code
}

const (
	// maxVoiceChats and voiceChatMaxAge bound the voice chats that are remembered. The
	// server does not tell about the end of one that we are not in every time.
	maxVoiceChats   = 256
	voiceChatMaxAge = 24 * time.Hour
	// voiceChatLobbyTimeout is how long the server may take to answer a lobby request.
	voiceChatLobbyTimeout = 10 * time.Second
	// A joined voice chat ends if it has people in it but no media after voiceChatMediaLooks
	// looks in a row, one every voiceChatMediaTick.
	voiceChatMediaTick  = 10 * time.Second
	voiceChatMediaLooks = 3
)

// voiceChat is a voice chat that somebody else started, as it was announced, or that this
// client started.
type voiceChat struct {
	signaling.VoiceChatAnnouncement
	heard time.Time
}

// voiceChatJoin is the state of a call that this client joined through the lobby.
type voiceChatJoin struct {
	stopWaiting context.CancelFunc // for the answer to the lobby request
	invited     bool               // somebody rang us meanwhile: no need of the lobby
	acceptID    string             // stanza ID of our <accept>
	refused     string             // the server's code for that accept
	watch       *time.Timer        // the next look of watchVoiceChatMedia
}

// JoinVoiceChat joins the running voice chat callID of a group without being rung by
// anybody in it. The server must have announced it to this client before, or this client
// started it and left it since. The call comes back connecting, like one that was answered.
// A refusal is a *VoiceChatRefusedError.
//
// NOT VALIDATED: no live server has answered a lobby request of ours.
func (c *Client) JoinVoiceChat(ctx context.Context, callID string) (*Call, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L101-L229
	return c.eng.joinVoiceChat(ctx, callID)
}

// VoiceChatRoster asks who is in the running voice chat callID, without joining it.
//
// NOT VALIDATED: no live server has answered a lobby request of ours.
func (c *Client) VoiceChatRoster(ctx context.Context, callID string) (GroupCallState, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L251-L271
	if err := c.eng.requireRawCallAdapter(); err != nil {
		return GroupCallState{}, err
	}
	chat, ok := c.eng.announcedVoiceChat(callID)
	if !ok {
		return GroupCallState{}, ErrVoiceChatOver
	}
	ctx, cancel := context.WithTimeout(ctx, voiceChatLobbyTimeout)
	defer cancel()
	update, err := c.eng.askLobby(ctx, chat, true)
	if err != nil {
		return GroupCallState{}, err
	}
	return groupCallStateFromUpdate(update), nil
}

// maxListedMembers is how many people an offer can name besides this client. A larger group
// is named by a hash of its members, which only a voice chat can do: nobody is asked in it.
const maxListedMembers = 31

// userLookup asks the server about users.
type userLookup func(context.Context, []types.JID) (map[types.JID]types.UserInfo, error)

// buildVoiceChatOffer builds the offer for the voice chat of a group of which targets are
// all the members. This account may be among them or not. It also returns the others.
func (e *engine) buildVoiceChatOffer(ctx context.Context, callID string, self, groupJID types.JID, targets []string, video bool) (waBinary.Node, []types.JID, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L36-L73
	if video {
		return waBinary.Node{}, nil, errors.New("meowcaller: a voice chat has no video")
	}
	members, err := voiceChatMemberLIDs(ctx, e.c.wa.Store.LIDs, e.c.wa.GetUserInfo, targets)
	if err != nil {
		return waBinary.Node{}, nil, err
	}
	members = slices.DeleteFunc(members, func(member types.JID) bool { return member == self.ToNonAD() })
	if len(members) == 0 {
		return waBinary.Node{}, nil, errors.New("meowcaller: a voice chat needs other members")
	}
	hash, err := signaling.VoiceChatMemberHash(append(slices.Clone(members), self))
	if err != nil {
		return waBinary.Node{}, nil, err
	}
	node, err := signaling.BuildVoiceChatOffer(signaling.VoiceChatOfferParams{
		CallID: callID, CallCreator: self, GroupJID: groupJID, MemberHash: hash,
	})
	return node, members, err
}

// voiceChatMemberLIDs gives the LIDs of all targets. It fails if one has none: a hash
// without them would be the hash of another group.
func voiceChatMemberLIDs(ctx context.Context, lids store.LIDStore, lookup userLookup, targets []string) ([]types.JID, error) {
	// Source of truth: https://github.com/vinikjkkj/wa-diff/blob/f8e885925a97eab03de64def34a0896e81dba310/files/WAWebVoipVoiceChatUtils.js
	members := make([]types.JID, len(targets))
	var numbers []types.JID
	for i, target := range targets {
		member, err := parseCallTarget(target)
		if err != nil {
			return nil, fmt.Errorf("meowcaller: member %d of the group: %w", i, err)
		}
		if members[i] = member.ToNonAD(); member.Server != types.HiddenUserServer {
			numbers = append(numbers, members[i])
		}
	}
	if len(numbers) == 0 {
		return members, nil
	}
	stored, err := lids.GetManyLIDsForPNs(ctx, numbers)
	if err != nil {
		return nil, fmt.Errorf("meowcaller: LIDs of the group: %w", err)
	}
	known := make(map[types.JID]types.JID, len(numbers))
	maps.Copy(known, stored)
	if unknown := slices.DeleteFunc(numbers, func(pn types.JID) bool { return !known[pn].IsEmpty() }); len(unknown) > 0 {
		info, err := lookup(ctx, unknown)
		if err != nil {
			return nil, fmt.Errorf("meowcaller: LIDs of the group: %w", err)
		}
		for pn, user := range info {
			known[pn] = user.LID
		}
	}
	for i, member := range members {
		if member.Server == types.HiddenUserServer {
			continue
		}
		if members[i] = known[member].ToNonAD(); members[i].IsEmpty() {
			return nil, fmt.Errorf("meowcaller: member %d of the group has no LID", i)
		}
	}
	return members, nil
}

// noteVoiceChat remembers the voice chat that an offer tells of. It does not matter
// whether that offer rings, is refused by the app or comes late.
func (e *engine) noteVoiceChat(ev *events.CallOffer) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	announced, ok := signaling.ParseVoiceChatOffer(ev.Data)
	if !ok {
		if ev.Data != nil && ev.Data.AttrGetter().OptionalString("is_call_ended") == "1" {
			e.forgetVoiceChat(ev.CallID)
		}
		return
	}
	e.rememberVoiceChat(announced)
}

// rememberVoiceChat keeps a voice chat as one that can be joined.
func (e *engine) rememberVoiceChat(announced signaling.VoiceChatAnnouncement) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	chat := voiceChat{VoiceChatAnnouncement: announced, heard: time.Now()}
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := e.voiceChatIndex(chat.CallID); i >= 0 {
		// Whoever tells of it later has no say in who started it, and where.
		chat.VoiceChatAnnouncement = e.voiceChats[i].VoiceChatAnnouncement
		e.voiceChats = slices.Delete(e.voiceChats, i, i+1)
	}
	if len(e.voiceChats) >= maxVoiceChats {
		e.voiceChats = slices.Delete(e.voiceChats, 0, 1)
	}
	e.voiceChats = append(e.voiceChats, chat)
}

// voiceChatIndex finds an announcement. The caller holds e.mu.
func (e *engine) voiceChatIndex(callID string) int {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L193-L199
	return slices.IndexFunc(e.voiceChats, func(chat voiceChat) bool { return chat.CallID == callID })
}

func (e *engine) announcedVoiceChat(callID string) (voiceChat, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L193-L199
	e.mu.Lock()
	defer e.mu.Unlock()
	i := e.voiceChatIndex(callID)
	if i < 0 || time.Since(e.voiceChats[i].heard) > voiceChatMaxAge {
		return voiceChat{}, false
	}
	return e.voiceChats[i], true
}

func (e *engine) forgetVoiceChat(callID string) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L201-L225
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := e.voiceChatIndex(callID); i >= 0 {
		e.voiceChats = slices.Delete(e.voiceChats, i, i+1)
	}
}

// onVoiceChatTerminate forgets a voice chat when the server or whoever started it ends it.
// Of anybody else a terminate only says that they are gone.
func (e *engine) onVoiceChatTerminate(ev *events.CallTerminate) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L201-L225
	chat, ok := e.announcedVoiceChat(ev.CallID)
	if ok && (ev.From == types.NewJID(ev.CallID, "call") || ev.From.ToNonAD() == chat.CallCreator.ToNonAD()) {
		e.forgetVoiceChat(ev.CallID)
	}
}

func (e *engine) joinVoiceChat(ctx context.Context, callID string) (*Call, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L126-L229
	if err := e.requireRawCallAdapter(); err != nil {
		return nil, err
	}
	self := e.c.wa.Store.GetLID()
	if self.IsEmpty() {
		return nil, errors.New("meowcaller: no own LID on this session")
	}
	chat, ok := e.announcedVoiceChat(callID)
	if !ok {
		return nil, ErrVoiceChatOver
	}
	waiting, stopWaiting := context.WithTimeout(ctx, voiceChatLobbyTimeout)
	defer stopWaiting()
	m, ok := e.beginVoiceChatJoin(chat, self, stopWaiting)
	if !ok {
		return nil, ErrVoiceChatJoined
	}
	update, err := e.askLobby(waiting, chat, false)
	if err == nil {
		update.Preliminary = true
		e.applyGroupUpdateFor(update, m.call)
	}
	if err = e.settleLobby(m, err); err != nil {
		return nil, err
	}
	if err = e.enterVoiceChat(ctx, m); err != nil {
		return nil, err
	}
	e.c.log.Info().Str("call_id", callID).Msg("voice chat joined")
	e.watchVoiceChatMedia(m, 0)
	return m.call, nil
}

// beginVoiceChatJoin registers the call before the server is asked, so that whatever comes
// for it before the answer finds it. ok is false if there is a call with that ID.
func (e *engine) beginVoiceChatJoin(chat voiceChat, self types.JID, stopWaiting context.CancelFunc) (m *engineCall, ok bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L126-L160
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.calls[chat.CallID] != nil {
		return nil, false
	}
	m = e.entry(chat.CallID)
	m.call = &Call{eng: e, id: chat.CallID, peer: chat.CallCreator, phase: CallPhaseConnecting}
	m.selfLID = self.String()
	m.peerLID = chat.CallCreator.String()
	m.creator = chat.CallCreator
	m.from = types.NewJID(chat.CallID, "call")
	m.direction = CallDirectionIncoming
	m.group = true
	m.inviteSelfDevice = groupCallDevice{
		JID: self, CapabilityVersion: 1,
		Capability: slices.Clone(signaling.CapabilityOffer),
	}
	m.join = &voiceChatJoin{stopWaiting: stopWaiting}
	m.acceptSent = true // enterVoiceChat sends it, or the call goes
	return m, true
}

// askLobby sends one lobby request and reads the answer.
func (e *engine) askLobby(ctx context.Context, chat voiceChat, rosterOnly bool) (groupCallUpdate, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L101-L200
	requestID := e.nextCallNodeID()
	node, err := signaling.BuildLobby(chat.CallID, chat.CallCreator, requestID, rosterOnly)
	if err != nil {
		return groupCallUpdate{}, err
	}
	ack, err := e.requestCall(ctx, node, requestID)
	if err != nil {
		return groupCallUpdate{}, fmt.Errorf("meowcaller: ask the lobby of the voice chat: %w", err)
	}
	update, err := signaling.ParseLobbyAck(ack, requestID, chat.CallID, chat.CallCreator)
	var refused *signaling.LobbyRefusedError
	switch {
	case errors.As(err, &refused):
		return groupCallUpdate{}, &VoiceChatRefusedError{Code: refused.Code}
	case err != nil:
		return groupCallUpdate{}, fmt.Errorf("meowcaller: answer of the lobby: %w", err)
	case !update.GroupJID.IsEmpty() && update.GroupJID != chat.GroupJID:
		return groupCallUpdate{}, errors.New("meowcaller: answer of the lobby: the voice chat is of another group")
	case len(update.Participants) == 0:
		e.forgetVoiceChat(chat.CallID)
		return groupCallUpdate{}, ErrVoiceChatOver
	}
	return groupCallUpdateFromSignaling(*update), nil
}

// settleLobby gives nil if the join goes on after the lobby request ended with err: the
// server let us in, or somebody rang us meanwhile. If not, the call is removed in the same
// moment, so that whoever rings us from now on makes a call of their own.
func (e *engine) settleLobby(m *engineCall, err error) error {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L257-L283
	e.mu.Lock()
	if err == nil || m.join.invited || e.calls[m.call.id] != m {
		e.mu.Unlock()
		return e.voiceChatGone(m)
	}
	delete(e.calls, m.call.id)
	clear(m.groupRawEpoch)
	e.mu.Unlock()
	var refused *VoiceChatRefusedError
	if !errors.As(err, &refused) {
		e.sendVoiceChatTerminate(m) // the server may have let us in
	}
	return err
}

// voiceChatGone is why the call of a join is over, or nil while it is not.
func (e *engine) voiceChatGone(m *engineCall) error {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L200-L229
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.calls[m.call.id] == m:
		return nil
	case m.join.refused != "":
		return &VoiceChatRefusedError{Code: m.join.refused}
	}
	return ErrVoiceChatOver
}

// enterVoiceChat accepts the call that the lobby, or an invitation, opened.
func (e *engine) enterVoiceChat(ctx context.Context, m *engineCall) error {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/676ebee3eca513b5348fab36cae5c560cc791238/datasheets/voip-group-invite-accept.md#L26-L45
	callID, creator := m.call.id, m.call.peer
	preaccept, err := signaling.BuildActiveGroupPreaccept(callID, creator, e.nextCallNodeID(), false)
	if err != nil {
		return err
	}
	acceptID := e.nextCallNodeID()
	accept, err := signaling.BuildActiveGroupAccept(callID, creator, acceptID, false)
	if err != nil {
		return err
	}
	e.mu.Lock()
	m.join.acceptID = acceptID
	e.mu.Unlock()
	for _, node := range []waBinary.Node{preaccept, accept} {
		if err = ctx.Err(); err == nil {
			err = e.transmitCallNode(ctx, node)
		}
		if gone := e.voiceChatGone(m); gone != nil {
			return gone
		}
		if err != nil {
			e.leaveVoiceChat(m, "join_failed")
			return fmt.Errorf("meowcaller: accept the voice chat: %w", err)
		}
	}
	e.mu.Lock()
	rekey, transactionID := false, uint32(0)
	if m.groupUpdate != nil {
		rekey, transactionID = m.groupUpdate.RekeyRequested, m.groupUpdate.TransactionID
	}
	e.mu.Unlock()
	if rekey {
		// We are in it: what the server asks for from here on does not depend on ctx.
		e.answerGroupRekey(context.WithoutCancel(ctx), callID, transactionID, m.call)
	}
	e.startAnsweredMedia(callID, m)
	return nil
}

// leaveVoiceChat ends the call of a join from this side.
func (e *engine) leaveVoiceChat(m *engineCall, reason string) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L257-L283
	if e.finishCallFor(m.call.id, reason, m.call) {
		e.sendVoiceChatTerminate(m)
	}
}

func (e *engine) sendVoiceChatTerminate(m *engineCall) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L257-L283
	callID := m.call.id
	term := signaling.BuildTerminate(&signaling.TerminateParams{
		CallID: callID, To: types.NewJID(callID, "call"), CallCreator: m.call.peer,
	})
	term.Attrs["id"] = e.nextCallNodeID()
	if err := e.transmitCallNode(context.Background(), term); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Msg("send terminate of a voice chat failed")
	}
}

// refuseVoiceChatAccept ends the voice chat whose accept went out as stanza acceptID: the
// server does not want us in it. It reports whether there is one.
func (e *engine) refuseVoiceChatAccept(acceptID, code string) bool {
	// ASSUMPTION: an error on the accept is final here. Of a call that rang it is not.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade/voice_chat.rs#L200-L229
	e.mu.Lock()
	var refused *engineCall
	for _, m := range e.calls {
		if acceptID != "" && m.join != nil && m.join.acceptID == acceptID {
			m.join.refused, refused = code, m
		}
	}
	e.mu.Unlock()
	if refused == nil {
		return false
	}
	e.c.log.Warn().Str("call_id", refused.call.id).Str("error_code", code).Msg("server refused to let us into the voice chat")
	e.leaveVoiceChat(refused, "server:"+code)
	return true
}

// offerOfJoinedVoiceChat takes an offer for a voice chat that this client is joining or in:
// it is no other call. An invitation while we wait for the lobby is a way in.
func (e *engine) offerOfJoinedVoiceChat(ev *events.CallOffer, roster *groupCallUpdate) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	e.mu.Lock()
	m, invited := e.inviteVoiceChatJoin(ev)
	e.mu.Unlock()
	if m != nil {
		e.takeVoiceChatOffer(m, invited, roster)
	}
	return m != nil
}

// inviteVoiceChatJoin finds the join that an offer is about and marks it if the offer lets
// us in. From then on the join does not fail for want of the lobby. The caller holds e.mu.
func (e *engine) inviteVoiceChatJoin(ev *events.CallOffer) (m *engineCall, invited bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	if m = e.calls[ev.CallID]; m == nil || m.join == nil {
		return nil, false
	}
	announced, _ := signaling.ParseVoiceChatOffer(ev.Data)
	m.join.invited = m.join.invited || announced.Joinable
	return m, announced.Joinable
}

func (e *engine) takeVoiceChatOffer(m *engineCall, invited bool, roster *groupCallUpdate) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	if roster != nil {
		e.applyGroupUpdateFor(*roster, m.call)
	}
	if invited {
		m.join.stopWaiting()
	}
}

// watchVoiceChatMedia ends a joined voice chat that has people in it but never gets the
// relay or the key it needs. It looks until the call is active, as media that has started may
// fail and wait for a better relay. silent counts the looks in a row that found nothing.
func (e *engine) watchVoiceChatMedia(m *engineCall, silent int) {
	// ASSUMPTION: whoever is in it, or the server, gives us both within seconds.
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/facade.rs#L2622
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.calls[m.call.id] != m || m.call.State() == CallPhaseActive {
		return
	}
	m.join.watch = time.AfterFunc(voiceChatMediaTick, func() {
		e.mu.Lock()
		waiting := e.calls[m.call.id] == m && !m.started && othersInVoiceChat(m)
		e.mu.Unlock()
		looks := 0
		if waiting {
			looks = silent + 1
		}
		if looks < voiceChatMediaLooks {
			e.watchVoiceChatMedia(m, looks)
			return
		}
		e.c.log.Warn().Str("call_id", m.call.id).Msg("joined voice chat got no media; leaving it")
		e.leaveVoiceChat(m, "join_timeout")
	})
}

// othersInVoiceChat tells whether anybody else is in the voice chat. The caller holds e.mu.
func othersInVoiceChat(m *engineCall) bool {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/65b1dbf33f365db7392e438c3e3bf3651decb6cf/datasheets/group-media-receive.md#L83-L100
	return m.groupUpdate != nil && slices.ContainsFunc(m.groupUpdate.Participants, func(p groupCallParticipant) bool {
		return (p.State == "" || p.State == "connected") && p.JID.ToNonAD() != m.inviteSelfDevice.JID.ToNonAD()
	})
}
