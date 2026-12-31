package meowcaller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/purpshell/meowcaller/signaling"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// lidTable is a LID store that knows these phone numbers.
type lidTable struct {
	store.LIDStore
	known map[types.JID]types.JID
	err   error
}

func (l lidTable) GetManyLIDsForPNs(_ context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	found := map[types.JID]types.JID{}
	for _, pn := range pns {
		if lid, ok := l.known[pn]; ok {
			found[pn] = lid
		}
	}
	return found, l.err
}

// vcMembers are count members of a group, by LID.
func vcMembers(count int) (targets []string, lids []types.JID) {
	for i := range count {
		lid := types.NewJID(strconv.Itoa(500000+i), types.HiddenUserServer)
		targets, lids = append(targets, lid.String()), append(lids, lid)
	}
	return targets, lids
}

func TestStartVoiceChatOfALargeGroup(t *testing.T) {
	s := newVoiceChatServer(t)
	targets, lids := vcMembers(99)
	want, err := signaling.VoiceChatMemberHash(append(lids, vcSelf))
	if err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string][]string{
		"the others":           targets,
		"this account, too":    append(slices.Clone(targets), vcSelf.String()),
		"somebody named twice": append(slices.Clone(targets), targets[0]),
	} {
		s.nodes, s.sent = nil, nil
		call, err := s.c.GroupCallWithOptions(t.Context(), list, GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.wantActions(t, "offer") // no look at anybody's devices either: this client is offline
		offer := s.nodes[0].GetChildren()[0]
		info := offer.GetChildByTag("group_info")
		if s.nodes[0].Attrs["id"] == "" || offer.Attrs["group-jid"] != vcGroup || offer.Attrs["lightweight"] != "1" || info.Attrs["phash"] != want {
			t.Fatalf("%s: offer = %v", name, offer)
		}
		// Nobody was asked, so nobody is shown as being asked.
		if state, ok := call.GroupState(); ok {
			t.Fatalf("%s: state = %+v", name, state)
		}
		m := s.lookup(call.ID())
		if call.State() != CallPhaseCalling || m == nil || !m.group || m.direction != CallDirectionOutgoing || m.creator != vcSelf {
			t.Fatalf("%s: %+v", name, m)
		}
		// 412: the hash does not fit the group as the server knows it.
		var reason string
		call.OnEnd(func(r string) { reason = r })
		s.onCallAck(&waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": s.nodes[0].Attrs["id"], "error": "412"}})
		if reason != "server:412" {
			t.Fatalf("%s: ended with %q", name, reason)
		}
	}
}

// Whoever starts it is in it alone at first, and the server says so.
func TestStartedVoiceChatIsAnswered(t *testing.T) {
	s := newVoiceChatServer(t)
	targets, _ := vcMembers(40)
	call, err := s.c.GroupCallWithOptions(t.Context(), targets, GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true})
	if err != nil {
		t.Fatal(err)
	}
	info := vcRoster("", vcSelf)
	info.Attrs["call-id"], info.Attrs["call-creator"] = call.ID(), vcSelf
	delete(info.Attrs, "media")
	s.onCallAck(&waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": s.nodes[0].Attrs["id"]}, Content: []waBinary.Node{info}})
	if state, ok := call.GroupState(); !ok || len(state.Participants) != 1 || call.State() == CallPhaseEnded {
		t.Fatalf("%v %+v", call.State(), state)
	}
	s.finishCall(call.ID(), "test")
}

func TestStartVoiceChatOfALargeGroupFails(t *testing.T) {
	targets, _ := vcMembers(40)
	for name, tc := range map[string]struct {
		targets []string
		opts    GroupCallOptions
		send    error
	}{
		"no group":        {targets, GroupCallOptions{VoiceChat: true}, nil},
		"not a group":     {targets, GroupCallOptions{VoiceChat: true, GroupJID: "1@lid"}, nil},
		"video":           {targets, GroupCallOptions{VoiceChat: true, GroupJID: vcGroup.String(), Video: true}, nil},
		"a call":          {targets, GroupCallOptions{GroupJID: vcGroup.String()}, nil},
		"an empty member": {append(slices.Clone(targets), " "), GroupCallOptions{VoiceChat: true, GroupJID: vcGroup.String()}, nil},
		"a server":        {append(slices.Clone(targets), "@lid"), GroupCallOptions{VoiceChat: true, GroupJID: vcGroup.String()}, nil},
		"not sent":        {targets, GroupCallOptions{VoiceChat: true, GroupJID: vcGroup.String()}, errors.New("offline")},
	} {
		s := newVoiceChatServer(t)
		s.sendCallNode = func(context.Context, waBinary.Node) error { return tc.send }
		if _, err := s.c.GroupCallWithOptions(t.Context(), tc.targets, tc.opts); err == nil {
			t.Errorf("%s: placed", name)
		}
		if len(s.calls) != 0 {
			t.Errorf("%s: a call is left", name)
		}
	}
}

// Members are asked for once, together: one query each would be a hundred.
func TestVoiceChatMemberLIDs(t *testing.T) {
	pn := func(user string) types.JID { return types.NewJID(user, types.DefaultUserServer) }
	lid := func(user string) types.JID { return types.NewJID(user, types.HiddenUserServer) }
	known := lidTable{known: map[types.JID]types.JID{pn("1"): lid("11")}}
	var asked [][]types.JID
	lookup := func(info map[types.JID]types.UserInfo, err error) userLookup {
		asked = nil
		return func(_ context.Context, jids []types.JID) (map[types.JID]types.UserInfo, error) {
			asked = append(asked, jids)
			return info, err
		}
	}
	targets := []string{"9@lid", "1", "2@s.whatsapp.net", "+3"}
	answer := map[types.JID]types.UserInfo{pn("2"): {LID: lid("22")}, pn("3"): {LID: lid("33")}}
	got, err := voiceChatMemberLIDs(t.Context(), known, lookup(answer, nil), targets)
	if want := []types.JID{lid("9"), lid("11"), lid("22"), lid("33")}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v, %v", got, err)
	}
	if len(asked) != 1 || !slices.Equal(asked[0], []types.JID{pn("2"), pn("3")}) {
		t.Fatalf("asked for %v", asked)
	}
	if _, err = voiceChatMemberLIDs(t.Context(), known, lookup(nil, nil), []string{"9@lid", "1"}); err != nil || len(asked) != 0 {
		t.Fatalf("%v, asked for %v", err, asked)
	}
	delete(answer, pn("3"))
	if _, err = voiceChatMemberLIDs(t.Context(), known, lookup(answer, nil), targets); err == nil {
		t.Fatal("a member without a LID was left out")
	}
	broken := errors.New("offline")
	if _, err = voiceChatMemberLIDs(t.Context(), known, lookup(nil, broken), targets); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if _, err = voiceChatMemberLIDs(t.Context(), lidTable{err: broken}, lookup(answer, nil), targets); !errors.Is(err, broken) {
		t.Fatal(err)
	}
}

