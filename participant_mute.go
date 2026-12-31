package meowcaller

import (
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const participantStateConnected = "connected"

// maxParticipantMutes bounds the microphone states one call remembers. A call has at
// most 32 participants; senders that no roster lists yet are remembered as well.
const maxParticipantMutes = 128

// OnParticipantMute registers a callback for the microphone state of anybody else in the
// call, 1:1 or group: true means muted. Participants are named by the non-AD JID that
// GroupState uses, the peer of a 1:1 call by Peer without its device.
//
// States that are already known are replayed on registration, never from inside this
// call. Whoever says nothing is not reported. Somebody who leaves the call muted is
// reported as not muted, as nothing is known of them when they come back.
func (c *Call) OnParticipantMute(fn func(participant types.JID, muted bool)) {
	c.mu.Lock()
	c.onParticipantMute = fn
	c.reportedMutes = nil
	replay := fn != nil && len(c.participantMutes) > 0
	c.mu.Unlock()
	if replay {
		go c.enqueueNotification(c.reportParticipantMutes)
	}
}

// setParticipantMute records the microphone state of the peer, or in a group call of
// sender, and reports it if it is news.
func (c *Call) setParticipantMute(group bool, sender types.JID, muted bool) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/call_ingress.rs#L783-L827
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/wacore/src/voip_control/registry.rs#L1864-L1885 (the reference drops senders that are not connected yet; we keep them, as the callee of a 1:1 call sends its state ahead of its accept)
	c.mu.Lock()
	participant := c.peer.ToNonAD()
	if group {
		participant = sender.ToNonAD()
		if i := rosterIndex(c.groupState, participant); i >= 0 {
			participant = c.groupState.Participants[i].JID.ToNonAD()
		}
	}
	_, known := c.participantMutes[participant]
	if participant.IsEmpty() || (!known && len(c.participantMutes) >= maxParticipantMutes) {
		c.mu.Unlock()
		return
	}
	if c.participantMutes == nil {
		c.participantMutes = make(map[types.JID]bool)
	}
	c.participantMutes[participant] = muted
	c.mu.Unlock()
	c.enqueueNotification(c.reportParticipantMutes)
}

// carryParticipantMutes moves the known microphone states over to a new roster: under the
// JID the roster uses, and without those who were connected and no longer are. The caller
// holds c.mu and still has the previous roster in c.groupState.
func (c *Call) carryParticipantMutes(next *GroupCallState) {
	for participant, muted := range c.participantMutes {
		i := rosterIndex(next, participant)
		if i >= 0 && next.Participants[i].State == participantStateConnected {
			if listed := next.Participants[i].JID.ToNonAD(); listed != participant {
				delete(c.participantMutes, participant)
				c.participantMutes[listed] = muted
			}
			continue
		}
		if before := rosterIndex(c.groupState, participant); before >= 0 &&
			c.groupState.Participants[before].State == participantStateConnected {
			delete(c.participantMutes, participant)
		}
	}
}

// reportParticipantMutes tells the callback every microphone state that it has not heard
// yet. It runs from the notification queue only, so a callback is never entered twice and
// the last thing it hears is the current state.
func (c *Call) reportParticipantMutes() {
	for {
		c.mu.Lock()
		fn := c.onParticipantMute
		participant, muted, news := c.nextMuteReport()
		c.mu.Unlock()
		if fn == nil || !news {
			return
		}
		fn(participant, muted)
	}
}

// nextMuteReport returns one state the callback has not heard, and marks it as heard. The
// caller holds c.mu.
func (c *Call) nextMuteReport() (participant types.JID, muted, news bool) {
	if c.onParticipantMute == nil {
		return types.EmptyJID, false, false
	}
	for participant, muted = range c.participantMutes {
		if told, heard := c.reportedMutes[participant]; heard && told == muted {
			continue
		}
		if c.reportedMutes == nil {
			c.reportedMutes = make(map[types.JID]bool)
		}
		c.reportedMutes[participant] = muted
		return participant, muted, true
	}
	for participant, muted = range c.reportedMutes {
		if _, known := c.participantMutes[participant]; known {
			continue
		}
		delete(c.reportedMutes, participant)
		if muted {
			return participant, false, true
		}
	}
	return types.EmptyJID, false, false
}

// rosterIndex finds user in a roster, by LID or by phone number, or returns -1.
func rosterIndex(state *GroupCallState, user types.JID) int {
	if state == nil || user.IsEmpty() {
		return -1
	}
	user = user.ToNonAD()
	for i := range state.Participants {
		if p := &state.Participants[i]; p.JID.ToNonAD() == user || p.PN.ToNonAD() == user {
			return i
		}
	}
	return -1
}

// groupMuteSender is who announced a microphone state in the group call callID, or empty
// if the stanza does not say. Only the call itself speaks for its participants.
//
// NOT VALIDATED: no capture shows a mute_v2 of a group call. It is read like the raised
// hands and screen shares of one, which come from the call and name a participant.
func groupMuteSender(callNode *waBinary.Node, callID string) types.JID {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/d7a209fb5ec1d67ac2b1a708547f4679f9846924/src/voip/direct_ingress.rs#L474-L484
	attrs := callNode.AttrGetter()
	sender := attrs.OptionalJIDOrEmpty("from")
	if sender.Server == "call" {
		if sender.User != callID {
			return types.EmptyJID
		}
		sender = attrs.OptionalJIDOrEmpty("participant")
	}
	if sender.Server != types.HiddenUserServer && sender.Server != types.DefaultUserServer {
		return types.EmptyJID
	}
	return sender.ToNonAD()
}

// isOwnAccount reports whether jid is a device of the account this client runs on.
func (e *engine) isOwnAccount(jid types.JID) bool {
	if e == nil || e.c == nil || e.c.wa == nil || jid.IsEmpty() {
		return false
	}
	jid = jid.ToNonAD()
	return jid == e.c.wa.Store.GetLID().ToNonAD() || jid == e.c.wa.Store.GetJID().ToNonAD()
}
