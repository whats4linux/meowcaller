package meowcaller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func lid(user string) types.JID { return types.NewJID(user, types.HiddenUserServer) }

// muteReport is one call of an OnParticipantMute callback.
type muteReport struct {
	who   types.JID
	muted bool
}

func (r muteReport) String() string { return fmt.Sprintf("%s muted=%v", r.who, r.muted) }

func muteReports(call *Call) <-chan muteReport {
	reports := make(chan muteReport, 64)
	call.OnParticipantMute(func(who types.JID, muted bool) { reports <- muteReport{who, muted} })
	return reports
}

func noMuteReport(t *testing.T, what string, reports <-chan muteReport) {
	t.Helper()
	select {
	case r := <-reports:
		t.Fatalf("%s: reported %v", what, r)
	case <-time.After(20 * time.Millisecond):
	}
}

// groupMuteNode is a mute_v2 of a group call, as every other group control comes: from
// the call, with the participant named next to it.
func groupMuteNode(callID, state string, from, participant types.JID) *waBinary.Node {
	attrs := waBinary.Attrs{"from": from, "id": "MUTE"}
	if !participant.IsEmpty() {
		attrs["participant"] = participant
	}
	return &waBinary.Node{Tag: "call", Attrs: attrs, Content: []waBinary.Node{{
		Tag: "mute_v2", Attrs: waBinary.Attrs{"call-id": callID, "call-creator": lid("100"), "mute-state": state},
	}}}
}

func connectedRoster(transaction uint32, users ...types.JID) GroupCallState {
	state := GroupCallState{TransactionID: transaction}
	for _, user := range users {
		state.Participants = append(state.Participants, GroupCallParticipant{JID: user, State: "connected"})
	}
	return state
}

func TestParticipantMuteOfADirectCallIsThePeers(t *testing.T) {
	for name, newCall := range map[string]func() (*engine, *Call){
		"outgoing": testEngineWithOutgoingCall, "incoming": testEngineWithIncomingCall,
	} {
		t.Run(name, func(t *testing.T) {
			eng, call := newCall()
			call.peer = types.JID{User: "222222222222222", Device: 7, Server: types.HiddenUserServer}
			reports := muteReports(call)
			var plain []bool
			call.OnMuteState(func(muted bool) { plain = append(plain, muted) })
			for _, state := range []string{"1", "1", "0"} {
				if eng.onCallRaw(muteNode("CID", state)) {
					t.Fatal("mute_v2 was kept from upstream, which has to acknowledge it")
				}
			}
			waitFor(t, "muted", reports, muteReport{peerJID(), true})
			waitFor(t, "unmuted", reports, muteReport{peerJID(), false})
			noMuteReport(t, "a repeated state", reports)
			if fmt.Sprint(plain) != "[true true false]" {
				t.Fatalf("OnMuteState got %v, want every stanza", plain)
			}
		})
	}
}

func TestParticipantMuteOfAGroupNamesTheSender(t *testing.T) {
	callJID := types.NewJID("GROUP", "call")
	device := types.JID{User: "200", Device: 3, Server: types.HiddenUserServer}
	phone := types.NewJID("4900", types.DefaultUserServer)
	for _, tc := range []struct {
		name              string
		from, participant types.JID
		want              types.JID
	}{
		{"participant of the call", callJID, device, lid("200")},
		{"participant by phone number", callJID, phone, lid("200")},
		{"the device itself", device, types.EmptyJID, lid("200")},
		{"a device cannot speak for another", device, lid("300"), lid("200")},
		{"nobody named", callJID, types.EmptyJID, types.EmptyJID},
		{"not a user", callJID, types.NewJID("123", types.GroupServer), types.EmptyJID},
		{"another call", types.NewJID("OTHER", "call"), device, types.EmptyJID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, call, _ := testGroupEngine("GROUP")
			roster := connectedRoster(1, lid("100"), lid("200"), lid("300"))
			roster.Participants[1].PN = phone
			call.setGroupState(roster)
			reports := muteReports(call)
			plain := 0
			call.OnMuteState(func(bool) { plain++ })
			eng.onCallRaw(groupMuteNode("GROUP", "1", tc.from, tc.participant))
			if tc.want.IsEmpty() {
				noMuteReport(t, tc.name, reports)
			} else {
				waitFor(t, tc.name, reports, muteReport{tc.want, true})
			}
			if plain != 1 {
				t.Fatalf("OnMuteState fired %d times, want 1", plain)
			}
		})
	}
}

