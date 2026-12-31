package meowcaller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

var (
	vcGroup   = types.NewJID("120363000000000001", types.GroupServer)
	vcCreator = types.JID{User: "200002", Server: types.HiddenUserServer, Device: 2}
	vcSelf    = types.JID{User: "100001", Server: types.HiddenUserServer, Device: 5}
	vcCall    = types.NewJID("CID", "call")
)

// voiceChatServer answers the lobby requests of a client and keeps what it sends.
type voiceChatServer struct {
	*engine
	mu     sync.Mutex
	sent   []string // "accept", "terminate"…, a lobby request included
	nodes  []waBinary.Node
	answer func(ctx context.Context, id string) (*waBinary.Node, error)
	rang   int
}

func newVoiceChatServer(t *testing.T) *voiceChatServer {
	t.Helper()
	jid := types.JID{User: "46700000001", Server: types.DefaultUserServer, Device: 5}
	client := NewClient(whatsmeow.NewClient(&store.Device{ID: &jid, LID: vcSelf}, waLog.Noop))
	s := &voiceChatServer{engine: client.eng}
	client.OnIncomingCall(func(*Call) { s.rang++ })
	s.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		s.record(node)
		return nil
	}
	s.requestCallNode = func(ctx context.Context, node waBinary.Node, id string) (*waBinary.Node, error) {
		s.record(node)
		return s.answer(ctx, id)
	}
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) { return vcLobbyAck(id, vcCreator), nil }
	return s
}

func (s *voiceChatServer) record(node waBinary.Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, node.GetChildren()[0].Tag)
	s.nodes = append(s.nodes, node)
}

func (s *voiceChatServer) actions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

func (s *voiceChatServer) wantActions(t *testing.T, want ...string) {
	t.Helper()
	if got := s.actions(); !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
}

// wantNoCall: nothing is left of a join.
func (s *voiceChatServer) wantNoCall(t *testing.T) {
	t.Helper()
	if s.lookup("CID") != nil {
		t.Fatal("a half joined call is left")
	}
}

func vcOffer(change func(at waBinary.Attrs), children ...waBinary.Node) *events.CallOffer {
	at := waBinary.Attrs{"call-id": "CID", "call-creator": vcCreator, "group-jid": vcGroup, "lightweight": "1"}
	if change != nil {
		change(at)
	}
	return &events.CallOffer{
		BasicCallMeta: types.BasicCallMeta{From: vcCreator, CallID: "CID", CallCreator: vcCreator, GroupJID: vcGroup},
		Data:          &waBinary.Node{Tag: "offer", Attrs: at, Content: children},
	}
}

// vcRoster is a group_info with these devices in the call.
func vcRoster(transaction string, connected ...types.JID) waBinary.Node {
	info := waBinary.Node{Tag: "group_info", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": vcCreator, "group-jid": vcGroup, "media": "audio"}}
	if transaction != "" {
		info.Attrs["transaction-id"], info.Attrs["connected-limit"] = transaction, "32"
	}
	var users []waBinary.Node
	for i, device := range connected {
		users = append(users, waBinary.Node{Tag: "user", Attrs: waBinary.Attrs{"jid": device.ToNonAD(), "state": "connected"}, Content: []waBinary.Node{
			{Tag: "device", Attrs: waBinary.Attrs{"jid": device, "pid": fmt.Sprint(i + 1)}},
		}})
	}
	info.Content = users
	return info
}

func vcLobbyAck(id string, connected ...types.JID) *waBinary.Node {
	return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "lobby", "id": id, "from": vcCall}, Content: []waBinary.Node{vcRoster("", connected...)}}
}

func vcInvite() *events.CallOffer {
	return vcOffer(func(at waBinary.Attrs) { at["joinable"] = "1" }, vcRoster("4", vcCreator))
}

func vcUpdate(transaction string, connected ...types.JID) *waBinary.Node {
	return &waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"from": vcCall, "id": "U" + transaction, "t": "1"}, Content: []waBinary.Node{{
		Tag: "group_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": vcCreator}, Content: []waBinary.Node{vcRoster(transaction, connected...)},
	}}}
}

func vcTerminate(from types.JID) *events.CallTerminate {
	return &events.CallTerminate{BasicCallMeta: types.BasicCallMeta{From: from, CallID: "CID", CallCreator: vcCreator}}
}

