package signaling

import (
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// VoiceChatMemberHash is the hash of a group's members that stands for the list of them in
// the offer of a voice chat. members are all of them, this account included, by LID.
func VoiceChatMemberHash(members []types.JID) (string, error) {
	// Source of truth: https://github.com/vinikjkkj/wa-diff/blob/f8e885925a97eab03de64def34a0896e81dba310/files/WAWebPhashUtils.js
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L3-L23
	if len(members) == 0 {
		return "", errors.New("signaling: voice chat member hash: no members")
	}
	users := make([]string, len(members))
	for i, member := range members {
		if member.User == "" || member.Server != types.HiddenUserServer {
			return "", fmt.Errorf("signaling: voice chat member hash: member %d has no LID", i)
		}
		users[i] = member.ToNonAD().String()
	}
	slices.Sort(users)
	sum := sha1.Sum([]byte(strings.Join(slices.Compact(users), "")))
	return "1:" + base64.StdEncoding.EncodeToString(sum[:6]), nil
}

// VoiceChatOfferParams contains the wire inputs for starting the voice chat of a group
// without listing its members.
type VoiceChatOfferParams struct {
	CallID      string
	CallCreator types.JID // this device
	GroupJID    types.JID
	MemberHash  string // VoiceChatMemberHash
}

// BuildVoiceChatOffer builds the offer that starts the voice chat of a group of any size.
//
// NOT VALIDATED: no capture shows this offer and no live server has answered one of ours.
func BuildVoiceChatOffer(params VoiceChatOfferParams) (waBinary.Node, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L49-L125
	if params.CallID == "" || params.CallCreator.IsEmpty() || params.MemberHash == "" {
		return waBinary.Node{}, errors.New("signaling: build voice chat offer: incomplete identity")
	}
	if params.GroupJID.Server != types.GroupServer || params.GroupJID.User == "" {
		return waBinary.Node{}, errors.New("signaling: build voice chat offer: a voice chat belongs to a group")
	}
	users, err := buildGroupUsers([]GroupCallParticipant{{
		JID:     params.CallCreator.ToNonAD(),
		Devices: []GroupCallDevice{{JID: params.CallCreator, CapabilityVersion: 1, Capability: CapabilityOffer}},
	}}, params.CallCreator, false)
	if err != nil {
		return waBinary.Node{}, err
	}
	offer := offerAction("offer", params.CallID, params.CallCreator, []waBinary.Node{
		audioOpus("8000"), audioOpus("16000"),
		// ASSUMPTION: without a reason to be silent the offer rings the members. WA Web lets
		// an offer ring unless it has one of these reasons; lightweight does not stop it.
		// Baileys adds vc_init for that, whatsapp-rust sends none.
		// Source of truth: https://github.com/vinikjkkj/wa-diff/blob/f8e885925a97eab03de64def34a0896e81dba310/files/WAWebVoipCallOfferRingWindow.js
		{Tag: "silence", Attrs: waBinary.Attrs{"reason": "vc_init"}},
		{Tag: "net", Attrs: waBinary.Attrs{"medium": "3"}},
		{Tag: "group_info", Attrs: waBinary.Attrs{"phash": params.MemberHash}, Content: users},
	})
	offer.Attrs["group-jid"] = params.GroupJID
	offer.Attrs["lightweight"] = "1"
	return callWrap(types.NewJID(params.CallID, "call"), nil, offer), nil
}

// BuildLobby builds the request to be let into a running voice chat, or with rosterOnly the
// question who is in it.
//
// NOT VALIDATED: no live server has answered one of ours.
func BuildLobby(callID string, callCreator types.JID, requestID string, rosterOnly bool) (waBinary.Node, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L251-L271
	if callID == "" || callCreator.IsEmpty() || requestID == "" {
		return waBinary.Node{}, errors.New("signaling: build lobby: incomplete identity")
	}
	lobby := offerAction("lobby", callID, callCreator, nil)
	lobby.Content = nil
	if rosterOnly {
		lobby.Attrs["query"] = "1"
	}
	return callWrap(types.NewJID(callID, "call"), &requestID, lobby), nil
}

// LobbyRefusedError is the server's refusal of a lobby request.
type LobbyRefusedError struct {
	Code string
}

func (e *LobbyRefusedError) Error() string {
	return "signaling: server refused the lobby request: " + e.Code
}

// ParseLobbyAck reads who is in a voice chat from the answer to a lobby request. The error
// is a *LobbyRefusedError if the server refused. What an answer may leave out is taken as it
// was announced, and a relay that cannot be read yet as none: it comes once we are in.
//
// NOT VALIDATED: the shape of the answer comes from the reading of WA Web by whatsapp-rust.
func ParseLobbyAck(node *waBinary.Node, requestID, callID string, callCreator types.JID) (*GroupCallUpdate, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L273-L308
	if node == nil || node.Tag != "ack" {
		return nil, errors.New("signaling: parse lobby ack: no answer")
	}
	attrs := node.AttrGetter()
	from := attrs.OptionalJIDOrEmpty("from")
	if attrs.OptionalString("id") != requestID || !absentOr(attrs.OptionalString("class"), "call") ||
		!absentOr(attrs.OptionalString("type"), "lobby") || !from.IsEmpty() && from != types.NewJID(callID, "call") {
		return nil, errors.New("signaling: parse lobby ack: not the answer to this request")
	}
	switch code := attrs.OptionalString("error"); code {
	case "", "0", "207":
	default:
		return nil, &LobbyRefusedError{Code: code}
	}
	info, ok := node.GetOptionalChildByTag("group_info")
	if !ok {
		return nil, errors.New("signaling: parse lobby ack: no roster")
	}
	identity := info.AttrGetter()
	creator := identity.OptionalJIDOrEmpty("call-creator")
	if !absentOr(identity.OptionalString("call-id"), callID) || creator.Server == callCreator.Server && creator.User != callCreator.User {
		return nil, errors.New("signaling: parse lobby ack: the roster is of another call")
	}
	update := &GroupCallUpdate{CallID: callID, CallCreator: callCreator}
	if err := parseGroupInfo(&info, update, true); err != nil {
		return nil, err
	}
	if !absentOr(update.Media, "audio") || !update.GroupJID.IsEmpty() && update.GroupJID.Server != types.GroupServer {
		return nil, errors.New("signaling: parse lobby ack: not a voice chat")
	}
	if relay, ok := node.GetOptionalChildByTag("relay"); ok {
		if parsed, err := parseGroupRelay(&relay); err == nil {
			update.Relay = parsed
		}
	}
	return update, nil
}

func absentOr(got, want string) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/stanza/group_call/offers.rs#L280-L290
	return got == "" || got == want
}

