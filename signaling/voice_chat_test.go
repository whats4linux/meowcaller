package signaling

import (
	"bytes"
	"errors"
	"slices"
	"strconv"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

var (
	voiceChatCreator = types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	voiceChatGroup   = types.NewJID("120363000000000001", types.GroupServer)
)

// The vector is whatsapp-rust's: fifty members, 100000@lid to 5000000@lid.
func TestVoiceChatMemberHash(t *testing.T) {
	var members []types.JID
	for i := 1; i <= 50; i++ {
		members = append(members, types.NewJID(strconv.Itoa(i*100000), types.HiddenUserServer))
	}
	const want = "1:V0c9Bf/r"
	backwards := slices.Clone(members)
	slices.Reverse(backwards)
	again := append(slices.Clone(members), types.JID{User: "100000", Server: types.HiddenUserServer, Device: 7})
	for name, list := range map[string][]types.JID{"in order": members, "backwards": backwards, "one twice, as a device": again} {
		if got, err := VoiceChatMemberHash(list); err != nil || got != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if got, err := VoiceChatMemberHash(members[1:]); err != nil || got == want {
		t.Errorf("without one member: %q, %v", got, err)
	}
	phone := types.NewJID("4670000000", types.DefaultUserServer)
	for name, list := range map[string][]types.JID{
		"nobody": nil, "a member without a LID": append(slices.Clone(members), phone),
		"an empty JID": {members[0], types.EmptyJID}, "a server alone": {{Server: types.HiddenUserServer}},
	} {
		if got, err := VoiceChatMemberHash(list); err == nil {
			t.Errorf("%s: accepted as %q", name, got)
		}
	}
}

func TestBuildVoiceChatOffer(t *testing.T) {
	params := VoiceChatOfferParams{CallID: "CID", CallCreator: voiceChatCreator, GroupJID: voiceChatGroup, MemberHash: "1:V0c9Bf/r"}
	node, err := BuildVoiceChatOffer(params)
	if err != nil {
		t.Fatal(err)
	}
	if node.Attrs["to"] != types.NewJID("CID", "call") {
		t.Fatalf("sent to %v", node.Attrs["to"])
	}
	offer := contentNodes(t, node)[0]
	if offer.Tag != "offer" || offer.Attrs["lightweight"] != "1" || offer.Attrs["group-jid"] != voiceChatGroup ||
		offer.Attrs["call-id"] != "CID" || offer.Attrs["call-creator"] != voiceChatCreator {
		t.Fatalf("offer = %s %v", offer.Tag, offer.Attrs)
	}
	// The server checks the order of the children.
	if got := childTags(t, node); !eqTags(got, []string{"audio", "audio", "silence", "net", "group_info"}) {
		t.Fatalf("children = %v", got)
	}
	if silence, _ := getChild(t, offer, "silence"); silence.Attrs["reason"] != "vc_init" {
		t.Fatalf("silence = %v", silence.Attrs)
	}
	info, _ := getChild(t, offer, "group_info")
	if info.Attrs["phash"] != "1:V0c9Bf/r" {
		t.Fatalf("group_info = %v", info.Attrs)
	}
	users := contentNodes(t, info)
	if len(users) != 1 || users[0].Attrs["jid"] != voiceChatCreator.ToNonAD() {
		t.Fatalf("users = %v", users)
	}
	devices := contentNodes(t, users[0])
	if len(devices) != 1 || devices[0].Attrs["jid"] != voiceChatCreator {
		t.Fatalf("devices = %v", devices)
	}
	capability, ok := getChild(t, devices[0], "capability")
	if !ok || capability.Attrs["ver"] != "1" || !bytes.Equal(nodeBytes(&capability), CapabilityOffer) {
		t.Fatalf("capability = %v", capability)
	}

	for name, change := range map[string]func(*VoiceChatOfferParams){
		"no call ID": func(p *VoiceChatOfferParams) { p.CallID = "" },
		"no creator": func(p *VoiceChatOfferParams) { p.CallCreator = types.EmptyJID },
		"no group":   func(p *VoiceChatOfferParams) { p.GroupJID = types.EmptyJID },
		"no hash":    func(p *VoiceChatOfferParams) { p.MemberHash = "" },
		"a person":   func(p *VoiceChatOfferParams) { p.GroupJID = voiceChatCreator },
	} {
		p := params
		change(&p)
		if _, err := BuildVoiceChatOffer(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBuildLobby(t *testing.T) {
	for _, rosterOnly := range []bool{false, true} {
		node, err := BuildLobby("CID", voiceChatCreator, "REQ", rosterOnly)
		if err != nil {
			t.Fatal(err)
		}
		lobby := contentNodes(t, node)[0]
		if node.Attrs["to"] != types.NewJID("CID", "call") || node.Attrs["id"] != "REQ" || lobby.Tag != "lobby" ||
			lobby.Attrs["call-id"] != "CID" || lobby.Attrs["call-creator"] != voiceChatCreator || lobby.Content != nil {
			t.Fatalf("lobby = %v", node)
		}
		if query, has := lobby.Attrs["query"]; has != rosterOnly || has && query != "1" {
			t.Fatalf("roster only %v: query = %v", rosterOnly, query)
		}
	}
	for name, build := range map[string]func() (waBinary.Node, error){
		"no call ID":    func() (waBinary.Node, error) { return BuildLobby("", voiceChatCreator, "REQ", false) },
		"no creator":    func() (waBinary.Node, error) { return BuildLobby("CID", types.EmptyJID, "REQ", false) },
		"no request ID": func() (waBinary.Node, error) { return BuildLobby("CID", voiceChatCreator, "", false) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// lobbyAck is the server's answer to the request REQ about the call CID.
func lobbyAck(change func(ack, info waBinary.Attrs), more ...waBinary.Node) *waBinary.Node {
	ack := waBinary.Attrs{"class": "call", "type": "lobby", "id": "REQ", "from": types.NewJID("CID", "call")}
	info := waBinary.Attrs{"call-id": "CID", "call-creator": voiceChatCreator, "group-jid": voiceChatGroup, "media": "audio", "transaction-id": "7", "connected-limit": "32"}
	if change != nil {
		change(ack, info)
	}
	users := []waBinary.Node{
		{Tag: "user", Attrs: waBinary.Attrs{"jid": voiceChatCreator.ToNonAD(), "state": "connected"}, Content: []waBinary.Node{
			{Tag: "device", Attrs: waBinary.Attrs{"jid": voiceChatCreator, "pid": "1"}},
		}},
		{Tag: "user", Attrs: waBinary.Attrs{"jid": types.NewJID("200002", types.HiddenUserServer)}},
	}
	return &waBinary.Node{Tag: "ack", Attrs: ack, Content: append([]waBinary.Node{{Tag: "group_info", Attrs: info, Content: users}}, more...)}
}

func lobbyRelay() waBinary.Node {
	return waBinary.Node{Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U", "participant_uuid": "P", "self_pid": "3", "transaction-id": "7"}, Content: []waBinary.Node{
		{Tag: "key", Content: []byte("key")},
	}}
}

func TestParseLobbyAck(t *testing.T) {
	update, err := ParseLobbyAck(lobbyAck(nil, lobbyRelay()), "REQ", "CID", voiceChatCreator)
	if err != nil {
		t.Fatal(err)
	}
	if update.CallID != "CID" || update.CallCreator != voiceChatCreator || update.GroupJID != voiceChatGroup || update.TransactionID != 7 ||
		len(update.Participants) != 2 || update.Participants[0].State != "connected" || !update.Participants[0].Devices[0].HasPID {
		t.Fatalf("update = %+v", update)
	}
	if update.Relay == nil || update.Relay.SelfPID != 3 || !bytes.Equal(update.Relay.Key, []byte("key")) {
		t.Fatalf("relay = %+v", update.Relay)
	}
}

// What the server leaves out of other answers may be missing here too.
func TestParseLobbyAckAsSparseAsItMayCome(t *testing.T) {
	brokenRelay := waBinary.Node{Tag: "relay", Attrs: waBinary.Attrs{"uuid": "U"}} // it is not ours yet
	for name, ack := range map[string]*waBinary.Node{
		"no relay":            lobbyAck(nil),
		"a relay without us":  lobbyAck(nil, brokenRelay),
		"no numbers":          lobbyAck(func(_, info waBinary.Attrs) { delete(info, "transaction-id"); delete(info, "connected-limit") }),
		"no media":            lobbyAck(func(_, info waBinary.Attrs) { delete(info, "media") }),
		"no identity":         lobbyAck(func(_, info waBinary.Attrs) { delete(info, "call-id"); delete(info, "call-creator") }),
		"no envelope":         lobbyAck(func(ack, _ waBinary.Attrs) { delete(ack, "class"); delete(ack, "type"); delete(ack, "from") }),
		"no group":            lobbyAck(func(_, info waBinary.Attrs) { delete(info, "group-jid") }),
		"served in part":      lobbyAck(func(ack, _ waBinary.Attrs) { ack["error"] = "207" }),
		"creator by number":   lobbyAck(func(_, info waBinary.Attrs) { info["call-creator"] = types.NewJID("4670", types.DefaultUserServer) }),
		"creator, no device":  lobbyAck(func(_, info waBinary.Attrs) { info["call-creator"] = voiceChatCreator.ToNonAD() }),
		"something else, too": lobbyAck(nil, waBinary.Node{Tag: "news"}),
	} {
		update, err := ParseLobbyAck(ack, "REQ", "CID", voiceChatCreator)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// The stanzas that follow repeat the creator as it was announced.
		if update.CallID != "CID" || update.CallCreator != voiceChatCreator || len(update.Participants) != 2 || update.Relay != nil {
			t.Errorf("%s: %+v", name, update)
		}
	}
}

func TestParseLobbyAckRefusals(t *testing.T) {
	for _, code := range []string{"401", "403", "404", "405", "411", "412", "429", "431", "432", "500", "538", "odd"} {
		for _, ack := range []*waBinary.Node{
			{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "lobby", "id": "REQ", "error": code}},
			{Tag: "ack", Attrs: waBinary.Attrs{"id": "REQ", "error": code}, Content: []waBinary.Node{{Tag: "error", Attrs: waBinary.Attrs{"call-id": "CID"}}}},
			lobbyAck(func(ack, _ waBinary.Attrs) { ack["error"] = code }), // with the roster, all the same
		} {
			_, err := ParseLobbyAck(ack, "REQ", "CID", voiceChatCreator)
			var refused *LobbyRefusedError
			if !errors.As(err, &refused) || refused.Code != code {
				t.Errorf("%s: %v", code, err)
			}
		}
	}
	if s := (&LobbyRefusedError{Code: "403"}).Error(); s != "signaling: server refused the lobby request: 403" {
		t.Error(s)
	}
}

func TestParseLobbyAckRejectsWhatIsNoAnswer(t *testing.T) {
	stranger := types.NewJID("999", types.HiddenUserServer)
	broken := lobbyAck(nil)
	broken.GetChildren()[0].Content = []waBinary.Node{{Tag: "user"}} // without a JID
	for name, ack := range map[string]*waBinary.Node{
		"nothing":              nil,
		"the stream ended":     {Tag: "xmlstreamend"},
		"no roster":            {Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "lobby", "id": "REQ"}},
		"another request":      lobbyAck(func(ack, _ waBinary.Attrs) { ack["id"] = "OTHER" }),
		"another class":        lobbyAck(func(ack, _ waBinary.Attrs) { ack["class"] = "message" }),
		"another action":       lobbyAck(func(ack, _ waBinary.Attrs) { ack["type"] = "offer" }),
		"another sender":       lobbyAck(func(ack, _ waBinary.Attrs) { ack["from"] = types.NewJID("OTHER", "call") }),
		"another call":         lobbyAck(func(_, info waBinary.Attrs) { info["call-id"] = "OTHER" }),
		"another creator":      lobbyAck(func(_, info waBinary.Attrs) { info["call-creator"] = stranger }),
		"a video call":         lobbyAck(func(_, info waBinary.Attrs) { info["media"] = "video" }),
		"no group":             lobbyAck(func(_, info waBinary.Attrs) { info["group-jid"] = stranger }),
		"a number that is not": lobbyAck(func(_, info waBinary.Attrs) { info["transaction-id"] = "x" }),
		"a user without JID":   broken,
	} {
		if update, err := ParseLobbyAck(ack, "REQ", "CID", voiceChatCreator); err == nil {
			t.Errorf("%s: %+v", name, update)
		} else if refused := (*LobbyRefusedError)(nil); errors.As(err, &refused) {
			t.Errorf("%s: taken for a refusal", name)
		}
	}
}

func TestParseVoiceChatOffer(t *testing.T) {
	offer := func(change func(at waBinary.Attrs), children ...waBinary.Node) *waBinary.Node {
		at := waBinary.Attrs{"call-id": "CID", "call-creator": voiceChatCreator, "group-jid": voiceChatGroup, "lightweight": "1"}
		if change != nil {
			change(at)
		}
		return &waBinary.Node{Tag: "offer", Attrs: at, Content: children}
	}
	silence := func(reason string) waBinary.Node {
		return waBinary.Node{Tag: "silence", Attrs: waBinary.Attrs{"reason": reason}}
	}
	unmarked := func(at waBinary.Attrs) { delete(at, "lightweight") }
	want := VoiceChatAnnouncement{CallID: "CID", CallCreator: voiceChatCreator, GroupJID: voiceChatGroup}
	joinable := want
	joinable.Joinable = true
	for name, tc := range map[string]struct {
		offer *waBinary.Node
		want  VoiceChatAnnouncement
	}{
		"announced":            {offer(nil), want},
		"somebody rings us":    {offer(func(at waBinary.Attrs) { at["joinable"] = "1" }), joinable},
		"known by its silence": {offer(unmarked, silence("vc_init")), want},
		"a wave":               {offer(unmarked, silence("vc_wave")), want},
		"a wave to everybody":  {offer(unmarked, silence("vc_wave_all")), want},
		"group in the roster": {offer(func(at waBinary.Attrs) { delete(at, "group-jid") },
			waBinary.Node{Tag: "group_info", Attrs: waBinary.Attrs{"group-jid": voiceChatGroup}}), want},
	} {
		if got, ok := ParseVoiceChatOffer(tc.offer); !ok || got != tc.want {
			t.Errorf("%s: %+v, %v", name, got, ok)
		}
	}
	for name, o := range map[string]*waBinary.Node{
		"nothing":         nil,
		"another action":  {Tag: "terminate", Attrs: offer(nil).Attrs},
		"a group call":    offer(unmarked),
		"a silenced call": offer(unmarked, silence("privacy")),
		"video":           offer(nil, waBinary.Node{Tag: "video"}),
		"no ID":           offer(func(at waBinary.Attrs) { delete(at, "call-id") }),
		"no creator":      offer(func(at waBinary.Attrs) { delete(at, "call-creator") }),
		"no group":        offer(func(at waBinary.Attrs) { delete(at, "group-jid") }),
		"not a group":     offer(func(at waBinary.Attrs) { at["group-jid"] = voiceChatCreator }),
		"over":            offer(func(at waBinary.Attrs) { at["is_call_ended"] = "1" }),
		"over, and why":   offer(func(at waBinary.Attrs) { at["terminate_reason"] = "timeout" }),
	} {
		if got, ok := ParseVoiceChatOffer(o); ok {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
