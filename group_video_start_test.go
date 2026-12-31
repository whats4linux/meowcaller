package meowcaller

import (
	"context"
	"errors"
	"testing"

	"github.com/purpshell/meowcaller/signaling"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func testEngineWithGroupCall(media string) (*engine, *Call, *[]waBinary.Node) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls["CID"]
	m.group = true
	m.from = types.NewJID("CID", "call")
	m.localVideo = false
	m.groupUpdate = &groupCallUpdate{CallID: "CID", Media: media}
	m.videoTx = &videoSender{}
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	return eng, call, &sent
}

func TestGroupStartVideoAnnouncesEnabledWithoutUpgradeHandshake(t *testing.T) {
	eng, call, sent := testEngineWithGroupCall("video")
	if err := call.StartVideo(); err != nil {
		t.Fatalf("StartVideo: %v", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d stanzas, want 1", len(*sent))
	}
	video := (*sent)[0].GetChildren()[0]
	if video.AttrGetter().Int("state") != signaling.VideoStateEnabled {
		t.Fatalf("group StartVideo sent state %v, want %d (enabled), not an upgrade request", video.Attrs["state"], signaling.VideoStateEnabled)
	}
	if to := (*sent)[0].AttrGetter().JID("to"); to.Server != "call" {
		t.Fatalf("group video state to %v, want the call JID", to)
	}
	if active, gated := senderVideoState(eng.calls["CID"].videoTx); !active || gated {
		t.Fatalf("group sender active:%v gated:%v, want active and ungated", active, gated)
	}
	if !call.IsSendingVideo() {
		t.Fatal("call not marked as sending video")
	}
}

// videoStatesOf returns the video states among sent, checking where they go.
func videoStatesOf(t *testing.T, sent []waBinary.Node) (states []waBinary.Node) {
	t.Helper()
	for _, node := range sent {
		if action := node.GetChildren()[0]; action.Tag == "video" {
			if to := node.AttrGetter().JID("to"); to != types.NewJID("CID", "call") {
				t.Fatalf("video state to %s, want the group call", to)
			}
			states = append(states, action)
		}
	}
	return states
}

func upgradeNode(transaction string, upgrade waBinary.Attrs) *waBinary.Node {
	return &waBinary.Node{
		Tag: "call", Attrs: waBinary.Attrs{"from": types.NewJID("CID", "call"), "id": "UPDATE", "t": "1766847151"},
		Content: []waBinary.Node{{
			Tag: "group_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": creatorJID()},
			Content: []waBinary.Node{
				{Tag: "group_info", Attrs: waBinary.Attrs{"transaction-id": transaction, "connected-limit": "32", "media": "audio"}, Content: []waBinary.Node{
					{Tag: "user", Attrs: waBinary.Attrs{"jid": lid("222222222222222"), "state": "connected"}},
				}},
				{Tag: "av_upgrade", Attrs: upgrade},
			},
		}},
	}
}

func TestStartVideoTurnsAVoiceGroupIntoAVideoCall(t *testing.T) {
	for _, transaction := range []string{"5", "3"} { // a new roster and one we have
		eng, call, sent := testEngineWithGroupCall("audio")
		m := eng.calls["CID"]
		m.groupUpdate.TransactionID = 3
		if err := call.StartVideo(); err != nil {
			t.Fatalf("StartVideo: %v", err)
		}
		states := videoStatesOf(t, *sent)
		if len(states) != 1 {
			t.Fatalf("sent %d video states, want the request", len(states))
		}
		attrs := states[0].AttrGetter()
		if attrs.Int("state") != signaling.VideoStateUpgradeRequest || attrs.String("voip_settings") != "video" ||
			attrs.String("dec") != "H264" || attrs.String("transaction-id") != "1" || attrs.String("device_orientation") != "0" {
			t.Fatalf("sent %v, want a group upgrade request", states[0].Attrs)
		}
		if active, gated := senderVideoState(m.videoTx); !active || !gated {
			t.Fatalf("sender active %v, gated %v; video has to wait for the server", active, gated)
		}

		// That the call could be upgraded is no upgrade.
		eng.onUnknownCallEvent(upgradeNode("4", waBinary.Attrs{"av-upgradable": "1"}))
		if _, gated := senderVideoState(m.videoTx); !gated {
			t.Fatal("video goes out though nobody upgraded the call")
		}
		*sent = nil
		m.groupUpdate.TransactionID = 3
		var accepted []bool
		call.OnVideoState(func(state VideoState) {
			if state.Raw == signaling.VideoStateUpgradeAccept {
				_, gated := senderVideoState(m.videoTx)
				accepted = append(accepted, !gated)
			}
		})
		eng.onUnknownCallEvent(upgradeNode(transaction, waBinary.Attrs{"av-upgrader": lid("111")}))
		if active, gated := senderVideoState(m.videoTx); !active || gated || !call.IsSendingVideo() {
			t.Fatalf("sender active %v, gated %v after the upgrade", active, gated)
		}
		if len(accepted) != 1 || !accepted[0] {
			t.Fatalf("OnVideoState heard of %v, want one accepted upgrade with our video on", accepted)
		}
		states = videoStatesOf(t, *sent)
		if len(states) != 1 || states[0].AttrGetter().Int("state") != signaling.VideoStateEnabled {
			t.Fatalf("sent %v, want our camera announced", states)
		}

		// The call stays a video call, whatever later rosters call it.
		*sent = nil
		eng.onUnknownCallEvent(upgradeNode("9", waBinary.Attrs{"av-upgradable": "1"}))
		if err := call.SetVideoEnabled(false); err != nil {
			t.Fatal(err)
		}
		if err := call.StartVideo(); err != nil {
			t.Fatal(err)
		}
		states = videoStatesOf(t, *sent)
		if last := states[len(states)-1].AttrGetter().Int("state"); last != signaling.VideoStateEnabled {
			t.Fatalf("sent state %d in a video call, want our camera announced", last)
		}
	}
}