func (s *voiceChatServer) terminated(from types.JID) {
	s.onVoiceChatTerminate(vcTerminate(from))
	s.onTerminate("CID", "")
}

func TestJoinVoiceChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		call, err := s.c.JoinVoiceChat(t.Context(), "CID")
		if err != nil {
			t.Fatal(err)
		}
		s.wantActions(t, "lobby", "preaccept", "accept")
		for _, node := range s.nodes {
			at := node.GetChildren()[0].Attrs
			if node.Attrs["to"] != vcCall || node.Attrs["id"] == "" || at["call-id"] != "CID" || at["call-creator"] != vcCreator {
				t.Fatalf("stanza %v", node)
			}
		}
		if _, query := s.nodes[0].GetChildren()[0].Attrs["query"]; query {
			t.Fatal("it only asked who is in it")
		}
		state, ok := call.GroupState()
		if call.ID() != "CID" || call.State() != CallPhaseConnecting || !ok || len(state.Participants) != 1 || state.Participants[0].JID != vcCreator.ToNonAD() {
			t.Fatalf("%v %+v", call.State(), state)
		}
		if m := s.lookup("CID"); m == nil || m.call != call || !m.group || !m.answered || m.selfLID != vcSelf.String() || m.creator != vcCreator || m.localVideo {
			t.Fatalf("%+v", m)
		}
		if s.rang != 0 {
			t.Fatal("it rang")
		}
		if err := call.Hangup(); err != nil {
			t.Fatal(err)
		}
		s.wantActions(t, "lobby", "preaccept", "accept", "terminate")
		// It goes on without us, and can be joined again.
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err != nil {
			t.Fatal(err)
		}
		s.finishCall("CID", "test")
	})
}

func TestJoinVoiceChatNeedsAnAnnouncement(t *testing.T) {
	for name, heard := range map[string]func(s *voiceChatServer){
		"none":             func(s *voiceChatServer) {},
		"a group call":     func(s *voiceChatServer) { s.onOffer(vcOffer(func(at waBinary.Attrs) { delete(at, "lightweight") })) },
		"ended by server":  func(s *voiceChatServer) { s.onOffer(vcOffer(nil)); s.terminated(vcCall) },
		"ended by creator": func(s *voiceChatServer) { s.onOffer(vcOffer(nil)); s.terminated(vcCreator) },
		"over in an offer": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil))
			s.onOffer(vcOffer(func(at waBinary.Attrs) { at["is_call_ended"] = "1" }))
		},
		"too long ago": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil))
			s.voiceChats[0].heard = time.Now().Add(-voiceChatMaxAge - time.Second)
		},
		"pushed out": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil))
			for i := range maxVoiceChats {
				s.onOffer(vcOffer(func(at waBinary.Attrs) { at["call-id"] = fmt.Sprint("OTHER", i) }))
			}
			if len(s.voiceChats) != maxVoiceChats {
				t.Errorf("%d voice chats are kept", len(s.voiceChats))
			}
		},
	} {
		s := newVoiceChatServer(t)
		s.c.offerGate = func(IncomingOffer) bool { return false }
		heard(s)
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := s.c.VoiceChatRoster(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) {
			t.Errorf("%s: roster: %v", name, err)
		}
		if sent := s.actions(); len(sent) != 0 {
			t.Errorf("%s: sent %v", name, sent)
		}
	}
}

// What the app's gate thinks of ringing says nothing about joining, and somebody who only
// leaves does not end the voice chat.
func TestJoinVoiceChatAfterOddAnnouncements(t *testing.T) {
	for name, heard := range map[string]func(s *voiceChatServer){
		"twice": func(s *voiceChatServer) { s.onOffer(vcOffer(nil)); s.onOffer(vcOffer(nil)) },
		"from the offline queue": func(s *voiceChatServer) {
			s.markStaleOffer("CID")
			s.onOffer(vcOffer(nil))
		},
		"with a broken roster": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil, waBinary.Node{Tag: "group_info"}))
		},
		"a member left": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil))
			s.terminated(types.JID{User: "300003", Server: types.HiddenUserServer, Device: 1})
		},
		"another one ended": func(s *voiceChatServer) {
			s.onOffer(vcOffer(nil))
			ev := vcTerminate(vcCreator)
			ev.CallID = "OTHER"
			s.onVoiceChatTerminate(ev)
		},
		"an invitation that was refused": func(s *voiceChatServer) { s.onOffer(vcInvite()) },
	} {
		s := newVoiceChatServer(t)
		s.c.offerGate = func(IncomingOffer) bool { return false }
		heard(s)
		if n := len(s.voiceChats); n != 1 {
			t.Errorf("%s: %d voice chats", name, n)
		}
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		s.finishCall("CID", "test")
	}
}

