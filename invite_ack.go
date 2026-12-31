package meowcaller

import (
	"go.mau.fi/whatsmeow/types"
)

// applyInviteAck takes the server's answer to an invitation into a 1:1 call. The answer
// names people without a transaction and mostly without a state, so it is no roster yet: the
// call and its media stay with the peer until a group update brings one. GroupState already
// shows who was invited, next to us and the peer. It reports false for every other update.
func (e *engine) applyInviteAck(update groupCallUpdate) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/voip_control/group.rs#L89-L141
	// NOT VALIDATED: no capture shows the answer to an invitation into a 1:1 call.
	if update.TransactionID != 0 && update.ConnectedLimit != 0 {
		return false
	}
	e.mu.Lock()
	m := e.calls[update.CallID]
	if m == nil || m.group || m.call == nil || m.call.State() != CallPhaseActive {
		e.mu.Unlock()
		return false
	}
	if update.Relay != nil {
		m.answerRelay = cloneGroupCallUpdate(update).Relay
	}
	call := m.call
	peer := call.Peer()
	if parsed, err := types.ParseJID(m.peerLID); err == nil && !parsed.IsEmpty() {
		peer = parsed
	}
	self, _ := types.ParseJID(m.selfLID)
	e.mu.Unlock()

	state := groupCallStateFromUpdate(update)
	state.TransactionID = 0 // nothing that has one is older
	for _, talking := range []types.JID{self.ToNonAD(), peer.ToNonAD()} {
		if talking.IsEmpty() {
			continue
		}
		i := rosterIndex(&state, talking)
		if i < 0 {
			i = len(state.Participants)
			state.Participants = append(state.Participants, GroupCallParticipant{JID: talking})
		}
		state.Participants[i].State = participantStateConnected
	}
	call.setGroupState(state)
	return true
}

// answersInvite reports whether a stanza ID that the server refuses belongs to an invitation
// into a call that is on, and not to the offer that made the call.
func (e *engine) answersInvite(callID, stanzaID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.calls[callID]
	return m != nil && m.call != nil && m.call.State() == CallPhaseActive &&
		stanzaID != "" && stanzaID != m.offerID
}

// carryParticipantErrors keeps why somebody could not be asked into the call, which the
// server says once, until their state changes. The answer that says it may give no state.
func carryParticipantErrors(before, after *GroupCallState) {
	if before == nil {
		return
	}
	for i := range after.Participants {
		participant := &after.Participants[i]
		if participant.Error != 0 || participant.State == participantStateConnected {
			continue
		}
		j := rosterIndex(before, participant.JID)
		if j < 0 && !participant.PN.IsEmpty() {
			j = rosterIndex(before, participant.PN)
		}
		if j < 0 {
			continue
		}
		if old := before.Participants[j]; old.State == participant.State || old.State == "" {
			participant.Error = old.Error
		}
	}
}
