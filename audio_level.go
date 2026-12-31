package meowcaller

import (
	"math"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	// levelSamples is how much audio a level looks back on, 100 ms.
	levelSamples = SampleRate / 10
	// levelHold is how long a frame counts beyond its own duration, so that a packet that
	// comes late makes no dip.
	levelHold = 100 * time.Millisecond
	// levelFrames is enough for levelSamples in the shortest frames, 10 ms.
	levelFrames = 10
)

// AudioLevels returns how loud each remote participant was just now: the connected ones of
// a group call by the non-AD JID that GroupState uses, the peer of a 1:1 call by Peer
// without its device. A level is the RMS of roughly the last 100 ms, from 0 to 1, and
// falls to 0 when nothing arrives.
func (c *Call) AudioLevels() map[types.JID]float32 {
	levels := make(map[types.JID]float32)
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	peer := c.peer.ToNonAD()
	if c.groupState == nil {
		if peer.IsEmpty() {
			return levels
		}
		levels[peer] = 0
	} else {
		for i := range c.groupState.Participants {
			participant := &c.groupState.Participants[i]
			if participant.State == participantStateConnected &&
				!c.eng.isOwnAccount(participant.JID) && !c.eng.isOwnAccount(participant.PN) {
				levels[participant.JID.ToNonAD()] = 0
			}
		}
	}
	c.media.mu.Lock()
	defer c.media.mu.Unlock()
	for speaker, meter := range c.media.speakers {
		who := peer
		if c.groupState != nil {
			who = speaker
			if i := rosterIndex(c.groupState, speaker); i >= 0 {
				who = c.groupState.Participants[i].JID.ToNonAD()
			}
		}
		level := meter.level(now)
		if _, listed := levels[who]; !listed && level == 0 {
			delete(c.media.speakers, speaker)
			continue
		}
		levels[who] = max(levels[who], level)
	}
	return levels
}

// heard takes one decoded frame of speaker.
func (c *Call) heard(speaker types.JID, pcm []float32) {
	if c == nil {
		return
	}
	speaker = speaker.ToNonAD()
	now := time.Now()
	c.media.mu.Lock()
	defer c.media.mu.Unlock()
	meter := c.media.speakers[speaker]
	if meter == nil {
		if c.media.speakers == nil {
			c.media.speakers = make(map[types.JID]*levelMeter)
		}
		meter = &levelMeter{}
		c.media.speakers[speaker] = meter
	}
	meter.add(now, pcm)
}

// levelMeter measures how loud the newest frames of one speaker are.
type levelMeter struct {
	frames [levelFrames]levelFrame
	newest int
}

type levelFrame struct {
	until   time.Time // when the frame stops counting
	energy  float64   // the sum of its squared samples
	samples int
}

func (m *levelMeter) add(now time.Time, pcm []float32) {
	if len(pcm) == 0 {
		return
	}
	var energy float64
	for _, s := range pcm {
		energy += float64(s) * float64(s)
	}
	m.newest = (m.newest + 1) % levelFrames
	m.frames[m.newest] = levelFrame{
		until:  now.Add(time.Duration(len(pcm))*time.Second/SampleRate + levelHold),
		energy: energy, samples: len(pcm),
	}
}

func (m *levelMeter) level(now time.Time) float32 {
	var energy float64
	samples := 0
	for i := 0; i < levelFrames && samples < levelSamples; i++ {
		frame := &m.frames[(m.newest-i+levelFrames)%levelFrames]
		if frame.samples == 0 || !now.Before(frame.until) {
			break
		}
		energy += frame.energy
		samples += frame.samples
	}
	if samples == 0 {
		return 0
	}
	if level := math.Sqrt(energy / float64(samples)); level > 0 {
		return float32(min(level, 1))
	}
	return 0 // silence, or a sample that is not a number
}