func TestJoinVoiceChatTwice(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	call, err := s.c.JoinVoiceChat(t.Context(), "CID")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatJoined) {
		t.Fatal(err)
	}
	if s.lookup("CID").call != call {
		t.Fatal("the call was replaced")
	}
	// Nor does an offer of the same call replace it, or ring.
	s.onOffer(vcInvite())
	s.onOffer(vcOffer(nil))
	if s.lookup("CID").call != call || s.rang != 0 {
		t.Fatal("an offer took the place of the call")
	}
	s.finishCall("CID", "test")
}

// Whoever is rung answers, there is nothing to ask.
func TestJoinVoiceChatThatRings(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcInvite())
	if s.rang != 1 {
		t.Fatal("it does not ring")
	}
	if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatJoined) {
		t.Fatal(err)
	}
	s.wantActions(t, "preaccept")
}

func TestJoinVoiceChatRefused(t *testing.T) {
	for _, code := range []string{"401", "403", "404", "405", "411", "412", "429", "431", "432", "500", "999"} {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
			return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "lobby", "id": id, "error": code}}, nil
		}
		_, err := s.c.JoinVoiceChat(t.Context(), "CID")
		var refused *VoiceChatRefusedError
		if !errors.As(err, &refused) || refused.Code != code {
			t.Errorf("%s: %v", code, err)
		}
		if _, err := s.c.VoiceChatRoster(t.Context(), "CID"); !errors.As(err, &refused) || refused.Code != code {
			t.Errorf("%s: roster: %v", code, err)
		}
		s.wantActions(t, "lobby", "lobby") // the server never let us in: nothing to leave
		s.wantNoCall(t)
	}
	if s := (&VoiceChatRefusedError{Code: "403"}).Error(); s != "meowcaller: the server refused the voice chat: 403" {
		t.Error(s)
	}
}

func TestJoinVoiceChatWithOddAnswers(t *testing.T) {
	broken := errors.New("no connection")
	for name, tc := range map[string]struct {
		answer func(id string) (*waBinary.Node, error)
		over   bool
	}{
		"not sent":        {answer: func(string) (*waBinary.Node, error) { return nil, broken }},
		"connection lost": {answer: func(string) (*waBinary.Node, error) { return &waBinary.Node{Tag: "xmlstreamend"}, nil }},
		"nothing in it": {answer: func(id string) (*waBinary.Node, error) {
			return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"id": id}}, nil
		}},
		"of another group": {answer: func(id string) (*waBinary.Node, error) {
			ack := vcLobbyAck(id, vcCreator)
			ack.GetChildren()[0].Attrs["group-jid"] = types.NewJID("999", types.GroupServer)
			return ack, nil
		}},
		"nobody is in it": {answer: func(id string) (*waBinary.Node, error) { return vcLobbyAck(id), nil }, over: true},
	} {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		s.answer = func(_ context.Context, id string) (*waBinary.Node, error) { return tc.answer(id) }
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err == nil || errors.Is(err, ErrVoiceChatOver) != tc.over {
			t.Errorf("%s: %v", name, err)
		}
		s.wantActions(t, "lobby", "terminate")
		s.wantNoCall(t)
		if kept := len(s.voiceChats) == 1; kept == tc.over {
			t.Errorf("%s: still known: %v", name, kept)
		}
	}
}

