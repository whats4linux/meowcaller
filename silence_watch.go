package meowcaller

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// silenceTicks is how many ticks in a row, one a second, an answered call may stay
// silent. After a network dropout SCTP sends again only when its backoff runs out,
// up to 31 s after the first loss. We cap our own backoff, but the peer may not cap
// its own, and a lower limit would then end a call that is about to come back.
const silenceTicks = 35

var (
	errRelaySilent = errors.New("nothing received from the relay")
	errPeerSilent  = errors.New("nothing received from the peer")
)

// silenceWatch finds a dead call that reports no error: the media channel neither
// retransmits nor times out, so packets that vanish look like a quiet call. It
// counts ticks, not time, so a machine that slept starts its count where it was.
type silenceWatch struct {
	relayRx, peerRx       uint64
	relayQuiet, peerQuiet int
}

// tick takes what was received so far, the bytes on the relay connection and the
// peer's packets, and reports why the call is dead, if it is. The relay acknowledges
// the audio we send all the time, whatever the peer does. The peer's silence means
// something only while that connection works and the peer is not muted.
func (w *silenceWatch) tick(relayRx, peerRx uint64, peerMuted bool) error {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/f09ab9d1f29afc8d03e9457d5d195ebcb17e5b79/wacore/src/voip_control/media_stats.rs#L240-L269 (the reference raises an alarm after 3 s without audio and leaves the call up; ending it is ours)
	w.relayQuiet++
	if relayRx != w.relayRx {
		w.relayRx, w.relayQuiet = relayRx, 0
	}
	switch {
	case peerRx != w.peerRx || peerMuted:
		w.peerRx, w.peerQuiet = peerRx, 0
	case w.relayQuiet == 0:
		w.peerQuiet++
	}
	switch {
	case w.relayQuiet >= silenceTicks:
		return errRelaySilent
	case w.peerQuiet >= silenceTicks:
		return errPeerSilent
	}
	return nil
}

// silenceMatters reports whether a silent callID is a dead call, and whether its peer
// is muted or holds the call. Only an answered 1:1 call counts: a peer that still rings
// sends nothing, and in a group we may be alone.
//
// NOT VALIDATED: no capture shows what a muted phone sends, so its silence is taken
// as normal. Nor does one show a phone that put the call on hold; if it does not say so
// with an <interruption>, the call still counts as dead.
func (e *engine) silenceMatters(callID string) (watched, peerMuted bool) {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.group {
		e.mu.Unlock()
		return false, false
	}
	call, answered, peerMuted := m.call, m.answered, m.peerMuted || m.peerHeld
	outgoing := m.direction == CallDirectionOutgoing
	e.mu.Unlock()
	if outgoing {
		answered = call != nil && call.hasPeerAccepted()
	}
	return answered, peerMuted
}

// silentMedia is the media connection as watchSilence sees it.
type silentMedia interface {
	BytesReceived() uint64
	Close() error
}

// watchSilence closes a 1:1 call's media channel once the call is dead, which ends
// the call the way any other media loss does.
func (e *engine) watchSilence(ctx context.Context, callID string, peerRx *atomic.Uint64, media silentMedia) {
	tick := time.Second
	if e.silenceTick > 0 {
		tick = e.silenceTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	var w silenceWatch
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		watched, peerMuted := e.silenceMatters(callID)
		if !watched {
			continue
		}
		if err := w.tick(media.BytesReceived(), peerRx.Load(), peerMuted); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", callID).Int("ticks", silenceTicks).Msg("call is dead, closing its media")
			_ = media.Close()
			return
		}
	}
}
