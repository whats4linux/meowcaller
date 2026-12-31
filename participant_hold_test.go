package meowcaller

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func holdNode(callID string, from, participant types.JID, attrs waBinary.Attrs) *waBinary.Node {
	action := waBinary.Attrs{"call-id": callID, "call-creator": creatorJID()}
	for key, value := range attrs {
		action[key] = value
	}
	call := waBinary.Attrs{"from": from, "id": "HOLD"}
	if !participant.IsEmpty() {
		call["participant"] = participant
	}
	return &waBinary.Node{Tag: "call", Attrs: call, Content: []waBinary.Node{{Tag: "interruption", Attrs: action}}}
}

func holdReports(call *Call) <-chan muteReport {
	reports := make(chan muteReport, 64)
	call.OnHold(func(who types.JID, held bool) { reports <- muteReport{who, held} })
	return reports
}

func TestHoldOfADirectCallIsThePeers(t *testing.T) {
	eng, call, m := activeDirectCall()
	var log bytes.Buffer
	eng.c.log = zerolog.New(&log)
	reports, mutes := holdReports(call), muteReports(call)
	send := func(attrs waBinary.Attrs) {
		t.Helper()
		if eng.onCallRaw(holdNode("CID", peerJID(), types.EmptyJID, attrs)) {
			t.Fatal("the stanza was kept from upstream, which has to acknowledge it")
		}
	}
	send(waBinary.Attrs{"state": "begin", "type": "7"})
	waitFor(t, "begin", reports, muteReport{peerJID(), true})
	if !m.peerHeld {
		t.Fatal("the silence of a peer that holds the call counts against it")
	}
	if !strings.Contains(log.String(), `"type":"7"`) {
		t.Fatalf("the type is not in the log: %s", log.String())
	}
	send(waBinary.Attrs{"state": "begin", "type": "7"})
	noMuteReport(t, "again", reports)
	send(waBinary.Attrs{"state": "end"}) // the Windows client gave no type
	waitFor(t, "end", reports, muteReport{peerJID(), false})
	if m.peerHeld {
		t.Fatal("still held after the end")
	}
	for name, attrs := range map[string]waBinary.Attrs{"no state": {}, "another state": {"state": "1", "type": "1"}} {
		send(attrs)
		noMuteReport(t, name, reports)
	}
	noMuteReport(t, "a hold is no mute", mutes)
	eng.onCallRaw(holdNode("OTHER", peerJID(), types.EmptyJID, waBinary.Attrs{"state": "begin"}))
	eng.onCallRaw(holdNode("", peerJID(), types.EmptyJID, waBinary.Attrs{"state": "begin"}))
	noMuteReport(t, "another call", reports)
}

func TestHoldOfAGroupCallNamesItsSender(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	callJID := types.NewJID("GROUP", "call")
	call.setGroupState(connectedRoster(1, lid("200"), lid("300")))
	begin := waBinary.Attrs{"state": "begin", "type": "1"}
	eng.onCallRaw(holdNode("GROUP", callJID, lid("200"), begin))
	reports := holdReports(call)
	waitFor(t, "what was known before", reports, muteReport{lid("200"), true})
	eng.onCallRaw(holdNode("GROUP", types.JID{User: "300", Device: 4, Server: types.HiddenUserServer}, types.EmptyJID, begin))
	waitFor(t, "a stanza from the device itself", reports, muteReport{lid("300"), true})
	eng.onCallRaw(holdNode("GROUP", callJID, types.EmptyJID, begin))
	noMuteReport(t, "nobody named", reports)
	call.setGroupState(connectedRoster(2, lid("300")))
	waitFor(t, "who left", reports, muteReport{lid("200"), false})
}

func TestHeldCallIsNotDead(t *testing.T) {
	eng, call, m := activeDirectCall()
	call.markPeerAccepted()
	if watched, quiet := eng.silenceMatters("CID"); !watched || quiet {
		t.Fatalf("watched %v, may be quiet %v before the hold", watched, quiet)
	}
	m.peerHeld = true
	if watched, quiet := eng.silenceMatters("CID"); !watched || !quiet {
		t.Fatalf("watched %v, may be quiet %v during the hold", watched, quiet)
	}
}

func TestHoldIsSafeWithoutMedia(t *testing.T) {
	call := &Call{}
	call.OnHold(func(types.JID, bool) { t.Error("a hold nobody announced") })
	call.OnHold(nil)
	time.Sleep(time.Millisecond)
}