// No answer at all, the user gives up, or the voice chat ends meanwhile.
func TestJoinVoiceChatWithoutAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent := func(ctx context.Context, _ string) (*waBinary.Node, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		s := newVoiceChatServer(t)
		s.answer = silent
		s.onOffer(vcOffer(nil))
		began := time.Now()
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if d := time.Since(began); d != voiceChatLobbyTimeout {
			t.Fatalf("it took %v", d)
		}
		s.wantActions(t, "lobby", "terminate")
		s.wantNoCall(t)

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		if _, err := s.c.JoinVoiceChat(ctx, "CID"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		s.wantActions(t, "lobby", "terminate", "lobby", "terminate")
		s.wantNoCall(t)

		time.AfterFunc(time.Second, func() { s.terminated(vcCall) })
		began = time.Now()
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) || time.Since(began) != time.Second {
			t.Fatal(err, time.Since(began))
		}
		s.wantActions(t, "lobby", "terminate", "lobby", "terminate", "lobby") // it is over, nothing to leave
		s.wantNoCall(t)
	})
}

// It ends in the moment between the answer and our accept.
func TestJoinVoiceChatThatEndsOnTheWay(t *testing.T) {
	for _, last := range []string{"lobby", "preaccept", "accept"} {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		end := func(node waBinary.Node) {
			s.record(node)
			if node.GetChildren()[0].Tag == last {
				s.terminated(vcCall)
			}
		}
		s.sendCallNode = func(_ context.Context, node waBinary.Node) error { end(node); return nil }
		s.requestCallNode = func(_ context.Context, node waBinary.Node, id string) (*waBinary.Node, error) {
			end(node)
			return vcLobbyAck(id, vcCreator), nil
		}
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) {
			t.Fatalf("%s: %v", last, err)
		}
		if sent := s.actions(); sent[len(sent)-1] != last {
			t.Fatalf("%s: sent %v", last, sent)
		}
		s.wantNoCall(t)
	}
}

func TestJoinVoiceChatThatCannotBeSent(t *testing.T) {
	for _, last := range []string{"preaccept", "accept"} {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		s.sendCallNode = func(_ context.Context, node waBinary.Node) error {
			s.record(node)
			if tag := node.GetChildren()[0].Tag; tag == last || tag == "terminate" {
				return errors.New("no connection")
			}
			return nil
		}
		if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err == nil {
			t.Fatalf("%s: joined", last)
		}
		if sent := s.actions(); sent[len(sent)-2] != last || sent[len(sent)-1] != "terminate" {
			t.Fatalf("%s: sent %v", last, sent)
		}
		s.wantNoCall(t)
	}
}

// Somebody rings us while we ask to be let in: that offer can be accepted, so it is, and
// whatever the lobby answers no longer matters. Either way there is one call.
func TestInvitedWhileJoiningVoiceChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		s.answer = func(ctx context.Context, _ string) (*waBinary.Node, error) {
			time.Sleep(time.Second)
			s.onOffer(vcOffer(nil)) // told once more: no way in
			time.Sleep(time.Second)
			s.onOffer(vcInvite())
			s.onOffer(vcInvite())
			<-ctx.Done()
			return nil, ctx.Err()
		}
		began := time.Now()
		call, err := s.c.JoinVoiceChat(t.Context(), "CID")
		if err != nil || time.Since(began) != 2*time.Second {
			t.Fatal(err, time.Since(began))
		}
		s.wantActions(t, "lobby", "preaccept", "accept")
		if state, _ := call.GroupState(); state.TransactionID != 4 || len(state.Participants) != 1 {
			t.Fatalf("%+v", state)
		}
		if s.rang != 0 || s.lookup("CID").call != call {
			t.Fatal("there are two calls")
		}
		s.finishCall("CID", "test")
	})
}

// The roster may overtake the answer to the lobby request, which then is the older one.
func TestVoiceChatUpdateOvertakesTheLobby(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	other := types.JID{User: "300003", Server: types.HiddenUserServer, Device: 1}
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
		s.onUnknownCallEvent(vcUpdate("7", vcCreator, other))
		return vcLobbyAck(id, vcCreator), nil
	}
	call, err := s.c.JoinVoiceChat(t.Context(), "CID")
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := call.GroupState(); state.TransactionID != 7 || len(state.Participants) != 2 {
		t.Fatalf("%+v", state)
	}
	s.finishCall("CID", "test")
}

