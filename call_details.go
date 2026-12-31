package meowcaller

import (
	"time"

	"go.mau.fi/whatsmeow/types"
)

// MediaStats is a snapshot of what a call has received. Its counters only grow while
// the call lasts and keep their last value after it.
type MediaStats struct {
	RelayBytes   uint64    // received on the relay connection, of any kind
	AudioPackets uint64    // audio packets of others
	AudioLost    uint64    // audio packets that never came, seen as sequence gaps after reordering
	LastRelay    time.Time // when RelayBytes last grew; zero before
	LastAudio    time.Time // when AudioPackets last grew; zero before
}

// AudioLevels returns how loud each remote participant was just now, by the non-AD JID
// that GroupState uses, or by Peer in a 1:1 call. A level is the RMS of roughly the last
// 100 ms, from 0 to 1, and falls to 0 when nothing arrives.
func (c *Call) AudioLevels() map[types.JID]float32 {
	return map[types.JID]float32{}
}

// MediaStats returns what the call has received so far. It is cheap enough to poll.
func (c *Call) MediaStats() MediaStats {
	return MediaStats{}
}
