package meowcaller

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
)

// deadRelay makes every relay unreachable and reports each attempt to dial one.
func deadRelay(eng *engine) <-chan struct{} {
	dials := make(chan struct{}, 8)
	eng.c.mediaPacketConn = func(*net.UDPAddr) (net.PacketConn, error) {
		dials <- struct{}{}
		return nil, errors.New("relay unreachable")
	}
	return dials
}

// sentTags records the tags of the call stanzas the engine sends.
func sentTags(eng *engine) <-chan string {
	tags := make(chan string, 8)
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		tags <- node.GetChildren()[0].Tag
		return nil
	}
	return tags
}

func waitFor[T comparable](t *testing.T, what string, got <-chan T, want T) {
	t.Helper()
	select {
	case v := <-got:
		if v != want {
			t.Fatalf("%s: %v, want %v", what, v, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: nothing, want %v", what, want)
	}
}

func mediaStarted(eng *engine, callID string) bool {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	return eng.calls[callID].started
}

func transportWithRelay() *waBinary.Node {
	return &waBinary.Node{Tag: "transport", Content: []waBinary.Node{{
		Tag: "relay",
		Content: []waBinary.Node{
			{Tag: "key", Content: []byte("a2V5")},
			{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("token")},
			{Tag: "auth_token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("token")},
			{
				Tag: "te2", Attrs: waBinary.Attrs{"relay_id": "0", "relay_name": "test", "token_id": "0", "auth_token_id": "0"},
				Content: []byte{127, 0, 0, 1, 0x0d, 0x96},
			},
		},
	}}}
}

func ringingCallWithKey() (*engine, *Call) {
	eng, call := testEngineWithIncomingCall()
	m := eng.calls[call.ID()]
	m.callKey = iota32()
	m.selfLID, m.peerLID = "111111111111111:0@lid", "222222222222222:0@lid"
	return eng, call
}

// TestRelayBeforeAnswerDoesNotStartMedia delivers the relay while the call still
// rings. Media that starts there and fails would hang up on the caller, though
// the user may be about to answer on another device.
func TestRelayBeforeAnswerDoesNotStartMedia(t *testing.T) {
	eng, call := ringingCallWithKey()
	dials, tags := deadRelay(eng), sentTags(eng)
	ended := make(chan string, 1)
	call.OnEnd(func(reason string) { ended <- reason })

	eng.onRelay(call.ID(), transportWithRelay())
	eng.onRelay(call.ID(), transportWithRelay())

	if mediaStarted(eng, call.ID()) {
		t.Fatal("media started on a call nobody answered")
	}
	if call.State() != CallPhaseRinging {
		t.Fatalf("phase = %d, want ringing", call.State())
	}
	if len(dials) != 0 || len(tags) != 0 {
		t.Fatalf("dialed %d relays and sent %d stanzas before the answer", len(dials), len(tags))
	}

	// The relay that arrived early is the one the answer uses.
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	waitFor(t, "first stanza", tags, "accept")
	waitFor(t, "relay dial", dials, struct{}{})
	waitFor(t, "stanza after the media failed", tags, "terminate")
	waitFor(t, "end reason", ended, "media_lost")
}

func TestRelayAfterAnswerStartsMedia(t *testing.T) {
	eng, call := ringingCallWithKey()
	dials, tags := deadRelay(eng), sentTags(eng)
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	waitFor(t, "first stanza", tags, "accept")
	if mediaStarted(eng, call.ID()) {
		t.Fatal("media started without a relay")
	}
	eng.onRelay(call.ID(), transportWithRelay())
	waitFor(t, "relay dial", dials, struct{}{})
}

// TestFailedAcceptDoesNotStartMedia keeps a call whose accept never went out in
// its ringing state, so that it can be answered again.
func TestFailedAcceptDoesNotStartMedia(t *testing.T) {
	eng, call := ringingCallWithKey()
	dials := deadRelay(eng)
	eng.onRelay(call.ID(), transportWithRelay())
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return errors.New("offline") }
	if err := call.Answer(); err == nil {
		t.Fatal("Answer reported success")
	}
	eng.onRelay(call.ID(), transportWithRelay())
	if mediaStarted(eng, call.ID()) || call.State() != CallPhaseRinging {
		t.Fatalf("started %v, phase %d after a failed accept", mediaStarted(eng, call.ID()), call.State())
	}

	tags := sentTags(eng)
	if err := call.Answer(); err != nil {
		t.Fatalf("second Answer: %v", err)
	}
	waitFor(t, "first stanza", tags, "accept")
	waitFor(t, "relay dial", dials, struct{}{})
}

// TestOutgoingCallConnectsBeforeThePeerAnswers keeps an outgoing call's early
// media: its relay comes with the offer ack, while the peer still rings.
func TestOutgoingCallConnectsBeforeThePeerAnswers(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.callKey = iota32()
	m.selfLID, m.peerLID = "111111111111111:0@lid", "222222222222222:0@lid"
	dials := deadRelay(eng)
	sentTags(eng)
	eng.onRelay(call.ID(), transportWithRelay())
	waitFor(t, "relay dial", dials, struct{}{})
}

// TestGroupInviteDoesNotStartMediaBeforeAnswer has everything a group invite's
// media needs while it still rings.
func TestGroupInviteDoesNotStartMediaBeforeAnswer(t *testing.T) {
	eng, call, creator := testGroupEngine("GROUP")
	dials, tags := deadRelay(eng), sentTags(eng)
	m := eng.calls["GROUP"]
	m.selfLID = "111111111111111:0@lid"
	m.groupRawEpoch, m.groupEpochTxID, m.hasGroupEpoch = iota32(), 1, true
	eng.applyGroupUpdate(groupCallUpdate{
		CallID: "GROUP", CallCreator: creator, TransactionID: 1,
		Relay: &groupCallRelay{
			Key: []byte("key"), Tokens: [][]byte{[]byte("token")},
			Endpoints: []groupCallRelayEndpoint{{RelayName: "test", IPv4: "127.0.0.1", Port: 3478}},
		},
	})
	if mediaStarted(eng, "GROUP") {
		t.Fatal("media started on a group invite nobody answered")
	}
	if len(dials) != 0 || len(tags) != 0 {
		t.Fatalf("dialed %d relays and sent %d stanzas before the answer", len(dials), len(tags))
	}
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	waitFor(t, "first stanza", tags, "accept")
	waitFor(t, "relay dial", dials, struct{}{})
}

// TestAnswerDoesNotAnswerTheNextRing ends the call while its accept is being sent
// and lets the same call ID ring again. Only the call that was answered may start
// media.
func TestAnswerDoesNotAnswerTheNextRing(t *testing.T) {
	eng, call := ringingCallWithKey()
	dials := deadRelay(eng)
	_, next := ringingCallWithKey()
	next.eng = eng
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		eng.finishCall(call.ID(), "remote_hangup")
		eng.mu.Lock()
		eng.calls[next.ID()] = &engineCall{
			call: next, direction: CallDirectionIncoming, callKey: iota32(),
			from: peerJID(), creator: creatorJID(),
			selfLID: "111111111111111:0@lid", peerLID: "222222222222222:0@lid",
		}
		eng.mu.Unlock()
		return nil
	}
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	eng.onRelay(next.ID(), transportWithRelay())
	if mediaStarted(eng, next.ID()) || len(dials) != 0 {
		t.Fatal("answering the ended call started the next one's media")
	}
	if next.State() != CallPhaseRinging {
		t.Fatalf("next call's phase = %d, want ringing", next.State())
	}
}
