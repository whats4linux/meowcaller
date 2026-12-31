package meowcaller

import (
	"context"
	"testing"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// joinWhile joins the call CID by link. early is what arrives before the server's answer,
// which has a relay.
func joinWhile(t *testing.T, early func(*engine)) (*engine, *Call) {
	t.Helper()
	eng, _, _ := testGroupEngine("EXISTING")
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: types.JID{User: "111", Device: 7, Server: types.HiddenUserServer}}, nil)
	recordNodes(eng)
	eng.requestCallNode = func(context.Context, waBinary.Node, string) (*waBinary.Node, error) {
		early(eng)
		return &waBinary.Node{
			Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "link_join"},
			Content: []waBinary.Node{
				{Tag: "group_info", Attrs: waBinary.Attrs{
					"call-id": "CID", "call-creator": creatorJID(), "media": "audio", "transaction-id": "5", "connected-limit": "32",
				}},
				{Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U", "participant_uuid": "P", "self_pid": "1"}, Content: []waBinary.Node{
					{Tag: "key", Content: []byte("key")},
				}},
			},
		}, nil
	}
	call, err := eng.joinPublicCallLink(context.Background(), "TOKEN", CallLinkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return eng, call
}

// The answer to a join is no roster yet, but its relay serves until a group update brings one.
func TestLinkJoinKeepsTheRelayOfItsAnswer(t *testing.T) {
	roster := upgradeNode("5", waBinary.Attrs{"av-upgradable": "1"}) // the same transaction, no relay
	for name, update := range map[string]struct{ early, late func(*engine) }{
		"update before the answer": {func(eng *engine) { eng.onUnknownCallEvent(roster) }, func(*engine) {}},
		"update after the answer":  {func(*engine) {}, func(eng *engine) { eng.onUnknownCallEvent(roster) }},
	} {
		eng, call := joinWhile(t, update.early)
		update.late(eng)
		m := eng.calls["CID"]
		if m == nil || m.groupUpdate == nil || len(m.groupUpdate.Participants) != 1 {
			t.Fatalf("%s: the roster of the update is missing", name)
		}
		if relay := m.groupUpdate.Relay; relay == nil || string(relay.Key) != "key" {
			t.Fatalf("%s: relay %+v, want that of the answer", name, relay)
		}
		eng.finishCall(call.ID(), "test")
	}
}

// An update that waited for the join counts in full, so an upgrade to video is not lost.
func TestLinkJoinLearnsOfAnEarlyUpgrade(t *testing.T) {
	eng, call := joinWhile(t, func(eng *engine) {
		eng.onUnknownCallEvent(upgradeNode("5", waBinary.Attrs{"av-upgrader": lid("222222222222222")}))
	})
	if !eng.calls["CID"].groupVideo {
		t.Fatal("the call counts as a voice call")
	}
	eng.finishCall(call.ID(), "test")
}

// The replay of an old join must not touch the call that took its place.
func TestStaleUpgradeLeavesTheNewCallAlone(t *testing.T) {
	eng, _, sent := testEngineWithGroupCall("audio")
	eng.applyGroupVideoUpgrade(groupCallUpdate{CallID: "CID", AVUpgraded: true}, &Call{})
	if eng.calls["CID"].groupVideo || len(*sent) != 0 {
		t.Fatal("the upgrade of another call was applied")
	}
}
