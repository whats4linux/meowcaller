package meowcaller

import (
	"context"
	"sync"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// inviteAck is the server's answer to an invitation as it comes: a roster without a
// transaction, a limit or states.
func inviteAck(info waBinary.Attrs, users ...waBinary.Node) *waBinary.Node {
	attrs := waBinary.Attrs{"call-id": "CID", "call-creator": creatorJID(), "media": "audio"}
	for key, value := range info {
		attrs[key] = value
	}
	return &waBinary.Node{
		Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": "INVITE"},
		Content: []waBinary.Node{{Tag: "group_info", Attrs: attrs, Content: users}},
	}
}

func rosterUser(user string, attrs waBinary.Attrs) waBinary.Node {
	all := waBinary.Attrs{"jid": lid(user)}
	for key, value := range attrs {
		all[key] = value
	}
	return waBinary.Node{Tag: "user", Attrs: all}
}

func activeDirectCall() (*engine, *Call, *engineCall) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls["CID"]
	m.selfLID, m.peerLID = "111111111111111:7@lid", "222222222222222:3@lid"
	m.localVideo, m.remoteVideo = false, false
	call.phase = CallPhaseActive
	return eng, call, m
}

func statesOf(t *testing.T, call *Call) map[types.JID]string {
	t.Helper()
	state, ok := call.GroupState()
	if !ok {
		t.Fatal("no roster")
	}
	states := make(map[types.JID]string)
	for _, participant := range state.Participants {
		if _, twice := states[participant.JID]; twice {
			t.Fatalf("%s is listed twice", participant.JID)
		}
		states[participant.JID] = participant.State
	}
	return states
}

func TestInviteAckKeepsTheDirectCall(t *testing.T) {
	self, peer, invited := lid("111111111111111"), lid("222222222222222"), lid("333")
	for name, users := range map[string][]waBinary.Node{
		"names everybody": {
			rosterUser(self.User, nil), rosterUser(peer.User, nil), rosterUser(invited.User, nil),
		},
		"names only who was invited": {rosterUser(invited.User, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			eng, call, m := activeDirectCall()
			sent := recordNodes(eng)
			call.setParticipantFlag(&call.mutes, false, types.EmptyJID, true)
			eng.onCallAck(inviteAck(nil, users...))

			states := statesOf(t, call)
			if len(states) != 3 || states[self] != participantStateConnected || states[peer] != participantStateConnected {
				t.Fatalf("roster %v, want us and the peer connected and one more", states)
			}
			if state, listed := states[invited]; !listed || state == participantStateConnected {
				t.Fatalf("roster %v, want the invited person, not connected", states)
			}
			if m.group || call.State() != CallPhaseActive {
				t.Fatalf("group %v, phase %d; the direct call has to go on", m.group, call.State())
			}
			if err := call.Hangup(); err != nil {
				t.Fatal(err)
			}
			if to := (*sent)[0].AttrGetter().JID("to"); to != peerJID() {
				t.Fatalf("hung up on %s, want the peer", to)
			}
		})
	}
}

func TestInviteAckGivesWayToTheRoster(t *testing.T) {
	eng, call, m := activeDirectCall()
	ack := inviteAck(nil, rosterUser("333", waBinary.Attrs{"error": "487"}))
	eng.onCallAck(ack)
	relay := &groupCallRelay{Key: []byte("key"), Tokens: [][]byte{[]byte("token")}}
	m.inviteRelay = relay

	update := groupCallUpdate{
		CallID: "CID", CallCreator: creatorJID(), TransactionID: 1, ConnectedLimit: 32, Media: "audio",
		Participants: []groupCallParticipant{
			{JID: lid("111111111111111"), State: "connected"},
			{JID: lid("222222222222222"), State: "connected"},
			{JID: lid("333"), State: "invited"},
		},
	}
	if !eng.applyGroupUpdate(update) {
		t.Fatal("the first roster was not applied")
	}
	if !m.group || m.groupUpdate == nil || m.groupUpdate.Relay == nil || string(m.groupUpdate.Relay.Key) != "key" {
		t.Fatalf("group %v, update %+v; want a group on the relay of the answer", m.group, m.groupUpdate)
	}
	if states := statesOf(t, call); states[lid("333")] != "invited" {
		t.Fatalf("roster %v, want the server's", states)
	}
	// A late answer changes nothing any more.
	eng.onCallAck(inviteAck(nil, rosterUser("444", nil)))
	if states := statesOf(t, call); len(states) != 3 || !m.group {
		t.Fatalf("roster %v after a late answer", states)
	}
}

