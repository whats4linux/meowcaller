package meowcaller

import (
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const participantStateConnected = "connected"

// maxParticipantFlags bounds the states of one kind that a call remembers. A call has at
// most 32 participants; senders that no roster lists yet are remembered as well.
const maxParticipantFlags = 128

// participantFlags is one on/off state of everybody else in a call, such as a muted
// microphone, and what its callback was told of it. The call's mu guards it.
type participantFlags struct {
	fn     func(participant types.JID, on bool)
	states map[types.JID]bool // what everybody said last
	told   map[types.JID]bool // what fn was told of them
}

// OnParticipantMute registers a callback for the microphone state of anybody else in the
// call, 1:1 or group: true means muted. Participants are named by the non-AD JID that
// GroupState uses, the peer of a 1:1 call by Peer without its device.
//
// States that are already known are replayed on registration, never from inside this
// call. Whoever says nothing is not reported. Somebody who leaves the call muted is
// reported as not muted, as nothing is known of them when they come back.
func (c *Call) OnParticipantMute(fn func(participant types.JID, muted bool)) {
	c.onParticipantFlags(&c.mutes, fn)
}

// OnHold registers a callback for anybody else putting the call on hold, as a phone does
// when a cellular call comes in: true while they hold it. It names and replays participants
// like OnParticipantMute.
//
// NOT VALIDATED: read from other clients' code; no capture shows a hold.
func (c *Call) OnHold(fn func(participant types.JID, held bool)) {
	c.onParticipantFlags(&c.holds, fn)
}

func (c *Call) onParticipantFlags(flags *participantFlags, fn func(types.JID, bool)) {
	c.mu.Lock()
	flags.fn = fn
	flags.told = nil
	replay := fn != nil && len(flags.states) > 0
	c.mu.Unlock()
	if replay {
		go c.enqueueNotification(func() { c.reportParticipantFlags(flags) })
	}
}

// setParticipantFlag records a state of the peer, or in a group call of sender, and reports
// it if it is news.
func (c *Call) setParticipantFlag(flags *participantFlags, group bool, sender types.JID, on bool) {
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
	_, known := flags.states[participant]
	if participant.IsEmpty() || (!known && len(flags.states) >= maxParticipantFlags) {
		c.mu.Unlock()
		return
	}
	if flags.states == nil {
		flags.states = make(map[types.JID]bool)
	}
	flags.states[participant] = on
	c.mu.Unlock()
	c.enqueueNotification(func() { c.reportParticipantFlags(flags) })
}

// carryParticipantFlags moves the known states over to a new roster: under the JID the
// roster uses, and without those who were connected and no longer are. The caller holds
// c.mu and still has the previous roster in c.groupState.
func (c *Call) carryParticipantFlags(flags *participantFlags, next *GroupCallState) {
	for participant, on := range flags.states {
		i := rosterIndex(next, participant)
		if i >= 0 && next.Participants[i].State == participantStateConnected {
			if listed := next.Participants[i].JID.ToNonAD(); listed != participant {
				delete(flags.states, participant)
				flags.states[listed] = on
			}
			continue
		}
		if before := rosterIndex(c.groupState, participant); before >= 0 &&
			c.groupState.Participants[before].State == participantStateConnected {
			delete(flags.states, participant)
		}
	}
}

// reportParticipantFlags tells the callback every state that it has not heard yet. It runs
// from the notification queue only, so a callback is never entered twice and the last thing
// it hears is the current state.
func (c *Call) reportParticipantFlags(flags *participantFlags) {
	for {
		c.mu.Lock()
		fn := flags.fn
		participant, on, news := flags.nextReport()
		c.mu.Unlock()
		if fn == nil || !news {
			return
		}
		fn(participant, on)
	}
}

// nextReport returns one state the callback has not heard, and marks it as heard.
func (f *participantFlags) nextReport() (participant types.JID, on, news bool) {
	if f.fn == nil {
		return types.EmptyJID, false, false
	}
	for participant, on = range f.states {
		if told, heard := f.told[participant]; heard && told == on {
			continue
		}
		if f.told == nil {
			f.told = make(map[types.JID]bool)
		}
		f.told[participant] = on
		return participant, on, true
	}
	for participant, on = range f.told {
		if _, known := f.states[participant]; known {
			continue
		}
		delete(f.told, participant)
		if on {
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

// setSenderFlag records what callNode says of its sender: the peer, or in a group call the
// participant it names. Another device of our own account says nothing about others.
func (e *engine) setSenderFlag(call *Call, group bool, flags *participantFlags, callNode *waBinary.Node, on bool) {
	sender := groupSender(callNode, call.id)
	if group && (sender.IsEmpty() || e.isOwnAccount(sender)) {
		e.c.log.Debug().Str("call_id", call.id).Msg("stanza of a group call names no other participant")
		return
	}
	call.setParticipantFlag(flags, group, sender, on)
}

// notePeer lets note record something in the state of callID, and returns its call, or nil,
// and whether that is a group call.
func (e *engine) notePeer(callID string, note func(m *engineCall)) (call *Call, group bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.calls[callID]
	if m == nil {
		return nil, false
	}
	note(m)
	return m.call, m.group
}

// onInterruption takes an <interruption>: its sender puts the call on hold or comes back.
func (e *engine) onInterruption(callNode, action *waBinary.Node) {
	// Source of truth: https://github.com/Auties00/Cobalt/blob/cb9fbf172507626948fbc3611d0a6fb00bb3a0f1/modules/lib/src/main/java/com/github/auties00/cobalt/calls/signaling/incall/InterruptionStanza.java#L12-L60
	// NOT VALIDATED: read from other clients' code; no capture shows one, nor what its types mean.
	attrs := action.AttrGetter()
	callID, state := attrs.OptionalString("call-id"), attrs.OptionalString("state")
	e.c.log.Info().Str("call_id", callID).Str("state", state).Str("type", attrs.OptionalString("type")).Msg("interruption observed")
	if state != "begin" && state != "end" {
		return
	}
	held := state == "begin"
	if call, group := e.notePeer(callID, func(m *engineCall) { m.peerHeld = held }); call != nil {
		e.setSenderFlag(call, group, &call.holds, callNode, held)
	}
}

// groupSender is who announced a state of theirs in the group call callID, or empty if the
// stanza does not say. Only the call itself speaks for its participants.
//
// NOT VALIDATED: no capture shows a mute_v2 or an interruption of a group call. They are
// read like the raised hands and screen shares of one, which come from the call and name a
// participant.
func groupSender(callNode *waBinary.Node, callID string) types.JID {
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
