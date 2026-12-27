package signaling

import (
	"bytes"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func TestInitialAndInviteGroupOfferShapes(t *testing.T) {
	self := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	first := types.NewJID("200002", types.HiddenUserServer)
	second := types.NewJID("300003", types.HiddenUserServer)
	participants := []GroupCallParticipant{
		{JID: self.ToNonAD(), Devices: []GroupCallDevice{{JID: self, CapabilityVersion: 1, Capability: CapabilityOffer}}},
		{JID: first, Devices: []GroupCallDevice{{JID: types.JID{User: first.User, Server: first.Server, Device: 2}, CapabilityVersion: 1, Capability: CapabilityOffer}}},
		{JID: second, Devices: []GroupCallDevice{{JID: types.JID{User: second.User, Server: second.Server, Device: 3}, CapabilityVersion: 1, Capability: CapabilityOffer}}},
	}

	initial, err := BuildInitialGroupOffer(InitialGroupOfferParams{
		CallID: "CID", CallCreator: self, Participants: participants, Video: true,
	})
	if err != nil {
		t.Fatalf("BuildInitialGroupOffer: %v", err)
	}
	if got := childTags(t, initial); !eqTags(got, []string{"audio", "audio", "video", "net", "group_info"}) {
		t.Fatalf("initial children = %v", got)
	}
	if to, _ := initial.Attrs["to"].(types.JID); to != types.NewJID("CID", "call") {
		t.Fatalf("initial to = %s", to)
	}
	groupInfo, ok := getChild(t, contentNodes(t, initial)[0], "group_info")
	if !ok || len(contentNodes(t, groupInfo)) != 3 {
		t.Fatalf("initial group_info = %+v", groupInfo)
	}
	selfCapability, _ := getChild(t, contentNodes(t, contentNodes(t, groupInfo)[0])[0], "capability")
	if !bytes.Equal(nodeBytes(&selfCapability), CapabilityVideoOffer) {
		t.Fatalf("creator video capability = %x", nodeBytes(&selfCapability))
	}

	targetDevice := types.JID{User: "400004", Server: types.HiddenUserServer, Device: 4}
	invite, err := BuildGroupInviteOffer(GroupInviteOfferParams{
		CallID: "CID", To: targetDevice.ToNonAD(), CallCreator: self,
		TargetDevices: []types.JID{targetDevice}, Participants: participants[:2],
	})
	if err != nil {
		t.Fatalf("BuildGroupInviteOffer: %v", err)
	}
	if got := childTags(t, invite); !eqTags(got, []string{"audio", "net", "destination", "group_info"}) {
		t.Fatalf("invite children = %v", got)
	}
}

// A voice chat is the group's offer with one more attribute, and nothing without a group.
func TestInitialGroupOfferOfVoiceChat(t *testing.T) {
	self := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	group := types.NewJID("120363000000000001", types.GroupServer)
	params := InitialGroupOfferParams{CallID: "CID", CallCreator: self, GroupJID: group}
	for _, user := range []string{"100001", "200002", "300003"} {
		jid := types.NewJID(user, types.HiddenUserServer)
		params.Participants = append(params.Participants, GroupCallParticipant{JID: jid, Devices: []GroupCallDevice{{JID: jid}}})
	}
	params.Participants[0].Devices[0].JID = self

	ringing, err := BuildInitialGroupOffer(params)
	if err != nil {
		t.Fatalf("group call: %v", err)
	}
	if v, on := contentNodes(t, ringing)[0].Attrs["lightweight"]; on {
		t.Fatalf("a group call is marked as a voice chat: %v", v)
	}
	params.VoiceChat = true
	chat, err := BuildInitialGroupOffer(params)
	if err != nil {
		t.Fatalf("voice chat: %v", err)
	}
	offer := contentNodes(t, chat)[0]
	if offer.Tag != "offer" || offer.Attrs["lightweight"] != "1" || offer.Attrs["group-jid"] != group {
		t.Fatalf("voice chat offer = %s %v", offer.Tag, offer.Attrs)
	}
	if got := childTags(t, chat); !eqTags(got, childTags(t, ringing)) {
		t.Fatalf("voice chat children = %v", got)
	}

	noGroup, video := params, params
	noGroup.GroupJID = types.EmptyJID
	video.Video = true
	for name, p := range map[string]InitialGroupOfferParams{"no group": noGroup, "video": video} {
		if _, err := BuildInitialGroupOffer(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestActiveGroupInviteResponsesUseCallScope(t *testing.T) {
	creator := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	preaccept, err := BuildActiveGroupPreaccept("CID", creator, "PRE", true)
	if err != nil {
		t.Fatalf("BuildActiveGroupPreaccept: %v", err)
	}
	if to, _ := preaccept.Attrs["to"].(types.JID); to != types.NewJID("CID", "call") {
		t.Fatalf("preaccept to = %s", to)
	}
	if got := childTags(t, preaccept); !eqTags(got, []string{"audio", "video", "encopt", "capability"}) {
		t.Fatalf("preaccept children = %v", got)
	}

	videoAccept, err := BuildActiveGroupAccept("CID", creator, "ACCEPT", true)
	if err != nil {
		t.Fatalf("BuildActiveGroupAccept(video): %v", err)
	}
	if got := childTags(t, videoAccept); !eqTags(got, []string{"audio", "video", "net", "encopt"}) {
		t.Fatalf("video accept children = %v", got)
	}

	accept, err := BuildActiveGroupAccept("CID", creator, "ACCEPT", false)
	if err != nil {
		t.Fatalf("BuildActiveGroupAccept: %v", err)
	}
	if to, _ := accept.Attrs["to"].(types.JID); to != types.NewJID("CID", "call") {
		t.Fatalf("accept to = %s", to)
	}
	if got := childTags(t, accept); !eqTags(got, []string{"audio", "net", "encopt"}) {
		t.Fatalf("accept children = %v", got)
	}
	if _, ok := getChild(t, contentNodes(t, accept)[0], "group_info"); ok {
		t.Fatal("active group accept must not repeat group_info")
	}
}

func TestParseActiveGroupInviteSnapshot(t *testing.T) {
	creator := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	user := types.NewJID("200002", types.HiddenUserServer)
	offer := waBinary.Node{
		Tag: "offer",
		Attrs: waBinary.Attrs{
			"call-id": "CID", "call-creator": creator, "joinable": "1",
		},
		Content: []waBinary.Node{{
			Tag: "group_info",
			Attrs: waBinary.Attrs{
				"call-id": "CID", "call-creator": creator, "transaction-id": "7",
				"media": "audio", "connected-limit": "8",
			},
			Content: []waBinary.Node{{
				Tag: "user", Attrs: waBinary.Attrs{"jid": user, "state": "connected"},
				Content: []waBinary.Node{{
					Tag: "device", Attrs: waBinary.Attrs{
						"jid": types.JID{User: user.User, Server: user.Server, Device: 2},
					},
				}},
			}},
		}},
	}
	update, isGroup, err := ParseGroupInviteSnapshot(&offer)
	if err != nil {
		t.Fatalf("ParseGroupInviteSnapshot: %v", err)
	}
	if !isGroup || update == nil || update.CallID != "CID" || update.TransactionID != 7 ||
		!update.Joinable || len(update.Participants) != 1 {
		t.Fatalf("group invite = present %t, update %+v", isGroup, update)
	}
}

func TestParseGroupUpdatePreservesRosterRelayAndRekeyDirective(t *testing.T) {
	creator := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	user := types.NewJID("200002", types.HiddenUserServer)
	device := types.JID{User: user.User, Server: user.Server, Device: 2}
	action := waBinary.Node{
		Tag: "group_update",
		Attrs: waBinary.Attrs{
			"call-id": "CID", "call-creator": creator,
		},
		Content: []waBinary.Node{
			{
				Tag: "group_info",
				Attrs: waBinary.Attrs{
					"transaction-id": "7", "media": "video", "connected-limit": "8",
					"joinable": "1", "rekey": "1",
				},
				Content: []waBinary.Node{{
					Tag: "user", Attrs: waBinary.Attrs{"jid": user, "state": "connected"},
					Content: []waBinary.Node{{
						Tag: "device", Attrs: waBinary.Attrs{"jid": device, "pid": "22", "platform": "web"},
					}},
				}},
			},
			{
				Tag: "relay",
				Attrs: waBinary.Attrs{
					"transaction-id": "7", "self_pid": "11", "uuid": "relay-uuid",
					"participant_uuid": "participant-uuid", "warp_mi_tag_len": "8",
				},
				Content: []waBinary.Node{
					{Tag: "key", Content: []byte("relay-key")},
					{Tag: "hbh_key", Content: []byte("hbh-key")},
					{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("token")},
					{Tag: "auth_token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("auth")},
					{Tag: "te2", Attrs: waBinary.Attrs{
						"relay_id": "3", "token_id": "0", "auth_token_id": "0",
						"relay_name": "zrh1c01", "c2r_rtt": "24", "is_fna": "0",
					}, Content: []byte{1, 2, 3, 4, 0x1f, 0x90}},
				},
			},
		},
	}
	update, err := ParseGroupUpdate(&action)
	if err != nil {
		t.Fatalf("ParseGroupUpdate: %v", err)
	}
	if update.TransactionID != 7 || update.Media != "video" || !update.Joinable || !update.RekeyRequested {
		t.Fatalf("group state = %+v", update)
	}
	if len(update.Participants) != 1 || len(update.Participants[0].Devices) != 1 ||
		update.Participants[0].Devices[0].PID != 22 {
		t.Fatalf("participants = %+v", update.Participants)
	}
	if update.Relay == nil || update.Relay.SelfPID != 11 || len(update.Relay.Endpoints) != 1 ||
		update.Relay.Endpoints[0].RelayID != 3 || update.Relay.Endpoints[0].IPv4 != "1.2.3.4" ||
		update.Relay.Endpoints[0].Port != 8080 {
		t.Fatalf("relay = %+v", update.Relay)
	}
	if !bytes.Equal(update.Relay.Key, []byte("relay-key")) ||
		!bytes.Equal(update.Relay.Tokens[0], []byte("token")) {
		t.Fatal("relay secrets were not preserved")
	}
}

func TestGroupRekeyBuildAndParse(t *testing.T) {
	creator := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	target := types.JID{User: "200002", Server: types.HiddenUserServer, Device: 2}
	call, err := BuildGroupEncRekey(GroupEncRekeyParams{
		CallID: "CID", To: target, CallCreator: creator, TransactionID: 9, RequestID: "REQ",
		DeviceKey: OfferDeviceKey{DeviceJid: target, EncType: "msg", Ciphertext: []byte{1, 2, 3}},
	})
	if err != nil {
		t.Fatalf("BuildGroupEncRekey: %v", err)
	}
	action := contentNodes(t, call)[0]
	rekey, err := ParseGroupCallEncRekey(&action)
	if err != nil {
		t.Fatalf("ParseGroupCallEncRekey: %v", err)
	}
	if rekey.CallID != "CID" || rekey.TransactionID != 9 || rekey.KeyGeneration != 2 ||
		rekey.EncryptionType != "msg" || !bytes.Equal(rekey.Ciphertext, []byte{1, 2, 3}) {
		t.Fatalf("rekey = %+v", rekey)
	}
}

func TestParseCallControlEnvelopePreservesCompanionRouting(t *testing.T) {
	from := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 1}
	participant := types.JID{User: "100001", Server: types.HiddenUserServer, Device: 2}
	recipient := types.JID{User: "200002", Server: types.HiddenUserServer, Device: 3}
	creator := types.JID{User: "300003", Server: types.HiddenUserServer, Device: 4}
	node := waBinary.Node{
		Tag: "call",
		Attrs: waBinary.Attrs{
			"from": from, "participant": participant, "recipient": recipient, "t": "1700000000",
		},
		Content: []waBinary.Node{{
			Tag: "group_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": creator},
		}},
	}
	envelope, err := ParseCallControlEnvelope(&node)
	if err != nil {
		t.Fatalf("ParseCallControlEnvelope: %v", err)
	}
	if envelope.From != from || envelope.Participant != participant || envelope.Recipient != recipient ||
		envelope.CallID != "CID" || envelope.CallCreator != creator || envelope.Action.Tag != "group_update" {
		t.Fatalf("envelope = %+v", envelope)
	}
}

func TestParseCallControlEnvelopeAllowsRekeyWithoutTimestamp(t *testing.T) {
	from := types.JID{User: "100001", Server: types.HiddenUserServer}
	creator := types.JID{User: "300003", Server: types.HiddenUserServer, Device: 4}
	node := waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"from": from, "id": "REKEY"},
		Content: []waBinary.Node{{
			Tag: "enc_rekey",
			Attrs: waBinary.Attrs{
				"call-id": "CID", "call-creator": creator, "transaction-id": "4",
			},
		}},
	}

	envelope, err := ParseCallControlEnvelope(&node)
	if err != nil {
		t.Fatalf("ParseCallControlEnvelope: %v", err)
	}
	if envelope.From != from || envelope.CallID != "CID" ||
		envelope.CallCreator != creator || !envelope.Timestamp.IsZero() {
		t.Fatalf("envelope = %+v", envelope)
	}
}

// TestGroupRelayEndpointTakesItsXTokenID is a group_update endpoint that names its
// token with xtoken_id and no token_id.
func TestGroupRelayEndpointTakesItsXTokenID(t *testing.T) {
	node := waBinary.Node{Tag: "te2", Attrs: waBinary.Attrs{
		"relay_id": "0", "relay_name": "bsb1c01", "auth_token_id": "0", "c2r_rtt": "7", "xtoken_id": "2",
	}, Content: []byte{57, 144, 1, 57, 0x0d, 0x96}}
	endpoint, err := parseGroupRelayEndpoint(&node)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if endpoint.TokenID != 2 {
		t.Fatalf("token id = %d, want 2 from xtoken_id", endpoint.TokenID)
	}
}

// The server's answer to an offer is only a part of what a group update says.
func TestParseInitialGroupCallAckAsItComes(t *testing.T) {
	creator, ana := types.NewJID("100", types.HiddenUserServer), types.NewJID("200", types.HiddenUserServer)
	ack := func(info waBinary.Attrs, users ...waBinary.Node) *waBinary.Node {
		attrs := waBinary.Attrs{"call-id": "CID", "call-creator": creator, "media": "audio"}
		for k, v := range info {
			attrs[k] = v
		}
		return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"error": "207"}, Content: []waBinary.Node{{Tag: "group_info", Attrs: attrs, Content: users}}}
	}
	user := func(jid types.JID, attrs waBinary.Attrs) waBinary.Node {
		attrs["jid"] = jid
		return waBinary.Node{Tag: "user", Attrs: attrs}
	}
	got, ok, err := ParseInitialGroupCallAck(ack(nil, user(creator, waBinary.Attrs{}), user(ana, waBinary.Attrs{"error": "487"})))
	if err != nil || !ok {
		t.Fatalf("parse: ok %v, %v", ok, err)
	}
	if got.TransactionID != 0 || got.ConnectedLimit != 0 || len(got.Participants) != 2 {
		t.Fatalf("got %+v", got)
	}
	if p := got.Participants; p[0].State != "" || p[0].Error != 0 || p[1].Error != 487 {
		t.Fatalf("participants %+v", p)
	}
	if got, _, err = ParseInitialGroupCallAck(ack(waBinary.Attrs{"transaction-id": "3", "connected-limit": "32"})); err != nil || got.TransactionID != 3 || got.ConnectedLimit != 32 {
		t.Fatalf("what is there gets lost: %+v, %v", got, err)
	}
	for name, bad := range map[string]*waBinary.Node{
		"transaction": ack(waBinary.Attrs{"transaction-id": "x"}),
		"limit":       ack(waBinary.Attrs{"connected-limit": "-1"}),
		"error":       ack(nil, user(ana, waBinary.Attrs{"error": "x"})),
	} {
		if _, _, err = ParseInitialGroupCallAck(bad); err == nil {
			t.Errorf("a malformed %s passes", name)
		}
	}

	// Nobody's state is needed in a group update, but both numbers are.
	if got, err := ParseGroupUpdate(&waBinary.Node{Tag: "group_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": creator},
		Content: []waBinary.Node{{Tag: "group_info", Attrs: waBinary.Attrs{"media": "audio", "transaction-id": "1", "connected-limit": "32"},
			Content: []waBinary.Node{user(ana, waBinary.Attrs{})}}}}); err != nil || len(got.Participants) != 1 || got.Participants[0].State != "" {
		t.Errorf("a group update without a state: %+v, %v", got, err)
	}
	for _, missing := range []string{"transaction-id", "connected-limit"} {
		info := waBinary.Attrs{"media": "audio", "transaction-id": "1", "connected-limit": "32"}
		delete(info, missing)
		if _, err = ParseGroupUpdate(&waBinary.Node{Tag: "group_update", Attrs: waBinary.Attrs{"call-id": "CID", "call-creator": creator},
			Content: []waBinary.Node{{Tag: "group_info", Attrs: info}}}); err == nil {
			t.Errorf("a group update without %s passes", missing)
		}
	}
}