func TestUpgradeBySomebodyElseLeavesOurCameraOff(t *testing.T) {
	for name, prepare := range map[string]func(*Call) error{
		"never asked":   func(*Call) error { return nil },
		"asked no more": func(call *Call) error { _ = call.StartVideo(); return call.StopVideo() },
	} {
		eng, call, sent := testEngineWithGroupCall("audio")
		call.phase = CallPhaseActive
		if err := prepare(call); err != nil {
			t.Fatal(err)
		}
		*sent = nil
		call.OnVideoState(func(state VideoState) { t.Errorf("%s: told of %+v", name, state) })
		for _, transaction := range []string{"5", "6"} { // the second one is no news
			eng.onUnknownCallEvent(upgradeNode(transaction, waBinary.Attrs{"av-upgrader": lid("222222222222222")}))
		}
		if call.IsSendingVideo() {
			t.Fatalf("%s: our camera is on", name)
		}
		states := videoStatesOf(t, *sent)
		if len(states) != 1 || states[0].AttrGetter().Int("state") != signaling.VideoStateStopped {
			t.Fatalf("%s: sent %v, want our camera announced as stopped, once", name, states)
		}
	}
}

func TestUpgradeOfACallThatStillRingsIsNotAnswered(t *testing.T) {
	eng, call, sent := testEngineWithGroupCall("audio")
	call.phase = CallPhaseRinging
	eng.onUnknownCallEvent(upgradeNode("5", waBinary.Attrs{"av-upgrader": lid("222222222222222")}))
	if states := videoStatesOf(t, *sent); len(states) != 0 {
		t.Fatalf("sent %v ahead of the answer", states)
	}
	if !eng.calls["CID"].groupVideo {
		t.Fatal("the upgrade is forgotten")
	}
}

// videoRoster is a roster of a video call that names nobody who upgraded it.
func videoRoster() *waBinary.Node {
	node := upgradeNode("5", waBinary.Attrs{"av-upgradable": "1"})
	node.GetChildren()[0].GetChildren()[0].Attrs["media"] = "video"
	return node
}

func TestVideoRosterGrantsAPendingRequest(t *testing.T) {
	for name, ask := range map[string]func(*Call, *engineCall) error{
		"of the group call": func(call *Call, _ *engineCall) error { return call.StartVideo() },
		"of the 1:1 call it was": func(call *Call, m *engineCall) error {
			m.group, m.from, m.groupUpdate = false, peerJID(), nil
			return call.StartVideo()
		},
	} {
		eng, call, sent := testEngineWithGroupCall("audio")
		m := eng.calls["CID"]
		if err := ask(call, m); err != nil {
			t.Fatal(err)
		}
		*sent = nil
		eng.onUnknownCallEvent(videoRoster())
		if active, gated := senderVideoState(m.videoTx); !active || gated {
			t.Fatalf("%s: sender active %v, gated %v", name, active, gated)
		}
		states := videoStatesOf(t, *sent)
		if len(states) != 1 || states[0].AttrGetter().Int("state") != signaling.VideoStateEnabled {
			t.Fatalf("%s: sent %v, want our camera announced", name, states)
		}
	}
}

func TestVideoRosterIsNoUpgradeByItself(t *testing.T) {
	for name, camera := range map[string]bool{"camera off": false, "camera on": true} {
		eng, call, sent := testEngineWithGroupCall("video")
		eng.calls["CID"].localVideo = camera
		eng.onUnknownCallEvent(videoRoster())
		if call.IsSendingVideo() != camera || len(videoStatesOf(t, *sent)) != 0 {
			t.Fatalf("%s: camera %v, sent %v", name, call.IsSendingVideo(), *sent)
		}
	}
}

func TestFailedGroupUpgradeRequestMayBeTriedAgain(t *testing.T) {
	eng, call, sent := testEngineWithGroupCall("audio")
	send := eng.sendCallNode
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return errors.New("offline") }
	if err := call.StartVideo(); err == nil {
		t.Fatal("StartVideo reported success")
	}
	if m := eng.calls["CID"]; m.localVideo || m.videoGate {
		t.Fatal("the camera still waits for an answer")
	}
	eng.sendCallNode = send
	if err := call.StartVideo(); err != nil {
		t.Fatal(err)
	}
	if states := videoStatesOf(t, *sent); len(states) != 1 {
		t.Fatalf("sent %d requests", len(states))
	}
}