func TestParticipantMuteLeavesOutThisAccount(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	eng.c.wa = whatsmeow.NewClient(&store.Device{
		ID: &types.JID{User: "4911", Device: 5, Server: types.DefaultUserServer}, LID: lid("111"),
	}, waLog.Noop)
	call.setGroupState(connectedRoster(1, lid("111"), lid("200")))
	reports := muteReports(call)
	callJID := types.NewJID("GROUP", "call")
	for _, own := range []types.JID{
		{User: "111", Device: 9, Server: types.HiddenUserServer}, types.NewJID("4911", types.DefaultUserServer),
	} {
		eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, own))
	}
	eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, lid("200")))
	waitFor(t, "the other participant", reports, muteReport{lid("200"), true})
	noMuteReport(t, "our own devices", reports)
}

func TestParticipantMuteIgnoresWhatItCannotRead(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	reports := muteReports(call)
	eng.onCallRaw(muteNode("CID", ""))
	eng.onCallRaw(muteNode("CID", "2"))
	eng.onCallRaw(muteNode("", "1"))
	eng.onCallRaw(muteNode("OTHER", "1"))
	noMuteReport(t, "unreadable states", reports)
}

// TestParticipantMuteIsReplayedOutsideTheRegistration registers while it holds a lock the
// callback needs, as a user interface does.
func TestParticipantMuteIsReplayedOutsideTheRegistration(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.onCallRaw(muteNode("CID", "1"))
	var lock sync.Mutex
	reports := make(chan muteReport, 4)
	registered := make(chan struct{})
	go func() {
		defer close(registered)
		lock.Lock()
		defer lock.Unlock()
		call.OnParticipantMute(func(who types.JID, muted bool) {
			lock.Lock()
			defer lock.Unlock()
			reports <- muteReport{who, muted}
		})
	}()
	waitFor(t, "the registration", registered, struct{}{})
	waitFor(t, "the replay", reports, muteReport{peerJID(), true})

	second := muteReports(call)
	waitFor(t, "the replay for a new callback", second, muteReport{peerJID(), true})
	call.OnParticipantMute(nil)
	eng.onCallRaw(muteNode("CID", "0"))
	noMuteReport(t, "after the callback was removed", second)
	waitFor(t, "the state meanwhile", muteReports(call), muteReport{peerJID(), false})
}

// TestParticipantMuteAheadOfTheRoster is somebody who joins muted: the device says so
// before the server lists it, first by a phone number that only the roster can resolve.
func TestParticipantMuteAheadOfTheRoster(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	callJID := types.NewJID("GROUP", "call")
	phone := types.NewJID("4900", types.DefaultUserServer)
	eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, phone))
	call.setGroupState(connectedRoster(1, lid("100")))
	roster := connectedRoster(2, lid("100"), lid("200"))
	roster.Participants[1].PN = phone
	call.setGroupState(roster)
	waitFor(t, "once the roster knows the number", muteReports(call), muteReport{lid("200"), true})
}

func TestParticipantMuteEndsWithTheParticipation(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	callJID := types.NewJID("GROUP", "call")
	call.setGroupState(connectedRoster(1, lid("100"), lid("200"), lid("300")))
	reports := muteReports(call)
	eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, lid("200")))
	waitFor(t, "muted", reports, muteReport{lid("200"), true})
	eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, lid("300")))
	waitFor(t, "muted", reports, muteReport{lid("300"), true})

	left := connectedRoster(2, lid("100"), lid("200"), lid("300"))
	left.Participants[1].State = "terminate"
	call.setGroupState(left)
	waitFor(t, "left", reports, muteReport{lid("200"), false})
	call.setGroupState(connectedRoster(3, lid("100")))
	waitFor(t, "gone from the roster", reports, muteReport{lid("300"), false})
	call.setGroupState(connectedRoster(4, lid("100"), lid("200"), lid("300")))
	noMuteReport(t, "back, state unknown", reports)
	noMuteReport(t, "nothing left to replay", muteReports(call))
}

