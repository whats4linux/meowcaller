package meowcaller

import (
	"math"
	"testing"
	"time"

	"github.com/purpshell/meowcaller/mlow"
	"github.com/purpshell/meowcaller/rtp"
)

func TestAudioLossCountsWhatNeverCame(t *testing.T) {
	run := func(from, to int) (seqs []uint16) {
		for seq := from; seq <= to; seq++ {
			seqs = append(seqs, uint16(seq))
		}
		return seqs
	}
	join := func(parts ...[]uint16) (all []uint16) {
		for _, part := range parts {
			all = append(all, part...)
		}
		return all
	}
	for _, tc := range []struct {
		name       string
		seqs       []uint16
		came, lost uint64
	}{
		{"nothing missing", run(1, 50), 50, 0},
		{"one missing", join(run(1, 10), run(12, 50)), 49, 1},
		{"not lost before the wait is over", join(run(1, 10), run(12, 10+audioReorderWindow)), 9 + audioReorderWindow, 0},
		{"lost once it is", join(run(1, 10), run(12, 11+audioReorderWindow)), 10 + audioReorderWindow, 1},
		{"out of order", join(run(1, 10), []uint16{12, 11, 14, 15, 13}, run(16, 50)), 50, 0},
		{"as late as it may be", join(run(1, 10), run(12, 10+audioReorderWindow), []uint16{11}, run(11+audioReorderWindow, 50)), 50, 0},
		{"too late", join(run(1, 10), run(12, 11+audioReorderWindow), []uint16{11}, run(12+audioReorderWindow, 50)), 49, 1},
		{"twice", join(run(1, 10), []uint16{10, 9, 1}, run(11, 50)), 50, 0},
		{"over the wrap", join(run(65530, 65535), run(1, 50)), 56, 1},
		{"a long dropout", join(run(1, 10), run(111, 150)), 50, 100},
		{"the longest dropout", join(run(1, 10), run(10+audioRestartGap-1, 10+audioRestartGap+20)), 32, audioRestartGap - 2},
		{"a restart ahead", join(run(1, 10), run(10+audioRestartGap, 10+audioRestartGap+20)), 31, 0},
		{"a restart behind", join(run(1000, 1010), run(700, 720)), 32, 0},
		{"a restart with a gap open", join(run(1, 10), run(12, 13), run(30000, 30020)), 33, 1},
		{"every second one", []uint16{2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 22, 24}, 12, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w audioLossWindow
			var came, lost uint64
			for _, seq := range tc.seqs {
				fresh, gone := w.observe(seq)
				if fresh {
					came++
				}
				lost += gone
			}
			if came != tc.came || lost != tc.lost {
				t.Fatalf("came %d, lost %d; want %d, %d", came, lost, tc.came, tc.lost)
			}
		})
	}
}

func TestMediaStatsRecordWhenTheyGrew(t *testing.T) {
	call := &Call{id: "CID", peer: peerJID()}
	before := time.Now()
	call.relayReceived(100)
	call.relayReceived(20)
	stats := call.MediaStats()
	if stats.RelayBytes != 120 || stats.LastRelay.Before(before) || !stats.LastAudio.IsZero() {
		t.Fatalf("after two relay packets: %+v", stats)
	}
	call.audioArrived(false, 3)
	if stats = call.MediaStats(); stats.AudioPackets != 0 || stats.AudioLost != 3 || !stats.LastAudio.IsZero() {
		t.Fatalf("after a gap: %+v", stats)
	}
	call.audioArrived(true, 0)
	if stats = call.MediaStats(); stats.AudioPackets != 1 || stats.AudioLost != 3 || stats.LastAudio.Before(before) {
		t.Fatalf("after a packet: %+v", stats)
	}
	var nobody *Call // media can run for a call without a handle
	nobody.relayReceived(1)
	nobody.audioArrived(true, 1)
	nobody.heard(peerJID(), []float32{1})
}

func TestCountingMediaDoesNotAllocate(t *testing.T) {
	call := &Call{id: "CID", peer: peerJID()}
	frame := tone(FrameSamples, 0.5)
	call.heard(peerJID(), frame)
	if n := testing.AllocsPerRun(100, func() {
		call.relayReceived(100)
		call.audioArrived(true, 0)
		call.heard(peerJID(), frame)
	}); n != 0 {
		t.Fatalf("%v allocations for a packet", n)
	}
}

func tone(samples int, amplitude float64) []float32 {
	pcm := make([]float32, samples)
	for i := range pcm {
		pcm[i] = float32(amplitude * math.Sin(2*math.Pi*440*float64(i)/SampleRate))
	}
	return pcm
}

// TestStatsAndLevelsOfALiveCall is a call over a relay on this machine whose peer talks,
// loses two packets, and then says nothing more.
func TestStatsAndLevelsOfALiveCall(t *testing.T) {
	r := newQuietRelay(t, relayAnswers)
	r.play = make(chan []byte)
	eng, call, _, _ := callOverRelay(t, r, newLossySocket(t), true)
	waitForMedia(t, r)
	peerLID, selfLID := eng.lookup(call.ID()).peerLID, eng.lookup(call.ID()).selfLID
	ssrc, err := rtp.DeriveWasmParticipantSsrc(call.ID(), rtp.FormatE2ESrtpParticipantID(peerLID), 0)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := NewMediaPipeline(iota32(), peerLID, selfLID, ssrc, FrameSamples)
	if err != nil {
		t.Fatal(err)
	}
	enc := mlow.NewMlowEncoder()
	speech := tone(40*FrameSamples, 0.5)
	var loudest float32
	for i := range 40 {
		payload, err := enc.Encode(speech[i*FrameSamples : (i+1)*FrameSamples])
		if err != nil {
			t.Fatal(err)
		}
		packet, err := peer.ProtectAudio(payload)
		if err != nil {
			t.Fatal(err)
		}
		if i == 10 || i == 20 {
			continue
		}
		select {
		case r.play <- packet:
		case <-time.After(5 * time.Second):
			t.Fatal("the relay takes no packet")
		}
		time.Sleep(3 * time.Millisecond)
		loudest = max(loudest, call.AudioLevels()[peerJID()])
	}
	var stats MediaStats
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if stats = call.MediaStats(); stats.AudioPackets == 38 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %+v, want 38 audio packets", stats)
		}
	}
	if stats.AudioLost != 2 || stats.LastAudio.IsZero() || stats.LastRelay.IsZero() || stats.RelayBytes < 38*20 {
		t.Fatalf("stats %+v, want 2 lost packets, times and the relay's bytes", stats)
	}
	if loudest < 0.1 || loudest > 1 {
		t.Fatalf("a tone with an RMS of 0.35 had the level %v", loudest)
	}
	for deadline := time.Now().Add(5 * time.Second); call.AudioLevels()[peerJID()] != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the level stays up though nothing arrives")
		}
	}
	if err := call.Hangup(); err != nil {
		t.Fatal(err)
	}
	if after := call.MediaStats(); after.AudioPackets != 38 || after.AudioLost != 2 || after.RelayBytes < stats.RelayBytes {
		t.Fatalf("after the call: %+v, before: %+v", after, stats)
	}
}