// Accepting can be refused too. Only then does an error on an accept end a call.
func TestVoiceChatAcceptRefused(t *testing.T) {
	refuse := func(s *voiceChatServer, tag string) {
		s.mu.Lock()
		i := slices.Index(s.sent, tag)
		id := s.nodes[i].Attrs["id"]
		s.mu.Unlock()
		s.onCallAck(&waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": tag, "id": id, "error": "403"}})
	}
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	call, err := s.c.JoinVoiceChat(t.Context(), "CID")
	if err != nil {
		t.Fatal(err)
	}
	var reason string
	call.OnEnd(func(r string) { reason = r })
	refuse(s, "preaccept")
	if call.State() == CallPhaseEnded {
		t.Fatal("a refused preaccept ended the call")
	}
	refuse(s, "accept")
	if call.State() != CallPhaseEnded || reason != "server:403" {
		t.Fatalf("%v %q", call.State(), reason)
	}
	s.wantActions(t, "lobby", "preaccept", "accept", "terminate")
	s.wantNoCall(t)

	// At once, before the call was handed out.
	s = newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	s.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		s.record(node)
		if tag := node.GetChildren()[0].Tag; tag == "accept" {
			refuse(s, tag)
		}
		return nil
	}
	_, err = s.c.JoinVoiceChat(t.Context(), "CID")
	var refused *VoiceChatRefusedError
	if !errors.As(err, &refused) || refused.Code != "403" {
		t.Fatal(err)
	}
	s.wantActions(t, "lobby", "preaccept", "accept", "terminate")
	s.wantNoCall(t)
}

// Let in, but the relay or the key never comes: the call ends by itself. Alone in it there
// is nobody to give us a key, so it goes on.
func TestJoinedVoiceChatStaysSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		call, err := s.c.JoinVoiceChat(t.Context(), "CID")
		if err != nil {
			t.Fatal(err)
		}
		var reason atomic.Value
		call.OnEnd(func(r string) { reason.Store(r) })
		time.Sleep(voiceChatMediaLooks*voiceChatMediaTick - time.Second)
		synctest.Wait()
		if reason.Load() != nil {
			t.Fatal("it ended too early")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := reason.Load(); got != "join_timeout" {
			t.Fatalf("reason %v", got)
		}
		s.wantActions(t, "lobby", "preaccept", "accept", "terminate")
		s.wantNoCall(t)

		if call, err = s.c.JoinVoiceChat(t.Context(), "CID"); err != nil {
			t.Fatal(err)
		}
		s.onUnknownCallEvent(vcUpdate("9", vcSelf)) // the others left
		time.Sleep(2 * voiceChatMediaLooks * voiceChatMediaTick)
		synctest.Wait()
		if call.State() == CallPhaseEnded {
			t.Fatal("it ended although nobody else is in it")
		}
		s.finishCall("CID", "test")

		if call, err = s.c.JoinVoiceChat(t.Context(), "CID"); err != nil {
			t.Fatal(err)
		}
		s.engine.mu.Lock()
		s.calls["CID"].started = true
		s.engine.mu.Unlock()
		time.Sleep(2 * voiceChatMediaLooks * voiceChatMediaTick)
		synctest.Wait()
		if call.State() == CallPhaseEnded {
			t.Fatal("it ended although media runs")
		}
		s.finishCall("CID", "test")
	})
}

func TestVoiceChatLobbyAsksForAKey(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
		ack := vcLobbyAck(id, vcSelf) // nobody to send a key to
		at := ack.GetChildren()[0].Attrs
		at["rekey"], at["transaction-id"] = "1", "3"
		return ack, nil
	}
	if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err != nil {
		t.Fatal(err)
	}
	if m := s.lookup("CID"); !m.hasGroupRekeyClaim || m.groupRekeyClaimTxID != 3 {
		t.Fatalf("nobody answers the rekey: %+v", m)
	}
	s.finishCall("CID", "test")
}

func TestVoiceChatRoster(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	state, err := s.c.VoiceChatRoster(t.Context(), "CID")
	if err != nil || len(state.Participants) != 1 || state.Participants[0].State != "connected" {
		t.Fatalf("%+v %v", state, err)
	}
	if s.nodes[0].GetChildren()[0].Attrs["query"] != "1" {
		t.Fatalf("it asked to be let in: %v", s.nodes[0])
	}
	s.wantActions(t, "lobby")
	s.wantNoCall(t)
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) { return vcLobbyAck(id), nil }
	if _, err = s.c.VoiceChatRoster(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) {
		t.Fatal(err)
	}
	if _, err = s.c.VoiceChatRoster(t.Context(), "CID"); !errors.Is(err, ErrVoiceChatOver) {
		t.Fatal(err)
	}
	s.wantActions(t, "lobby", "lobby") // the last one was not asked any more
}

