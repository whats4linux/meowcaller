package meowcaller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func activeVideoCall() (*engine, *Call, *engineCall) {
	eng, call, m := activeDirectCall()
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: types.JID{User: "111", Device: 7, Server: types.HiddenUserServer}}, nil)
	m.localVideo = true
	return eng, call, m
}

// sharesIn returns "receiver state id" of every screen share among sent.
func sharesIn(t *testing.T, sent []waBinary.Node) (shares []string) {
	t.Helper()
	for _, node := range sent {
		action := node.GetChildren()[0]
		if action.Tag != "screen_share" {
			continue
		}
		attrs := action.AttrGetter()
		if attrs.String("version") != "2" || attrs.String("call-id") != "CID" || attrs.JID("call-creator").IsEmpty() {
			t.Fatalf("sent %v", action.Attrs)
		}
		shares = append(shares, fmt.Sprintf("%s %s %s", node.AttrGetter().JID("to"),
			attrs.String("screenshare_state"), attrs.OptionalString("screen_share_id")))
	}
	return shares
}

func tagsOf(sent []waBinary.Node) (tags []string) {
	for _, node := range sent {
		tags = append(tags, node.GetChildren()[0].Tag)
	}
	return tags
}

func TestScreenShareCountsItsStartsAndStops(t *testing.T) {
	for name, tc := range map[string]struct {
		group bool
		to    string
	}{"direct": {false, peerJID().String()}, "group": {true, "CID@call"}} {
		t.Run(name, func(t *testing.T) {
			eng, call, m := activeVideoCall()
			if tc.group {
				m.group, m.from = true, types.NewJID("CID", "call")
			}
			sent := recordNodes(eng)
			keyframes := 0
			call.OnVideoKeyframeRequest(func() { keyframes++ })
			var told []ScreenShareState
			call.OnScreenShare(func(state ScreenShareState) { told = append(told, state) })

			for i, step := range []func() error{
				call.StopScreenShare, // nothing to stop
				func() error { return call.StartScreenShare(nil) },
				func() error { return call.StartScreenShare(nil) }, // goes on already
				call.StopScreenShare,
				call.StopScreenShare,
				func() error { return call.StartScreenShare(nil) },
			} {
				if err := step(); err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
			}
			want := []string{tc.to + " 1 1", tc.to + " 2 2", tc.to + " 1 3"}
			if got := sharesIn(t, *sent); !slices.Equal(got, want) {
				t.Fatalf("sent %q, want %q", got, want)
			}
			if keyframes != 3 {
				t.Fatalf("%d keyframes requested, want one at each switch", keyframes)
			}
			if len(told) != 3 || !told[0].Active || told[1].Active || told[2].ScreenShareID != 3 || !told[2].HasScreenShareID ||
				told[0].Participant != lid("111") {
				t.Fatalf("OnScreenShare heard %+v", told)
			}
		})
	}
}

func TestScreenShareTakesAnIDOfTheCaller(t *testing.T) {
	eng, call, _ := activeVideoCall()
	sent := recordNodes(eng)
	id := uint32(7)
	if err := call.StartScreenShare(&id); err != nil {
		t.Fatal(err)
	}
	if err := call.StopScreenShare(); err != nil {
		t.Fatal(err)
	}
	to := peerJID().String()
	if got, want := sharesIn(t, *sent), []string{to + " 1 7", to + " 2 8"}; !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

func TestScreenShareNeedsOurVideo(t *testing.T) {
	for name, prepare := range map[string]func(*Call, *engineCall){
		"voice call":           func(_ *Call, m *engineCall) { m.localVideo = false },
		"only the peer's":      func(_ *Call, m *engineCall) { m.localVideo, m.remoteVideo = false, true },
		"not agreed to yet":    func(_ *Call, m *engineCall) { m.videoGate = true },
		"not connected yet":    func(c *Call, _ *engineCall) { c.phase = CallPhaseRinging },
		"the call has ended":   func(c *Call, _ *engineCall) { c.phase = CallPhaseEnded },
		"the call is unknown":  func(c *Call, _ *engineCall) { delete(c.eng.calls, "CID") },
		"nobody made the call": func(_ *Call, m *engineCall) { m.creator = types.EmptyJID },
	} {
		eng, call, m := activeVideoCall()
		sent := recordNodes(eng)
		prepare(call, m)
		if err := call.StartScreenShare(nil); err == nil {
			t.Errorf("%s: StartScreenShare reported success", name)
		}
		if len(*sent) != 0 || len(call.ScreenShares()) != 0 {
			t.Errorf("%s: sent %v, shares %v", name, *sent, call.ScreenShares())
		}
	}
}

func TestScreenShareThatCouldNotBeAnnounced(t *testing.T) {
	eng, call, _ := activeVideoCall()
	offline := func(context.Context, waBinary.Node) error { return errors.New("offline") }
	eng.sendCallNode = offline
	if err := call.StartScreenShare(nil); err == nil {
		t.Fatal("StartScreenShare reported success")
	}
	if len(call.ScreenShares()) != 0 {
		t.Fatal("a share nobody was told of")
	}
	sent := recordNodes(eng)
	if err := call.StartScreenShare(nil); err != nil {
		t.Fatal(err)
	}
	if got := sharesIn(t, *sent); len(got) != 1 {
		t.Fatalf("sent %q, want a second try", got)
	}
	eng.sendCallNode = offline
	if err := call.StopScreenShare(); err == nil {
		t.Fatal("StopScreenShare reported success")
	}
	if len(call.ScreenShares()) != 1 {
		t.Fatal("the share is over, but nobody was told")
	}
	sent = recordNodes(eng)
	if err := call.StopScreenShare(); err != nil {
		t.Fatal(err)
	}
	if got := sharesIn(t, *sent); len(got) != 1 {
		t.Fatalf("sent %q, want a second try", got)
	}
}

// TestTurningOurVideoOffEndsTheScreenShare: the screen is our video, so the next thing
// that goes out is the camera again.
func TestTurningOurVideoOffEndsTheScreenShare(t *testing.T) {
	for name, off := range map[string]func(*Call) error{
		"disabled": func(call *Call) error { return call.SetVideoEnabled(false) },
		"stopped":  (*Call).StopVideo,
	} {
		eng, call, _ := activeVideoCall()
		sent := recordNodes(eng)
		if err := call.StartScreenShare(nil); err != nil {
			t.Fatal(err)
		}
		*sent = nil
		if err := off(call); err != nil {
			t.Fatal(err)
		}
		if tags := tagsOf(*sent); !slices.Equal(tags, []string{"screen_share", "video"}) {
			t.Fatalf("%s: sent %q, want the end of the share and of the video", name, tags)
		}
		if len(call.ScreenShares()) != 0 {
			t.Fatalf("%s: still sharing", name)
		}
		*sent = nil
		if err := off(call); err != nil {
			t.Fatal(err)
		}
		if tags := tagsOf(*sent); !slices.Equal(tags, []string{"video"}) {
			t.Fatalf("%s: sent %q without a share", name, tags)
		}
	}
}

// The call ends while the share is being announced: nobody hears of a share any more.
func TestCallEndsDuringTheScreenShare(t *testing.T) {
	eng, call, _ := activeVideoCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		eng.finishCall("CID", "terminated")
		return nil
	}
	call.OnScreenShare(func(state ScreenShareState) { t.Errorf("%+v after the end", state) })
	call.OnVideoKeyframeRequest(func() { t.Error("a keyframe is asked for after the end") })
	if err := call.StartScreenShare(nil); err == nil {
		t.Fatal("the screen is shared in a call that is over")
	}
}
