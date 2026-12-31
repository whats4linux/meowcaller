package meowcaller

import (
	"context"
	"errors"
	"fmt"

	"github.com/purpshell/meowcaller/signaling"
	"go.mau.fi/whatsmeow/types"
)

// requestGroupVideo asks the server to turn a group voice call into a video call. Our video
// waits for applyGroupVideoUpgrade.
func (e *engine) requestGroupVideo(callID string) error {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/f2eb31a59f47ae4dd4c88a98f8442d5a7bc8c328/packages/voip/src/call/WaCallVideo.ts#L312-L347
	// NOT VALIDATED: no capture shows the upgrade of a group call.
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	m.localVideo, m.videoGate = true, true
	m.videoTxID++
	transaction, creator, sender := m.videoTxID, m.creator, m.videoTx
	e.mu.Unlock()
	if sender != nil {
		sender.enable(true)
	}

	upright := 0
	err := e.transmitCallNode(context.Background(), signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
		CallID: callID, To: types.NewJID(callID, "call"), CallCreator: creator, WrapperID: e.nextCallNodeID(),
		State: signaling.VideoStateUpgradeRequest, Dec: signaling.VideoDecRequest,
		DeviceOrientation: &upright, TransactionID: transaction,
	}))
	if err == nil {
		return nil
	}
	e.mu.Lock()
	waiting := e.calls[callID] == m && m.videoGate
	if waiting {
		m.localVideo, m.videoGate = false, false
	}
	e.mu.Unlock()
	if waiting && sender != nil {
		sender.disable()
	}
	return fmt.Errorf("meowcaller: request group video: %w", err)
}

// applyGroupVideoUpgrade looks whether update makes a voice call a video call: it names who
// upgraded the call, or is the roster of a video call while we wait for one. If we asked for
// it our camera goes on, else it stays off until StartVideo.
func (e *engine) applyGroupVideoUpgrade(update groupCallUpdate, expected *Call) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/f2eb31a59f47ae4dd4c88a98f8442d5a7bc8c328/packages/voip/src/call/WaCallMediaSession.ts#L1220-L1243
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/voip_control/registry.rs#L1499-L1522 (the roster of a video call grants a pending request)
	// NOT VALIDATED: no capture shows the upgrade of a group call.
	e.mu.Lock()
	m := e.calls[update.CallID]
	if m == nil || m.call == nil || (expected != nil && m.call != expected) {
		e.mu.Unlock()
		return
	}
	asked := m.localVideo && m.videoGate
	if !update.AVUpgraded && !(asked && update.Media == "video") {
		e.mu.Unlock()
		return
	}
	news, sayOff := !m.groupVideo, !m.localVideo && m.call.State() == CallPhaseActive
	m.groupVideo = true
	if asked {
		m.group = true
		m.from = types.NewJID(update.CallID, "call")
	}
	call, to, creator := m.call, m.from, m.creator
	e.mu.Unlock()

	log := e.c.log.With().Str("call_id", update.CallID).Logger()
	if news {
		log.Info().Bool("asked", asked).Msg("group call became a video call")
	}
	if !asked {
		if news && sayOff {
			upright := 0
			if err := e.transmitCallNode(context.Background(), signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
				CallID: update.CallID, To: to, CallCreator: creator, WrapperID: e.nextCallNodeID(),
				State: signaling.VideoStateStopped, DeviceOrientation: &upright,
			})); err != nil {
				log.Warn().Err(err).Msg("video stopped announcement failed")
			}
		}
		return
	}
	if err := e.setVideoEnabled(update.CallID, true); err != nil {
		log.Warn().Err(err).Msg("video enabled announcement failed")
		return
	}
	call.requestVideoKeyframe()
	if fn := call.onVideoStateFn(); fn != nil {
		fn(VideoState{Raw: signaling.VideoStateUpgradeAccept})
	}
}
