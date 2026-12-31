package meowcaller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestEndedIsFinal(t *testing.T) {
	call := &Call{id: "CID", phase: CallPhaseActive}
	var phases []CallPhase
	call.OnStateChange(func(phase CallPhase) { phases = append(phases, phase) })
	call.setPhase(CallPhaseEnded)
	for _, late := range []CallPhase{CallPhaseConnecting, CallPhaseActive, CallPhaseRinging, CallPhaseEnded} {
		call.setPhase(late)
		if call.State() != CallPhaseEnded {
			t.Fatalf("phase %d after the end", call.State())
		}
	}
	if len(phases) != 1 || phases[0] != CallPhaseEnded {
		t.Fatalf("reported %v, want only the end", phases)
	}
}

// TestHangupWhileAnsweringEndsTheCall ends a call while its accept is on the way out.
func TestHangupWhileAnsweringEndsTheCall(t *testing.T) {
	for name, engineOf := range map[string]func() (*engine, *Call){
		"1:1":   testEngineWithIncomingCall,
		"group": func() (*engine, *Call) { eng, call, _ := testGroupEngine("GROUP"); return eng, call },
	} {
		t.Run(name, func(t *testing.T) {
			eng, call := engineOf()
			eng.sendCallNode = func(context.Context, waBinary.Node) error {
				eng.onTerminate(call.ID(), "hangup")
				return nil
			}
			var phases []CallPhase
			call.OnStateChange(func(phase CallPhase) { phases = append(phases, phase) })
			if err := call.Answer(); err != nil {
				t.Fatalf("Answer: %v", err)
			}
			if call.State() != CallPhaseEnded || len(phases) != 1 || phases[0] != CallPhaseEnded {
				t.Fatalf("phase %d, reported %v; want only the end", call.State(), phases)
			}
		})
	}
}

// TestNoPhaseIsReportedAfterTheEnd ends calls while another goroutine connects them.
func TestNoPhaseIsReportedAfterTheEnd(t *testing.T) {
	for range 200 {
		eng, call := testEngineWithIncomingCall()
		var mu sync.Mutex
		var events []string
		note := func(event string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, event)
		}
		call.OnStateChange(func(phase CallPhase) {
			if phase == CallPhaseEnded {
				note("ended")
			} else {
				note("phase")
			}
		})
		done := make(chan struct{})
		call.OnEnd(func(string) { note("end"); close(done) })
		var both sync.WaitGroup
		both.Go(func() { call.setPhase(CallPhaseConnecting) })
		both.Go(func() { eng.onTerminate(call.ID(), "hangup") })
		both.Wait()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("OnEnd never fired")
		}
		mu.Lock()
		if n := len(events); n < 2 || events[n-2] != "ended" || events[n-1] != "end" {
			t.Fatalf("reported %v, want the end last", events)
		}
		mu.Unlock()
	}
}

// A callback may end the call it hears of.
func TestHangupFromAPhaseCallback(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	sentTags(eng)
	var phases []CallPhase
	call.OnStateChange(func(phase CallPhase) {
		phases = append(phases, phase)
		if phase == CallPhaseConnecting {
			_ = call.Hangup()
		}
	})
	ends := 0
	call.OnEnd(func(string) { ends++ })
	_ = call.Answer()
	if len(phases) != 2 || phases[1] != CallPhaseEnded || ends != 1 {
		t.Fatalf("reported %v and %d ends, want connecting and one end", phases, ends)
	}
}

func TestSecondAnswerIsRefused(t *testing.T) {
	for name, engineOf := range map[string]func() (*engine, *Call){
		"1:1":   testEngineWithIncomingCall,
		"group": func() (*engine, *Call) { eng, call, _ := testGroupEngine("GROUP"); return eng, call },
	} {
		t.Run(name, func(t *testing.T) {
			eng, call := engineOf()
			accepts := 0
			var during error
			eng.sendCallNode = func(context.Context, waBinary.Node) error {
				if accepts++; accepts == 1 {
					during = call.Answer()
				}
				return nil
			}
			if err := call.Answer(); err != nil {
				t.Fatalf("Answer: %v", err)
			}
			if during == nil {
				t.Fatal("an Answer during the first one was not refused")
			}
			if err := call.Answer(); err == nil {
				t.Fatal("a second Answer was not refused")
			}
			if accepts != 1 {
				t.Fatalf("sent %d accepts, want 1", accepts)
			}
		})
	}
}

func TestGroupAnswerMayBeTriedAgain(t *testing.T) {
	eng, call, _ := testGroupEngine("GROUP")
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return errors.New("offline") }
	if err := call.Answer(); err == nil {
		t.Fatal("Answer reported success")
	}
	sentTags(eng)
	if err := call.Answer(); err != nil {
		t.Fatalf("Answer after a failed one: %v", err)
	}
}

// A voice chat that was left can be joined again under its ID. Whoever still holds the old
// call has no say in the new one.
func TestOldCallLeavesItsSuccessorAlone(t *testing.T) {
	for name, act := range map[string]func(*Call) error{
		"hangup": (*Call).Hangup, "reject": (*Call).Reject, "answer": (*Call).Answer,
	} {
		eng, old, m := activeDirectCall()
		sent := recordNodes(eng)
		eng.finishCall("CID", "over")
		fresh := &Call{eng: eng, id: "CID", peer: old.peer, phase: CallPhaseRinging}
		next := &engineCall{call: fresh, from: m.from, creator: m.creator, direction: CallDirectionIncoming}
		eng.calls["CID"] = next
		_ = act(old)
		if eng.calls["CID"] != next || fresh.State() != CallPhaseRinging || next.acceptSent || len(*sent) != 0 {
			t.Errorf("%s: state %v, answered %v, sent %v", name, fresh.State(), next.acceptSent, tagsOf(*sent))
		}
	}
}