func TestJoinVoiceChatWithoutAccountOrAdapter(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	s.c.wa.Store.LID = types.EmptyJID
	if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err == nil {
		t.Fatal("joined without a LID")
	}
	s.rawCallHookErr = errors.New("layout changed")
	if _, err := s.c.JoinVoiceChat(t.Context(), "CID"); err == nil {
		t.Fatal("joined without the adapter")
	}
	if _, err := s.c.VoiceChatRoster(t.Context(), "CID"); err == nil {
		t.Fatal("asked without the adapter")
	}
	s.wantActions(t)
}

// Everything at once: joins, offers, updates and ends of the same voice chat.
func TestVoiceChatRaces(t *testing.T) {
	s := newVoiceChatServer(t)
	s.c.offerGate = func(IncomingOffer) bool { return false }
	var wg sync.WaitGroup
	for i := range 8 {
		for _, f := range []func(){
			func() { s.onOffer(vcOffer(nil)) },
			func() { s.onOffer(vcInvite()) },
			func() { s.onUnknownCallEvent(vcUpdate(fmt.Sprint(i+1), vcCreator)) },
			func() { _, _ = s.c.VoiceChatRoster(t.Context(), "CID") },
			func() {
				if call, err := s.c.JoinVoiceChat(t.Context(), "CID"); err == nil {
					_ = call.Hangup()
				}
			},
			func() {
				if i%4 == 3 {
					s.terminated(vcCall)
				}
			},
		} {
			wg.Go(f)
		}
	}
	wg.Wait()
	s.wantNoCall(t)
}

// Joining and being rung at the same moment is one call, whoever is first.
func TestVoiceChatJoinOrRing(t *testing.T) {
	for i := range 200 {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		if i%2 == 0 {
			s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
				return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"id": id, "error": "403"}}, nil
			}
		}
		var joined bool
		var wg sync.WaitGroup
		wg.Go(func() { s.onOffer(vcInvite()) })
		wg.Go(func() {
			_, err := s.c.JoinVoiceChat(t.Context(), "CID")
			joined = err == nil
		})
		wg.Wait()
		if joined == (s.rang == 1) || s.rang > 1 {
			t.Fatalf("round %d: joined %v, rang %d times", i, joined, s.rang)
		}
		if s.lookup("CID") == nil {
			t.Fatalf("round %d: no call is left", i)
		}
		s.finishCall("CID", "test")
	}
}

// The user gives up just when the answer comes.
func TestJoinVoiceChatCancelledAtTheDoor(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	ctx, cancel := context.WithCancel(t.Context())
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
		cancel()
		return vcLobbyAck(id, vcCreator), nil
	}
	if _, err := s.c.JoinVoiceChat(ctx, "CID"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.wantActions(t, "lobby", "terminate")
	s.wantNoCall(t)
}

// The join begins while the app is asked whether the invitation may ring.
func TestJoinVoiceChatWhileTheGateThinks(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	s.c.offerGate = func(offer IncomingOffer) bool {
		if _, err := s.c.JoinVoiceChat(t.Context(), offer.CallID); err != nil {
			t.Error(err)
		}
		return true
	}
	s.onOffer(vcInvite())
	if s.rang != 0 || s.lookup("CID") == nil || s.lookup("CID").join == nil {
		t.Fatal("the invitation replaced the join")
	}
	s.finishCall("CID", "test")
}

// The join has accepted the call. Answering it as well would be a second accept.
func TestJoinedVoiceChatIsAnswered(t *testing.T) {
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	call, err := s.c.JoinVoiceChat(t.Context(), "CID")
	if err != nil {
		t.Fatal(err)
	}
	if err := call.Answer(); err == nil {
		t.Fatal("answered once more")
	}
	s.wantActions(t, "lobby", "preaccept", "accept")
	s.finishCall("CID", "test")
}

