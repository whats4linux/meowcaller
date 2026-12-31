package meowcaller

import (
	"math/bits"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	// audioReorderWindow is how many packets a stream may be ahead of one that is
	// missing before that one counts as lost, half a second of 60 ms packets. The relay
	// connection is unordered.
	audioReorderWindow = 8
	// audioRestartGap is the jump ahead from which a stream has been restarted instead of
	// having lost everything in between, RFC 3550's MAX_DROPOUT.
	audioRestartGap = 3000
)

// MediaStats is a snapshot of what a call has received. Its counters only grow during the
// call and keep their last value after it.
type MediaStats struct {
	RelayBytes   uint64    // received on the relay connection, of any kind
	AudioPackets uint64    // audio packets of others
	AudioLost    uint64    // audio packets that never came, seen as sequence gaps after reordering
	LastRelay    time.Time // when RelayBytes last grew; zero before
	LastAudio    time.Time // when AudioPackets last grew; zero before
}

// callMedia is what a call knows about the media it receives. Its lock is held only for
// the time of a copy, as the media loop takes it for every packet.
type callMedia struct {
	mu       sync.Mutex
	stats    MediaStats
	speakers map[types.JID]*levelMeter
}

// MediaStats returns what the call has received so far. It is cheap enough to poll.
func (c *Call) MediaStats() MediaStats {
	c.media.mu.Lock()
	defer c.media.mu.Unlock()
	return c.media.stats
}

// relayReceived counts what the relay connection read, SCTP's own acknowledgements
// included.
func (c *Call) relayReceived(bytes int) {
	if c == nil {
		return
	}
	now := time.Now()
	c.media.mu.Lock()
	defer c.media.mu.Unlock()
	c.media.stats.RelayBytes += uint64(bytes)
	c.media.stats.LastRelay = now
}

// audioArrived counts what audioLossWindow.observe says of an audio packet.
func (c *Call) audioArrived(fresh bool, lost uint64) {
	if c == nil {
		return
	}
	now := time.Now()
	c.media.mu.Lock()
	defer c.media.mu.Unlock()
	c.media.stats.AudioLost += lost
	if fresh {
		c.media.stats.AudioPackets++
		c.media.stats.LastAudio = now
	}
}

// audioLossWindow finds the packets of one audio stream that never came. A packet counts
// as lost once, when the stream is audioReorderWindow packets past it, so that the count
// never has to be taken back.
type audioLossWindow struct {
	started bool
	highest uint16
	came    uint32 // bit i is set if the packet highest-i came
}

const audioLossMask = 1<<audioReorderWindow - 1

// observe takes the next packet to arrive. fresh is false for one that came before or was
// given up already; lost is how many packets are given up now.
func (w *audioLossWindow) observe(seq uint16) (fresh bool, lost uint64) {
	ahead := int(int16(seq - w.highest))
	switch {
	case !w.started:
		*w = audioLossWindow{started: true, highest: seq, came: audioLossMask}
		return true, 0
	case ahead >= audioRestartGap || ahead <= -lateAudioWindow:
		lost = uint64(audioReorderWindow - bits.OnesCount32(w.came))
		*w = audioLossWindow{started: true, highest: seq, came: audioLossMask}
		return true, lost
	case ahead > 0:
		leaving := min(ahead, audioReorderWindow)
		lost = uint64(ahead - bits.OnesCount32(w.came>>(audioReorderWindow-leaving)))
		w.came = (w.came<<leaving | 1) & audioLossMask
		w.highest = seq
		return true, lost
	case -ahead >= audioReorderWindow || w.came&(1<<-ahead) != 0:
		return false, 0
	default:
		w.came |= 1 << -ahead
		return true, 0
	}
}
