package meowcaller

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestSilenceWatch(t *testing.T) {
	const always, never = 1, 0
	for _, tc := range []struct {
		name        string
		relay, peer int // packets per tick
		peerMuted   bool
		want        error
	}{
		{"everything flows", always, always, false, nil},
		{"nothing at all", never, never, false, errRelaySilent},
		{"nothing at all, the peer is muted", never, never, true, errRelaySilent},
		{"the relay answers, the peer is gone", always, never, false, errPeerSilent},
		{"the relay answers, the peer is muted", always, never, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w silenceWatch
			var relayRx, peerRx uint64
			for tick := 1; tick <= 3*silenceTicks; tick++ {
				relayRx += uint64(tc.relay)
				peerRx += uint64(tc.peer)
				err := w.tick(relayRx, peerRx, tc.peerMuted)
				if tick < silenceTicks && err != nil {
					t.Fatalf("tick %d: %v, too early", tick, err)
				}
				if tick == silenceTicks && err != tc.want {
					t.Fatalf("tick %d: %v, want %v", tick, err, tc.want)
				}
				if tc.want == nil && err != nil {
					t.Fatalf("tick %d: %v", tick, err)
				}
			}
		})
	}
}

// TestSilenceWatchStartsOver has one packet, or a mute, end a silence just before
// the limit. The whole time has to pass again.
func TestSilenceWatchStartsOver(t *testing.T) {
	var w silenceWatch
	var relayRx, peerRx uint64
	quiet := func(what string, ticks int, peerMuted bool) {
		t.Helper()
		for i := range ticks {
			relayRx++
			if err := w.tick(relayRx, peerRx, peerMuted); err != nil {
				t.Fatalf("%s, tick %d: %v", what, i+1, err)
			}
		}
	}
	quiet("first silence", silenceTicks-1, false)
	peerRx++
	quiet("the packet", 1, false)
	quiet("second silence", silenceTicks-1, false)
	quiet("muted", 1, true)
	quiet("after the mute", silenceTicks-1, false)
	relayRx++
	if err := w.tick(relayRx, peerRx, false); err != errPeerSilent {
		t.Fatalf("got %v, want %v", err, errPeerSilent)
	}
}

// TestSilenceWatchForgivesOurOwnDropout loses the network for most of the limit. The
// relay may hold the peer's media back for a while after that, so the peer's silence
// counts from the time the connection works again.
func TestSilenceWatchForgivesOurOwnDropout(t *testing.T) {
	var w silenceWatch
	var relayRx uint64
	for i := range silenceTicks - 1 {
		if err := w.tick(relayRx, 0, false); err != nil {
			t.Fatalf("network gone, tick %d: %v", i+1, err)
		}
	}
	for i := range silenceTicks - 1 {
		relayRx++
		if err := w.tick(relayRx, 0, false); err != nil {
			t.Fatalf("network back, tick %d: %v", i+1, err)
		}
	}
	relayRx++
	if err := w.tick(relayRx, 0, false); err != errPeerSilent {
		t.Fatalf("got %v, want %v", err, errPeerSilent)
	}
}

func muteNode(callID, state string) *waBinary.Node {
	return &waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"from": peerJID()}, Content: []waBinary.Node{{
		Tag: "mute_v2", Attrs: waBinary.Attrs{"call-id": callID, "mute-state": state},
	}}}
}

func TestWhichCallsAreWatched(t *testing.T) {
	check := func(eng *engine, what string, wantWatched, wantMuted bool) {
		t.Helper()
		if watched, muted := eng.silenceMatters("CID"); watched != wantWatched || muted != wantMuted {
			t.Fatalf("%s: watched %v, muted %v; want %v, %v", what, watched, muted, wantWatched, wantMuted)
		}
	}
	t.Run("outgoing", func(t *testing.T) {
		eng, _ := testEngineWithOutgoingCall()
		sentTags(eng)
		check(eng, "still ringing", false, false)
		eng.onAccept(&events.CallAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()}})
		check(eng, "accepted", true, false)
		eng.onCallRaw(muteNode("CID", "1"))
		check(eng, "muted", true, true)
		eng.onCallRaw(muteNode("OTHER", "0"))
		check(eng, "another call unmuted", true, true)
		eng.onCallRaw(muteNode("CID", "0"))
		check(eng, "unmuted", true, false)
	})
	t.Run("incoming", func(t *testing.T) {
		eng, call := testEngineWithIncomingCall()
		sentTags(eng)
		eng.onCallRaw(muteNode("CID", "1"))
		check(eng, "still ringing", false, true)
		if err := call.Answer(); err != nil {
			t.Fatal(err)
		}
		check(eng, "answered", true, true)
	})
	t.Run("group and ended calls", func(t *testing.T) {
		eng, call, _ := testEngineWithGroupCall("audio")
		call.markPeerAccepted()
		check(eng, "group", false, false)
		delete(eng.calls, "CID")
		check(eng, "gone", false, false)
	})
}

type closeRecorder chan struct{}

func (c closeRecorder) Close() error          { close(c); return nil }
func (c closeRecorder) BytesReceived() uint64 { return 0 }