// VoiceChatAnnouncement is what an offer says about somebody's voice chat.
type VoiceChatAnnouncement struct {
	CallID      string
	CallCreator types.JID
	GroupJID    types.JID
	// Joinable: somebody in it rings us, so that the offer itself can be accepted.
	Joinable bool
}

// ParseVoiceChatOffer reports whether an inbound offer is about a running voice chat.
func ParseVoiceChatOffer(offer *waBinary.Node) (VoiceChatAnnouncement, bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct/announcements.rs#L149-L199
	// Source of truth: https://github.com/vinikjkkj/wa-diff/blob/f8e885925a97eab03de64def34a0896e81dba310/files/WAWebVoipVoiceChatUtils.js
	if offer == nil || offer.Tag != "offer" || OfferHasVideo(offer) {
		return VoiceChatAnnouncement{}, false
	}
	attrs := offer.AttrGetter()
	if attrs.OptionalString("is_call_ended") == "1" || attrs.OptionalString("terminate_reason") != "" {
		return VoiceChatAnnouncement{}, false
	}
	marked := attrs.OptionalString("lightweight") == "1"
	if silence, ok := offer.GetOptionalChildByTag("silence"); ok {
		switch silence.AttrGetter().OptionalString("reason") {
		case "vc_init", "vc_wave", "vc_wave_all":
			marked = true
		}
	}
	chat := VoiceChatAnnouncement{
		CallID: attrs.OptionalString("call-id"), CallCreator: attrs.OptionalJIDOrEmpty("call-creator"),
		GroupJID: attrs.OptionalJIDOrEmpty("group-jid"), Joinable: attrs.OptionalString("joinable") == "1",
	}
	if info, ok := offer.GetOptionalChildByTag("group_info"); ok && chat.GroupJID.IsEmpty() {
		chat.GroupJID = info.AttrGetter().OptionalJIDOrEmpty("group-jid")
	}
	if !marked || chat.CallID == "" || chat.CallCreator.IsEmpty() || chat.GroupJID.Server != types.GroupServer {
		return VoiceChatAnnouncement{}, false
	}
	return chat, true
}
