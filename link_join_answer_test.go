package meowcaller

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// linkEngine is an engine whose call links are answered with payload. early is what arrives
// before that answer.
func linkEngine(t *testing.T, early func(*engine), payload ...waBinary.Node) *engine {
	t.Helper()
	eng, _, _ := testGroupEngine("EXISTING")
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: types.JID{User: "111", Device: 7, Server: types.HiddenUserServer}}, nil)
	recordNodes(eng)
	eng.requestCallNode = func(context.Context, waBinary.Node, string) (*waBinary.Node, error) {
		early(eng)
		return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "link_join"}, Content: payload}, nil
	}
	return eng
}

// joinWhile joins the call CID by link. early is what arrives before the server's answer,
// which has a relay.
func joinWhile(t *testing.T, early func(*engine)) (*engine, *Call) {
	t.Helper()
	eng := linkEngine(t, early,
		waBinary.Node{Tag: "group_info", Attrs: waBinary.Attrs{
			"call-id": "CID", "call-creator": creatorJID(), "media": "audio", "transaction-id": "5", "connected-limit": "32",
		}},
		waBinary.Node{Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U", "participant_uuid": "P", "self_pid": "1"}, Content: []waBinary.Node{
			{Tag: "key", Content: []byte("key")},
		}},
	)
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

// A link that is dead can be told from one that lets nobody else in.
func TestClientTellsWhyALinkWasRefused(t *testing.T) {
	eng, _, _ := testGroupEngine("EXISTING")
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: types.JID{User: "111", Device: 7, Server: types.HiddenUserServer}}, nil)
	eng.requestCallNode = func(_ context.Context, node waBinary.Node, _ string) (*waBinary.Node, error) {
		return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": node.GetChildren()[0].Tag, "error": "404"}}, nil
	}
	const token = "AbCdEfGhIjKlMnOpQr_-12"
	for name, ask := range map[string]func() error{
		"create":  func() error { _, err := eng.c.CreateCallLink(t.Context(), CallLinkOptions{}); return err },
		"preview": func() error { _, err := eng.c.PreviewCallLink(t.Context(), token, CallLinkOptions{}); return err },
		"join":    func() error { _, err := eng.c.JoinCallLink(t.Context(), token, CallLinkOptions{}); return err },
	} {
		var refused *CallLinkRefusedError
		if err := ask(); !errors.As(err, &refused) || refused.Code != "404" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(eng.calls) != 1 || eng.pendingLinkJoins != 0 {
		t.Fatalf("%d calls, %d joins after refusals", len(eng.calls), eng.pendingLinkJoins)
	}
}

// The call ends before the server's answer, or while what came before the answer is applied.
func TestLinkJoinOfACallThatEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		early  func(*engine)
		logged string // when the call ends, "" for before the answer
	}{
		"before the answer": {early: func(eng *engine) { eng.finishCall("CID", "terminated") }},
		"after the answer":  {early: func(eng *engine) { eng.onUnknownCallEvent(upgradeNode("5", waBinary.Attrs{})) }, logged: "group update installed"},
	} {
		eng := linkEngine(t, tc.early, waBinary.Node{Tag: "group_info", Attrs: waBinary.Attrs{
			"call-id": "CID", "call-creator": creatorJID(), "media": "audio", "transaction-id": "5", "connected-limit": "32",
		}})
		if tc.logged != "" {
			eng.c.log = zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, msg string) {
				if msg == tc.logged {
					eng.finishCall("CID", "terminated")
				}
			}))
		}
		if _, err := eng.joinPublicCallLink(t.Context(), "TOKEN", CallLinkOptions{}); !errors.Is(err, ErrCallLinkJoinEnded) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The room's own updates have transactions, the group update that admits us counts others.
func TestAdmissionEndsTheWaitingRoom(t *testing.T) {
	room := func(transaction string) waBinary.Node {
		return waBinary.Node{Tag: "waiting_room", Attrs: waBinary.Attrs{
			"call-id": "CID", "call-creator": creatorJID(), "link-token": "TOKEN", "media": "audio", "enabled": "1", "transaction-id": transaction,
		}}
	}
	eng := linkEngine(t, func(*engine) {}, room("1"))
	call, err := eng.joinPublicCallLink(t.Context(), "TOKEN", CallLinkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.finishCall("CID", "test")
	var told []bool
	call.OnWaitingRoomState(func(state WaitingRoomState) { told = append(told, state.InWaitingRoom) })
	update := func(transaction string) {
		eng.onUnknownCallEvent(&waBinary.Node{
			Tag: "call", Attrs: waBinary.Attrs{"from": types.NewJID("CID", "call"), "id": "ROOM"},
			Content: []waBinary.Node{{
				Tag: "waiting_room_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": creatorJID()},
				Content: []waBinary.Node{room(transaction)},
			}},
		})
	}
	update("4")
	if state, _ := call.WaitingRoomState(); !state.InWaitingRoom || state.TransactionID != 4 {
		t.Fatalf("%+v while we wait", state)
	}
	eng.onUnknownCallEvent(upgradeNode("5", waBinary.Attrs{}))
	if state, _ := call.WaitingRoomState(); state.InWaitingRoom || call.State() != CallPhaseConnecting {
		t.Fatalf("%+v in phase %v once admitted", state, call.State())
	}
	update("6")
	// An update that was read before we were admitted and is stored after.
	call.setWaitingRoomState(WaitingRoomState{InWaitingRoom: true, TransactionID: 7})
	if state, _ := call.WaitingRoomState(); state.InWaitingRoom || state.TransactionID != 7 {
		t.Fatalf("%+v: back in the waiting room", state)
	}
	if !slices.Equal(told, []bool{true, true, false, false, false}) {
		t.Fatalf("told %v", told)
	}
}