// TestParticipantMuteSurvivesTheUpgradeToAGroup adds somebody to a 1:1 call with a muted peer.
func TestParticipantMuteSurvivesTheUpgradeToAGroup(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	reports := muteReports(call)
	eng.onCallRaw(muteNode("CID", "1"))
	waitFor(t, "muted", reports, muteReport{peerJID(), true})
	call.setGroupState(connectedRoster(1, lid("111111111111111"), peerJID(), lid("300")))
	noMuteReport(t, "the upgrade", reports)
	waitFor(t, "still known", muteReports(call), muteReport{peerJID(), true})
}

func TestParticipantMuteCallbackMayUseTheCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	nested := make(chan muteReport, 4)
	call.OnParticipantMute(func(types.JID, bool) {
		_, _ = call.GroupState()
		_ = call.MediaStats()
		_ = call.AudioLevels()
		call.OnParticipantMute(func(who types.JID, muted bool) { nested <- muteReport{who, muted} })
	})
	done := make(chan struct{})
	go func() { defer close(done); eng.onCallRaw(muteNode("CID", "1")) }()
	waitFor(t, "the stanza", done, struct{}{})
	waitFor(t, "the callback it registered", nested, muteReport{peerJID(), true})
}

// TestParticipantMuteIsBounded floods a group call with senders that no roster lists.
func TestParticipantMuteIsBounded(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	callJID := types.NewJID("GROUP", "call")
	for i := range 3 * maxParticipantFlags {
		eng.onCallRaw(groupMuteNode("GROUP", "1", callJID, lid(fmt.Sprint(1000+i))))
	}
	call.mu.Lock()
	known := len(call.mutes.states)
	call.mu.Unlock()
	if known != maxParticipantFlags {
		t.Fatalf("%d states kept, want %d", known, maxParticipantFlags)
	}
	eng.onCallRaw(groupMuteNode("GROUP", "0", callJID, lid("1000")))
	call.mu.Lock()
	defer call.mu.Unlock()
	if call.mutes.states[lid("1000")] {
		t.Fatal("a known state no longer changes")
	}
}

// TestParticipantMuteEndsOnTheLastState registers while states come in. Whatever the
// order, the last thing a callback hears is the last state, and nothing twice in a row.
func TestParticipantMuteEndsOnTheLastState(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	reports := make(chan bool, 256)
	var senders sync.WaitGroup
	senders.Go(func() {
		for i := range 50 {
			eng.onCallRaw(muteNode("CID", fmt.Sprint(i%2)))
		}
	})
	senders.Go(func() {
		call.OnParticipantMute(func(_ types.JID, muted bool) { reports <- muted })
	})
	senders.Wait()
	for deadline := time.Now().Add(5 * time.Second); !muteReportsDone(call); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("reports never came to rest")
		}
	}
	close(reports)
	var got []bool
	for muted := range reports {
		if len(got) > 0 && muted == got[len(got)-1] {
			t.Fatalf("reported muted=%v twice in a row after %v", muted, got)
		}
		got = append(got, muted)
	}
	if len(got) == 0 || !got[len(got)-1] {
		t.Fatalf("reported %v, want muted as the last", got)
	}
}

// muteReportsDone tells whether the callback has heard the peer's state and returned.
func muteReportsDone(call *Call) bool {
	call.mu.Lock()
	told, heard := call.mutes.told[peerJID()]
	done := heard && told == call.mutes.states[peerJID()]
	call.mu.Unlock()
	call.notifyMu.Lock()
	defer call.notifyMu.Unlock()
	return done && !call.notifyRunning
}

// A repeated offer puts another call in the place of the first, at any time.
func TestParticipantStatesWhileTheCallIsReplaced(t *testing.T) {
	eng, _, m := activeDirectCall()
	stanza := func(tag string, attrs waBinary.Attrs) *waBinary.Node {
		attrs["call-id"], attrs["call-creator"] = "CID", creatorJID()
		return &waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"from": peerJID()}, Content: []waBinary.Node{{Tag: tag, Attrs: attrs}}}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			eng.mu.Lock()
			m.call = &Call{eng: eng, id: "CID", peer: peerJID(), phase: CallPhaseRinging}
			eng.mu.Unlock()
		}
	})
	wg.Go(func() {
		for range 200 {
			eng.onCallRaw(stanza("mute_v2", waBinary.Attrs{"mute-state": "1"}))
			eng.onCallRaw(stanza("interruption", waBinary.Attrs{"state": "begin"}))
		}
	})
	wg.Wait()
}
