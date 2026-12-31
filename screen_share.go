package meowcaller

import (
	"context"
	"errors"

	"github.com/purpshell/meowcaller/signaling"
)

// setScreenShare announces that our video carries the screen from now on, or no longer. The
// state already in force is not announced again.
func (e *engine) setScreenShare(callID string, active bool, screenShareID *uint32) error {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/f2eb31a59f47ae4dd4c88a98f8442d5a7bc8c328/packages/voip/src/call/WaCallAnnouncements.ts#L126-L166
	if err := e.requireRawCallAdapter(); err != nil {
		return err
	}
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded || m.creator.IsEmpty() {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	if m.sharingScreen == active {
		e.mu.Unlock()
		return nil
	}
	if active && m.call.State() != CallPhaseActive {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	if active && (!m.localVideo || m.videoGate) {
		e.mu.Unlock()
		return errors.New("meowcaller: call carries no video of ours to share the screen on")
	}
	m.screenShareID++
	if active && screenShareID != nil {
		m.screenShareID = *screenShareID
	}
	m.sharingScreen = active
	call, to, creator, id := m.call, m.from, m.creator, m.screenShareID
	participant := e.c.wa.Store.GetLID().ToNonAD()
	e.mu.Unlock()

	state := signaling.ScreenShareStopped
	if active {
		state = signaling.ScreenShareStarted
	}
	err := e.transmitCallNode(context.Background(),
		signaling.BuildScreenShare(callID, to, creator, e.nextCallNodeID(), state, &id))
	if err != nil {
		e.mu.Lock()
		if m.screenShareID == id { // nobody was told, and nothing newer is under way
			m.sharingScreen = !active
		}
		e.mu.Unlock()
		return err
	}
	e.mu.Lock()
	over := e.calls[callID] != m
	e.mu.Unlock()
	if over {
		return errors.New("meowcaller: call ended before the screen share was announced")
	}
	call.dispatchScreenShare(ScreenShareState{
		Participant: participant, Active: active, Version: 2, ScreenShareID: id, HasScreenShareID: true,
	})
	call.requestVideoKeyframe() // the picture changes its source
	return nil
}

// endScreenShare ends our screen share, if there is one, before our video goes off: what
// goes out when it comes back is the camera.
func (e *engine) endScreenShare(callID string) {
	e.mu.Lock()
	m := e.calls[callID]
	sharing := m != nil && m.sharingScreen
	e.mu.Unlock()
	if !sharing {
		return
	}
	if err := e.setScreenShare(callID, false, nil); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Msg("end of the screen share not announced")
	}
}