// The answer of the lobby may be of the same transaction as the group update after it, and
// know less: it must not take that one's place.
func TestVoiceChatUpdateCompletesTheLobby(t *testing.T) {
	other := types.JID{User: "300003", Server: types.HiddenUserServer, Device: 1}
	s := newVoiceChatServer(t)
	s.onOffer(vcOffer(nil))
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
		ack := vcLobbyAck(id, vcCreator)
		ack.Content = []waBinary.Node{vcRoster("4", vcCreator), {
			Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U", "participant_uuid": "P", "self_pid": "1"},
			Content: []waBinary.Node{{Tag: "key", Content: []byte("key")}},
		}}
		return ack, nil
	}
	call, err := s.c.JoinVoiceChat(t.Context(), "CID")
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := call.GroupState(); len(state.Participants) != 1 {
		t.Fatalf("%+v before the update", state)
	}
	var told GroupCallState
	call.OnGroupState(func(state GroupCallState) { told = state })
	s.onUnknownCallEvent(vcUpdate("4", vcCreator, other))
	if state, _ := call.GroupState(); state.TransactionID != 4 || len(state.Participants) != 2 || len(told.Participants) != 2 {
		t.Fatalf("%+v, told %+v", state, told)
	}
	m := s.lookup("CID")
	if len(m.groupUpdate.Participants) != 2 || m.groupUpdate.Relay == nil || string(m.groupUpdate.Relay.Key) != "key" {
		t.Fatalf("%+v", m.groupUpdate)
	}
	// From here on the transaction counts, as ever.
	s.onUnknownCallEvent(vcUpdate("4", vcCreator))
	if state, _ := call.GroupState(); len(state.Participants) != 2 {
		t.Fatalf("%+v after the same transaction again", state)
	}
	s.finishCall("CID", "test")
}

// Media started, failed for want of a usable relay address and may start again. If it does
// not, the call ends like one whose media never started.
func TestJoinedVoiceChatLosesItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		call, err := s.c.JoinVoiceChat(t.Context(), "CID")
		if err != nil {
			t.Fatal(err)
		}
		started := func(yes bool) {
			s.engine.mu.Lock()
			defer s.engine.mu.Unlock()
			s.calls["CID"].started = yes
		}
		started(true)
		time.Sleep(voiceChatMediaTick + time.Second)
		started(false)
		time.Sleep(voiceChatMediaLooks * voiceChatMediaTick)
		synctest.Wait()
		if call.State() != CallPhaseEnded {
			t.Fatal("it stays connecting for ever")
		}
		s.wantActions(t, "lobby", "preaccept", "accept", "terminate")
	})
}

// The watch for media ends with the call, and with the first sound.
func TestVoiceChatWatchEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newVoiceChatServer(t)
		s.onOffer(vcOffer(nil))
		for name, end := range map[string]func(*Call){
			"call over": func(call *Call) { _ = call.Hangup() },
			"active": func(call *Call) {
				call.setPhase(CallPhaseActive)
				time.Sleep(voiceChatMediaTick)
				synctest.Wait()
			},
		} {
			call, err := s.c.JoinVoiceChat(t.Context(), "CID")
			if err != nil {
				t.Fatal(err)
			}
			watch := s.lookup("CID").join.watch
			end(call)
			if watch.Stop() {
				t.Errorf("%s: the watch still runs", name)
			}
			s.finishCall("CID", "test")
		}
	})
}

// The context is for the join. A key that is asked for with the answer is sent all the same.
func TestVoiceChatKeyOutlivesTheContext(t *testing.T) {
	s := newVoiceChatServer(t)
	var logs bytes.Buffer
	s.c.log = zerolog.New(&logs)
	s.onOffer(vcOffer(nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.answer = func(_ context.Context, id string) (*waBinary.Node, error) {
		ack := vcLobbyAck(id, vcSelf)
		at := ack.GetChildren()[0].Attrs
		at["rekey"], at["transaction-id"] = "1", "3"
		return ack, nil
	}
	s.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		s.record(node)
		if node.GetChildren()[0].Tag == "accept" {
			cancel()
		}
		return nil
	}
	if _, err := s.c.JoinVoiceChat(ctx, "CID"); err != nil {
		t.Fatal(err)
	}
	// Nobody else is in it: the fanout gets as far as looking for somebody to send a key to.
	if !strings.Contains(logs.String(), "group rekey has no remote connected devices") {
		t.Fatalf("log: %s", logs.String())
	}
	s.finishCall("CID", "test")
}