// Up to 31 others are named in the offer, as live servers have accepted it. For that their
// devices are looked up, which fails here.
func TestVoiceChatOfASmallGroupNamesItsMembers(t *testing.T) {
	s := newVoiceChatServer(t)
	targets, _ := vcMembers(maxListedMembers)
	_, err := s.c.GroupCallWithOptions(t.Context(), targets, GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true})
	if err == nil || !strings.Contains(err.Error(), "device discovery") {
		t.Fatal(err)
	}
	s.wantActions(t)
}

func TestVoiceChatByGroupID(t *testing.T) {
	s := newVoiceChatServer(t)
	_, lids := vcMembers(99)
	want, err := signaling.VoiceChatMemberHash(append(lids, vcSelf))
	if err != nil {
		t.Fatal(err)
	}
	info := &types.GroupInfo{}
	for _, lid := range append(lids, vcSelf.ToNonAD()) {
		info.Participants = append(info.Participants, types.GroupParticipant{JID: lid, LID: lid})
	}
	s.c.getGroupInfo = func(context.Context, types.JID) (*types.GroupInfo, error) { return info, nil }
	if _, err := s.c.GroupCallByIDWithOptions(t.Context(), vcGroup.User, GroupCallOptions{}); err == nil {
		t.Fatal("a call to a hundred people was placed")
	}
	if _, err := s.c.GroupCallByIDWithOptions(t.Context(), vcGroup.User, GroupCallOptions{VoiceChat: true}); err != nil {
		t.Fatal(err)
	}
	s.wantActions(t, "offer")
	if got := s.nodes[0].GetChildByTag("offer", "group_info").Attrs["phash"]; got != want {
		t.Fatalf("hash %v, want %v", got, want)
	}
}

