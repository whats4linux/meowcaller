package meowcaller

import (
	"context"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// A group update may change who a call belongs to while the user answers, declines or
// hangs up. Fails under the race detector if they read it without the lock.
func TestEndingOrAnsweringWhileGroupUpdateArrives(t *testing.T) {
	for name, act := range map[string]func(*engine, *Call) error{
		"answer": (*engine).answer, "reject": (*engine).reject, "hangup": (*engine).hangup,
	} {
		t.Run(name, func(t *testing.T) {
			eng, call := testEngineWithOutgoingCall()
			eng.calls["CID"].group = true
			var sent waBinary.Node
			eng.sendCallNode = func(_ context.Context, node waBinary.Node) error { sent = node; return nil }
			self, peer := mediaTestJID("111111111111111", 14), mediaTestJID("222222222222222", 0)
			started, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				for tx := uint32(1); tx < 200; tx++ {
					update := mediaTestGroupUpdate(self, peer, peer, peer, tx, false)
					update.CallID, update.CallCreator = "CID", creatorJID()
					eng.applyGroupUpdate(update)
					if tx == 1 {
						close(started)
					}
				}
			}()
			<-started
			if err := act(eng, call); err != nil {
				t.Fatal(err)
			}
			<-done
			if to, _ := sent.Attrs["to"].(types.JID); to != types.NewJID("CID", "call") {
				t.Fatalf("sent to %s", to)
			}
		})
	}
}

// A ringing call that becomes a group call is answered either as it was or as it is
// now, never as a group call with the identity it had before.
func TestAnswerSeesOneStateOfTheCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	m := eng.calls["CID"]
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for group := false; ; group = !group {
			select {
			case <-stop:
				return
			default:
			}
			eng.mu.Lock()
			m.group, m.creator = group, types.EmptyJID // the 1:1 offer named no creator
			if group {
				m.creator = creatorJID()
			}
			eng.mu.Unlock()
		}
	}()
	for i := range 50000 {
		if err := eng.answer(call); err != nil {
			t.Errorf("answer %d: %v", i, err)
			break
		}
		eng.mu.Lock()
		m.acceptSent = false // one accept is all a call gets
		eng.mu.Unlock()
	}
	close(stop)
	<-done
}
