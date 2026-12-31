package meowcaller

import (
	"math"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestLevelMeter(t *testing.T) {
	const frame = 60 * time.Millisecond
	start := time.Now()
	loud, quiet := tone(FrameSamples, 0.8), tone(FrameSamples, 0.08)
	near := func(got float32, want float64) bool { return math.Abs(float64(got)-want) < 0.02 }

	var m levelMeter
	if level := m.level(start); level != 0 {
		t.Fatalf("level %v before the first frame", level)
	}
	m.add(start, loud)
	if level := m.level(start); !near(level, 0.8/math.Sqrt2) {
		t.Fatalf("level %v, want the RMS of the tone", level)
	}
	for i := 1; i < 20; i++ {
		// A packet may come 90 ms late without a dip.
		if level := m.level(start.Add(time.Duration(i)*frame + 90*time.Millisecond - frame)); !near(level, 0.8/math.Sqrt2) {
			t.Fatalf("level %v before frame %d", level, i)
		}
		m.add(start.Add(time.Duration(i)*frame), loud)
	}
	now := start.Add(20 * frame)
	m.add(now, quiet)
	m.add(now.Add(frame), quiet)
	if level := m.level(now.Add(frame)); !near(level, 0.08/math.Sqrt2) {
		t.Fatalf("level %v after 120 ms of quiet, want only the quiet", level)
	}
	if level := m.level(now.Add(frame + 200*time.Millisecond)); level != 0 {
		t.Fatalf("level %v though nothing arrived for 200 ms", level)
	}

	m = levelMeter{}
	for range 100 { // a burst after a dropout is no louder than its audio
		m.add(start, loud)
	}
	if level := m.level(start); !near(level, 0.8/math.Sqrt2) {
		t.Fatalf("level %v of a burst", level)
	}
	short := levelMeter{}
	for i := range 10 {
		short.add(start.Add(time.Duration(i)*10*time.Millisecond), tone(SampleRate/100, 0.8))
	}
	if level := short.level(start.Add(100 * time.Millisecond)); !near(level, 0.8/math.Sqrt2) {
		t.Fatalf("level %v of 10 ms frames", level)
	}
}

func TestLevelMeterStaysInRange(t *testing.T) {
	now := time.Now()
	for name, pcm := range map[string][]float32{
		"empty": {}, "not a number": {float32(math.NaN()), 1}, "infinite": {float32(math.Inf(1))}, "over full scale": {4, -4},
	} {
		var m levelMeter
		m.add(now, pcm)
		if level := m.level(now); !(level >= 0 && level <= 1) {
			t.Fatalf("%s: level %v", name, level)
		}
	}
}

func TestAudioLevelsOfADirectCall(t *testing.T) {
	call := &Call{id: "CID", peer: types.JID{User: "222222222222222", Device: 4, Server: types.HiddenUserServer}}
	if levels := call.AudioLevels(); len(levels) != 1 || levels[peerJID()] != 0 {
		t.Fatalf("levels %v, want a silent peer", levels)
	}
	// Whatever address the media came under, there is only the peer.
	call.heard(types.NewJID("4900", types.DefaultUserServer), tone(FrameSamples, 0.8))
	if levels := call.AudioLevels(); len(levels) != 1 || levels[peerJID()] < 0.5 {
		t.Fatalf("levels %v, want a loud peer", levels)
	}
	if levels := (&Call{}).AudioLevels(); len(levels) != 0 {
		t.Fatalf("levels %v of a call with nobody", levels)
	}
}

func TestAudioLevelsOfAGroupCall(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	eng.c.wa = whatsmeow.NewClient(&store.Device{LID: lid("111")}, waLog.Noop)
	roster := connectedRoster(1, lid("111"), lid("200"), lid("300"), lid("400"))
	phone := types.NewJID("4900", types.DefaultUserServer)
	roster.Participants[1].PN = phone
	roster.Participants[3].State = "invited"
	call.setGroupState(roster)
	call.heard(phone, tone(FrameSamples, 0.8))
	levels := call.AudioLevels()
	if len(levels) != 2 || levels[lid("200")] < 0.5 {
		t.Fatalf("levels %v, want 200 loud, 300 silent and nobody else", levels)
	}
	if level, listed := levels[lid("300")]; !listed || level != 0 {
		t.Fatalf("levels %v, want 300 silent", levels)
	}

	call.setGroupState(connectedRoster(2, lid("111"), lid("300")))
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if levels = call.AudioLevels(); len(levels) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("levels %v, want only 300", levels)
		}
	}
	call.media.mu.Lock()
	defer call.media.mu.Unlock()
	if len(call.media.speakers) != 0 {
		t.Fatalf("%d meters of people who left", len(call.media.speakers))
	}
}