// The other side of a voice chat is somebody else, wherever this account is in the list.
func TestVoiceChatOfALargeGroupIsWithOthers(t *testing.T) {
	s := newVoiceChatServer(t)
	targets, lids := vcMembers(40)
	opts := GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true}
	call, err := s.c.GroupCallWithOptions(t.Context(), append([]string{vcSelf.ToNonAD().String()}, targets...), opts)
	if err != nil {
		t.Fatal(err)
	}
	if call.Peer() != lids[0] {
		t.Fatalf("the call is with %s", call.Peer())
	}
	if _, err := s.c.GroupCallWithOptions(t.Context(), slices.Repeat([]string{vcSelf.String()}, 40), opts); err == nil {
		t.Fatal("a voice chat of nobody else was started")
	}
}

// A voice chat of our own also goes on without us, and can be joined again until it is over.
func TestJoinOwnVoiceChatAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
			callID, _ := s.nodes[0].GetChildren()[0].Attrs["call-id"].(string)
			roster := vcRoster("", vcCreator)
			roster.Attrs["call-id"], roster.Attrs["call-creator"] = callID, vcSelf
			ack := vcLobbyAck(id)
			ack.Attrs["from"], ack.Content = types.NewJID(callID, "call"), []waBinary.Node{roster}
			return ack, nil
		}
		targets, _ := vcMembers(maxListedMembers + 1)
		call, err := s.c.GroupCallWithOptions(t.Context(), targets, GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.c.JoinVoiceChat(t.Context(), call.ID()); !errors.Is(err, ErrVoiceChatJoined) {
			t.Fatalf("while we are in it: %v", err)
		}
		if err = call.Hangup(); err != nil {
			t.Fatal(err)
		}
		again, err := s.c.JoinVoiceChat(t.Context(), call.ID())
		if err != nil {
			t.Fatal(err)
		}
		if again.ID() != call.ID() || again.Peer() != vcSelf || again.State() != CallPhaseConnecting {
			t.Fatalf("%s of %s: %v", again.ID(), again.Peer(), again.State())
		}
		s.wantActions(t, "offer", "terminate", "lobby", "preaccept", "accept")
		s.finishCall(call.ID(), "test")
		s.onVoiceChatTerminate(&events.CallTerminate{BasicCallMeta: types.BasicCallMeta{From: types.NewJID(call.ID(), "call"), CallID: call.ID(), CallCreator: vcSelf}})
		if _, err = s.c.JoinVoiceChat(t.Context(), call.ID()); !errors.Is(err, ErrVoiceChatOver) {
			t.Fatalf("once it is over: %v", err)
		}
	})
}

// Nobody heard of a voice chat whose offer did not go out.
func TestOwnVoiceChatThatWasNotSent(t *testing.T) {
	s := newVoiceChatServer(t)
	targets, _ := vcMembers(maxListedMembers + 1)
	s.sendCallNode = func(context.Context, waBinary.Node) error { return errors.New("offline") }
	if _, err := s.c.GroupCallWithOptions(t.Context(), targets, GroupCallOptions{GroupJID: vcGroup.String(), VoiceChat: true}); err == nil {
		t.Fatal("placed")
	}
	if len(s.voiceChats) != 0 {
		t.Fatalf("%+v", s.voiceChats)
	}
}