// TestCallThatBecomesAGroupIsLeftAlone turns a silent 1:1 call into a group call.
func TestCallThatBecomesAGroupIsLeftAlone(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.markPeerAccepted()
	eng.silenceTick = time.Millisecond
	eng.calls["CID"].group = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var peerRx atomic.Uint64
	closed, returned := make(closeRecorder), make(chan struct{})
	go func() {
		defer close(returned)
		eng.watchSilence(ctx, "CID", &peerRx, closed)
	}()
	select {
	case <-closed:
		t.Fatal("closed a group call's media")
	case <-time.After(5 * silenceTicks * eng.silenceTick):
	}
	cancel()
	waitFor(t, "the watch to stop", returned, struct{}{})
}

// waitForMedia returns once r has got some of the call's packets. It must not ask for many:
// a call whose peer is gone from the start ends after silenceTicks.
func waitForMedia(t *testing.T, r *quietRelay) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); r.got.Load() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the media never connected")
		}
	}
}

// liveTick makes silenceTicks last 1.75 s. A packet that SCTP misses is made up for after its
// shortest timeout, 1 s, and until then a live call may be silent.
const liveTick = 50 * time.Millisecond

// callOverRelay is an answered incoming call whose media runs over socket and r.
func callOverRelay(t *testing.T, r *quietRelay, socket *lossySocket, muted bool) (eng *engine, call *Call, tags <-chan string, ended <-chan string) {
	t.Helper()
	eng, call = ringingCallWithKey()
	eng.c.mediaPacketConn = func(*net.UDPAddr) (net.PacketConn, error) { return socket, nil }
	eng.silenceTick = liveTick
	tags = sentTags(eng)
	reasons := make(chan string, 8)
	call.OnEnd(func(reason string) { reasons <- reason })
	if muted {
		eng.onCallRaw(muteNode(call.ID(), "1"))
	}
	if err := call.Answer(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first stanza", tags, "accept")
	eng.onRelay(call.ID(), r.transport())
	return eng, call, tags, reasons
}

// TestDeadCallEnds takes the network or the peer away from an answered call. Neither
// raises an error. The peer's mute does not hide that our network is gone.
func TestDeadCallEnds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    int32
		muted   bool
		offline bool
	}{
		{"network gone", relayTalks, false, true},
		{"network gone, peer muted", relayAnswers, true, true},
		{"peer gone", relayAnswers, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, socket := newQuietRelay(t, tc.mode), newLossySocket(t)
			_, _, tags, ended := callOverRelay(t, r, socket, tc.muted)
			waitForMedia(t, r)
			socket.lost.Store(tc.offline)
			waitFor(t, "end reason", ended, "media_lost")
			waitFor(t, "stanza to the peer", tags, "terminate")
			time.Sleep(100 * time.Millisecond)
			if len(ended) != 0 || len(tags) != 0 {
				t.Fatalf("%d more ends and %d more stanzas", len(ended), len(tags))
			}
		})
	}
}

// TestLiveCallStaysUp leaves a call alone whose peer sends audio, or only reports,
// or is muted and sends nothing, for twice the limit. A relay that only
// acknowledges our packets is still there. Once the peer is just gone, the call ends.
func TestLiveCallStaysUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  int32
		muted bool
	}{
		{"audio", relayTalks, false},
		{"reports", relayReports, false},
		{"muted", relayAnswers, true},
		{"muted, and no pong", relaySilent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newQuietRelay(t, tc.mode)
			eng, call, _, ended := callOverRelay(t, r, newLossySocket(t), tc.muted)
			select {
			case reason := <-ended:
				t.Fatalf("ended with %q", reason)
			case <-time.After(2 * silenceTicks * eng.silenceTick):
			}
			r.mode.Store(relayAnswers)
			eng.onCallRaw(muteNode(call.ID(), "0"))
			waitFor(t, "end reason once the peer is gone", ended, "media_lost")
		})
	}
}

// TestUnansweredCallKeepsRinging loses the network while the peer rings. Whether
// anybody picks up does not depend on our media, so the call goes on ringing.
func TestUnansweredCallKeepsRinging(t *testing.T) {
	r, socket := newQuietRelay(t, relaySilent), newLossySocket(t)
	eng, call := testEngineWithOutgoingCall()
	eng.c.mediaPacketConn = func(*net.UDPAddr) (net.PacketConn, error) { return socket, nil }
	m := eng.calls[call.ID()]
	m.callKey = iota32()
	m.selfLID, m.peerLID = "111111111111111:0@lid", "222222222222222:0@lid"
	eng.silenceTick = 10 * time.Millisecond
	sentTags(eng)
	ended := make(chan string, 1)
	call.OnEnd(func(reason string) { ended <- reason })
	eng.onRelay(call.ID(), r.transport())
	waitForMedia(t, r)
	socket.lost.Store(true)
	select {
	case reason := <-ended:
		t.Fatalf("ended with %q while the peer rang", reason)
	case <-time.After(5 * silenceTicks * eng.silenceTick):
	}
	call.markPeerAccepted()
	waitFor(t, "end reason once answered", ended, "media_lost")
}

// TestHangupOnASilentRelayClosesTheConnection hangs up while no packet arrives
// that could wake the receive loop. The peer is muted, so nothing else ends the call.
func TestHangupOnASilentRelayClosesTheConnection(t *testing.T) {
	r, socket := newQuietRelay(t, relaySilent), newLossySocket(t)
	_, call, _, _ := callOverRelay(t, r, socket, true)
	waitForMedia(t, r)
	if err := call.Hangup(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the socket to close", socket.closed, struct{}{})
}
