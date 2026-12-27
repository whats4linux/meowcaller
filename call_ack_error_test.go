package meowcaller

import (
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func callErrorAck(ackType, code string) *waBinary.Node {
	attrs := waBinary.Attrs{"class": "call", "error": code}
	if ackType != "" {
		attrs["type"] = ackType
	}
	return &waBinary.Node{Tag: "ack", Attrs: attrs, Content: []waBinary.Node{{
		Tag: "error", Attrs: waBinary.Attrs{"call-id": "CID"},
	}}}
}

// An error ack on the accept of an answered inbound call does not end it. The
// caller may already be connected (PR #50: a hosted companion rejected first and
// the server acked our accept with error 500).
func TestErrorAckOnAcceptKeepsAnsweredCall(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	recordCallNodes(eng)
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	eng.onCallAck(callErrorAck("accept", "500"))
	if call.State() == CallPhaseEnded {
		t.Fatal("an error ack on our accept ended the answered call")
	}
}

// An error ack on our offer still ends the call: the server refused to place it.
func TestErrorAckOnOfferEndsCall(t *testing.T) {
	for _, ackType := range []string{"offer", ""} {
		eng, call := testEngineWithOutgoingCall()
		eng.onCallAck(callErrorAck(ackType, "403"))
		if call.State() != CallPhaseEnded {
			t.Fatalf("type=%q: an error ack on the offer did not end the call", ackType)
		}
	}
}

// The refusal of an offer need not name the call: the ack repeats the stanza's id. An ack
// with neither, or with the id of something else, says nothing about the call.
func TestErrorAckNamesTheOfferByItsID(t *testing.T) {
	bare := func(attrs waBinary.Attrs) *waBinary.Node {
		attrs["class"], attrs["error"] = "call", "412"
		return &waBinary.Node{Tag: "ack", Attrs: attrs}
	}
	for name, tc := range map[string]struct {
		ack   waBinary.Attrs
		ended bool
	}{
		"offer":         {waBinary.Attrs{"type": "offer", "id": "OFFER"}, true},
		"no type":       {waBinary.Attrs{"id": "OFFER"}, true},
		"another ID":    {waBinary.Attrs{"type": "offer", "id": "INVITE"}, false},
		"no ID":         {waBinary.Attrs{"type": "offer"}, false},
		"another thing": {waBinary.Attrs{"type": "accept", "id": "OFFER"}, false},
	} {
		eng, call := testEngineWithOutgoingCall()
		eng.calls["CID"].offerID = "OFFER"
		eng.calls["OTHER"] = &engineCall{} // has sent no offer
		var reason string
		call.OnEnd(func(r string) { reason = r })
		eng.onCallAck(bare(tc.ack))
		if ended := call.State() == CallPhaseEnded; ended != tc.ended || ended && reason != "server:412" {
			t.Errorf("%s: ended %v, reason %q", name, ended, reason)
		}
	}
}

// servedGroupAck is the server's answer to a group offer as it comes: 207 says that the
// call is on although some of the people could not be asked, and the roster has neither
// the transaction nor the limit nor everybody's state.
func servedGroupAck(status string) *waBinary.Node {
	self, ana, ben := types.NewJID("100", types.HiddenUserServer), types.NewJID("200", types.HiddenUserServer), types.NewJID("300", types.HiddenUserServer)
	user := func(jid types.JID, attrs waBinary.Attrs) waBinary.Node {
		attrs["jid"] = jid
		return waBinary.Node{Tag: "user", Attrs: attrs, Content: []waBinary.Node{{Tag: "device", Attrs: waBinary.Attrs{"jid": jid}}}}
	}
	ack := &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": "OFFER"}, Content: []waBinary.Node{
		{Tag: "group_info", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": self, "media": "audio"}, Content: []waBinary.Node{
			user(self, waBinary.Attrs{}), user(ana, waBinary.Attrs{"state": "invited"}), user(ben, waBinary.Attrs{"error": "487"}),
		}},
		{Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U", "participant_uuid": "P", "self_pid": "1"}},
	}}
	if status != "" {
		ack.Attrs["error"] = status
	}
	return ack
}

func TestServedGroupOfferKeepsItsCall(t *testing.T) {
	for _, status := range []string{"", "0", "207"} {
		eng, call := testEngineWithOutgoingCall()
		eng.calls["CID"].offerID = "OFFER"
		eng.onCallAck(servedGroupAck(status))
		if call.State() == CallPhaseEnded {
			t.Errorf("status %q ended the call", status)
			continue
		}
		installed := eng.calls["CID"].groupUpdate
		if installed == nil || installed.Relay == nil || len(installed.Participants) != 3 {
			t.Errorf("status %q: installed %+v", status, installed)
		}
		if state, ok := call.GroupState(); !ok || len(state.Participants) != 3 || state.Participants[1].State != "invited" || state.Participants[2].State != "" || state.Participants[1].Error != 0 || state.Participants[2].Error != 487 {
			t.Errorf("status %q: state %+v", status, state)
		}

		// What follows is numbered, and counts. If it has no relay, that of the answer stays.
		next := *installed
		next.TransactionID, next.Relay = 1, nil
		if !eng.applyGroupUpdate(next) {
			t.Errorf("status %q: the first group update after it was refused", status)
		}
		if got := eng.calls["CID"].groupUpdate; got.TransactionID != 1 || got.Relay == nil || got.Relay.UUID != "U" {
			t.Errorf("status %q: after the first group update %+v", status, got)
		}
		next.TransactionID, next.Relay = 2, &groupCallRelay{UUID: "NEW"}
		if !eng.applyGroupUpdate(next) || eng.calls["CID"].groupUpdate.Relay.UUID != "NEW" {
			t.Errorf("status %q: a new relay was not taken over", status)
		}
	}
}

func TestServedStatusWithoutARosterKeepsTheCall(t *testing.T) {
	for status, ended := range map[string]bool{"0": false, "207": false, "500": true} {
		eng, call := testEngineWithOutgoingCall()
		eng.calls["CID"].offerID = "OFFER"
		eng.onCallAck(&waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": "OFFER", "error": status}})
		if got := call.State() == CallPhaseEnded; got != ended {
			t.Errorf("status %q: ended %v", status, got)
		}
	}
}
