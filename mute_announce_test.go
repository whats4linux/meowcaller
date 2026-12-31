package meowcaller

import (
	"testing"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// mutesIn returns the microphone states among sent, checking where they go.
func mutesIn(t *testing.T, sent []waBinary.Node, callID string) (states []string) {
	t.Helper()
	for _, node := range sent {
		action := node.GetChildren()[0]
		if action.Tag != "mute_v2" {
			continue
		}
		if to := node.AttrGetter().JID("to"); to != types.NewJID(callID, "call") {
			t.Fatalf("mute_v2 to %s, want the group call", to)
		}
		states = append(states, action.AttrGetter().String("mute-state"))
	}
	return states
}

func rosterUpdate(transaction uint32, connected ...string) groupCallUpdate {
	update := groupCallUpdate{CallID: "GROUP", CallCreator: lid("100"), TransactionID: transaction, ConnectedLimit: 32, Media: "audio"}
	for _, user := range connected {
		update.Participants = append(update.Participants, groupCallParticipant{JID: lid(user), State: "connected"})
	}
	return update
}

func TestGroupCallAnnouncesOurMicrophone(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: lid("111")}, waLog.Noop)
	sent := recordNodes(eng)
	want := func(step string, states ...string) {
		t.Helper()
		got := mutesIn(t, *sent, "GROUP")
		if len(got) != len(states) {
			t.Fatalf("%s: announced %v, want %v", step, got, states)
		}
		for i := range got {
			if got[i] != states[i] {
				t.Fatalf("%s: announced %v, want %v", step, got, states)
			}
		}
		*sent = nil
	}

	eng.announceMuteToGroup("GROUP", call)
	want("still ringing")
	eng.applyGroupUpdate(rosterUpdate(1, "111", "100"))
	want("a roster while ringing")

	call.setPhase(CallPhaseActive)
	eng.announceMuteToGroup("GROUP", call)
	want("active", "0")
	if err := call.SetMuted(true); err != nil {
		t.Fatal(err)
	}
	want("muted", "1")

	eng.applyGroupUpdate(rosterUpdate(2, "111", "100", "200"))
	want("somebody joined", "1")
	eng.applyGroupUpdate(rosterUpdate(3, "111", "100", "200"))
	want("nobody new")
	eng.applyGroupUpdate(rosterUpdate(4, "111", "200"))
	want("somebody left")
	eng.applyGroupUpdate(rosterUpdate(4, "111", "200", "300"))
	want("an old roster")

	invited := rosterUpdate(5, "111", "200")
	invited.Participants = append(invited.Participants, groupCallParticipant{JID: lid("300"), State: "invited"})
	eng.applyGroupUpdate(invited)
	want("somebody invited")
	eng.applyGroupUpdate(rosterUpdate(6, "111", "200", "300"))
	want("the invited one joined", "1")

	eng.applyGroupUpdate(rosterUpdate(7, "200", "300"))
	eng.applyGroupUpdate(rosterUpdate(8, "111", "200", "300"))
	want("only we came back")

	_ = call.Hangup()
	*sent = nil
	eng.announceMuteToGroup("GROUP", call)
	want("after the end")
}

// A direct call that turns into a group tells everybody, as the newcomer knows nothing yet.
func TestDirectCallThatBecomesAGroupAnnouncesOurMicrophone(t *testing.T) {
	eng, call, _ := activeDirectCall()
	sent := recordNodes(eng)
	eng.announceMuteToGroup("CID", call)
	if len(*sent) != 0 {
		t.Fatal("a direct call was announced like a group")
	}
	update := rosterUpdate(1, "111111111111111", "222222222222222", "333")
	update.CallID = "CID"
	eng.applyGroupUpdate(update)
	if states := mutesIn(t, *sent, "CID"); len(states) != 1 || states[0] != "0" {
		t.Fatalf("announced %v, want one 0", states)
	}
}

func TestMuteRequestIsNoState(t *testing.T) {
	for name, attrs := range map[string]waBinary.Attrs{
		"alone":        {"request-state": "1"},
		"with a state": {"request-state": "1", "mute-state": "1"},
	} {
		for _, group := range []bool{false, true} {
			eng, call, m := activeDirectCall()
			m.group = group
			m.peerMuted = true
			call.OnMuteState(func(muted bool) { t.Errorf("%s: OnMuteState(%v)", name, muted) })
			call.OnParticipantMute(func(who types.JID, muted bool) { t.Errorf("%s: %s muted %v", name, who, muted) })
			node := waBinary.Attrs{"call-id": "CID", "call-creator": creatorJID()}
			for key, value := range attrs {
				node[key] = value
			}
			eng.onCallRaw(&waBinary.Node{
				Tag:     "call",
				Attrs:   waBinary.Attrs{"from": lid("222222222222222"), "id": "X"},
				Content: []waBinary.Node{{Tag: "mute_v2", Attrs: node}},
			})
			if !m.peerMuted {
				t.Errorf("%s: the peer counts as unmuted", name)
			}
		}
	}
}