// An answer that has a transaction and a limit is a roster like any other.
func TestCompleteInviteAckMakesAGroup(t *testing.T) {
	eng, call, m := activeDirectCall()
	eng.onCallAck(inviteAck(
		waBinary.Attrs{"transaction-id": "4", "connected-limit": "32"},
		rosterUser("111111111111111", waBinary.Attrs{"state": "connected"}),
		rosterUser("222222222222222", waBinary.Attrs{"state": "connected"}),
	))
	if !m.group || len(statesOf(t, call)) != 2 {
		t.Fatalf("group %v, want a group", m.group)
	}
}

func TestInviteAckKeepsItsRelay(t *testing.T) {
	eng, _, m := activeDirectCall()
	eng.applyInviteAck(groupCallUpdate{CallID: "CID", Media: "audio", Relay: &groupCallRelay{Key: []byte("first")}})
	eng.applyInviteAck(groupCallUpdate{CallID: "CID", Media: "audio"})
	if m.inviteRelay == nil || string(m.inviteRelay.Key) != "first" {
		t.Fatalf("relay %+v, want the one that came", m.inviteRelay)
	}
	for name, update := range map[string]groupCallUpdate{
		"unknown call": {CallID: "OTHER"}, "a roster": {CallID: "CID", TransactionID: 1, ConnectedLimit: 32},
	} {
		if eng.applyInviteAck(update) {
			t.Fatalf("%s was taken for the answer to an invitation", name)
		}
	}
}

func TestParticipantErrorStaysUntilTheStateChanges(t *testing.T) {
	_, call, _ := testGroupEngine("GROUP")
	set := func(transaction uint32, state string, code uint32) uint32 {
		t.Helper()
		call.setGroupState(GroupCallState{TransactionID: transaction, Participants: []GroupCallParticipant{
			{JID: lid("200"), State: state, Error: code}, {JID: lid("300"), State: "connected"},
		}})
		roster, _ := call.GroupState()
		if roster.Participants[1].Error != 0 {
			t.Fatal("somebody else got the error")
		}
		return roster.Participants[0].Error
	}
	for _, step := range []struct {
		name  string
		state string
		code  uint32
		want  uint32
	}{
		{"the answer gives no state", "", 487, 487},
		{"the first state", "invited", 0, 487},
		{"the same state", "invited", 0, 487},
		{"another error", "invited", 404, 404},
		{"another state", "ringing", 0, 0},
		{"back", "invited", 0, 0},
	} {
		t.Run(step.name, func(t *testing.T) {
			state, _ := call.GroupState()
			if got := set(state.TransactionID+1, step.state, step.code); got != step.want {
				t.Fatalf("error %d, want %d", got, step.want)
			}
		})
	}
	state, _ := call.GroupState()
	set(state.TransactionID+1, "", 487)
	if got := set(state.TransactionID+2, "connected", 0); got != 0 {
		t.Fatalf("error %d of somebody who is in the call", got)
	}
}

// TestRefusedInviteKeepsTheCall refuses an invitation while the call it is for goes on.
func TestRefusedInviteKeepsTheCall(t *testing.T) {
	refusal := func(id string) *waBinary.Node {
		return &waBinary.Node{
			Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": id, "error": "404"},
			Content: []waBinary.Node{{Tag: "error", Attrs: waBinary.Attrs{"call-id": "CID"}}},
		}
	}
	eng, call, m := activeDirectCall()
	m.offerID = "OFFER"
	eng.onCallAck(refusal("INVITE"))
	if call.State() != CallPhaseActive {
		t.Fatalf("phase %d after a refused invitation", call.State())
	}
	call.phase = CallPhaseCalling
	eng.onCallAck(refusal("OFFER"))
	if call.State() != CallPhaseEnded {
		t.Fatalf("phase %d after a refused offer", call.State())
	}
}

// recordNodes keeps the call stanzas the engine sends.
func recordNodes(eng *engine) *[]waBinary.Node {
	var mu sync.Mutex
	sent := new([]waBinary.Node)
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		mu.Lock()
		defer mu.Unlock()
		*sent = append(*sent, node)
		return nil
	}
	return sent
}
