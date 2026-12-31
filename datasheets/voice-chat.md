# Datasheet: `signaling/voice_chat`, `engine/voice_chat`

Voice chats of WhatsApp groups: joining one that somebody else started, without being rung
by anybody in it, and starting one in a group that is too large to list its members.

**Validation vector:** one, for the member hash: the fifty users `100000@lid`,
`200000@lid` … `5000000@lid` give `1:V0c9Bf/r` (whatsapp-rust,
`wacore/src/stanza/group_call/tests/voice_chat.rs`). Everything else is NOT VALIDATED: no
capture shows a lobby request, its answer or an offer with a member hash, and no live
server has answered one of ours. A recorded join and start by WhatsApp Web would do.

**Reference pinned at:**

- whatsapp-rust `d7a209fb5ec1d67ac2b1a708547f4679f9846924`
- vinikjkkj/wa-diff (files of WhatsApp Web) `f8e885925a97eab03de64def34a0896e81dba310`

## Reference source

What WhatsApp Web does, in our words (its files are not free to copy):

- `files/WAWebPhashUtils.js`, `phashV1`: each user as `user@lid`, sorted as strings, joined
  without a separator, SHA-1; the hash is `1:` and the standard base64 of the first six
  bytes.
- `files/WAWebVoipVoiceChatUtils.js`, `getVoiceChatGroupPhash`: this account is always in
  the hash, everybody is in it once, and there is no hash at all if one member has no LID
  after a look at the server. An incomplete list of members is fetched anew first.
- `files/WAWebVoipJoinVoiceChat.js`: a join needs the call ID, its creator and the group,
  and gives up if there is no hash.
- `files/WAWebVoipCallOfferRingWindow.js`: an offer rings while it is fresh, unless it
  carries one of eleven silence reasons, `vc_init`, `vc_wave` and `vc_wave_all` among them.
  That an offer is lightweight does not keep it from ringing.

The offer, the lobby request and the answer to it, whatsapp-rust (MIT),
verbatim from `wacore/src/stanza/group_call/offers.rs` L49-L125 and L251-L271:

```rust
children.push(NodeBuilder::new("net").attr("medium", "3").build());
let mut group_info = NodeBuilder::new("group_info");
if let Some(phash) = phash {
    group_info = group_info.attr("phash", phash);
}

let mut lobby = NodeBuilder::new("lobby")
    .attr("call-id", call_id)
    .attr("call-creator", creator);
if query {
    lobby = lobby.attr("query", "1");
}
Ok(call_wrap(&Jid::new(call_id, Server::Call), request_id, lobby.build()))
```

The join, whatsapp-rust `src/voip/facade/voice_chat.rs` L126-L231: it needs an
announcement that survives the request; one deadline covers request and answer; the answer
has to be of an audio call of the announced group with somebody in it; then an ordinary
group accept follows. A request that was sent and then given up is followed by one
terminate (`src/voip/direct/announcements.rs` L257-L283).

## Open questions, and what we do

- **Does the first offer ring?** WhatsApp Web decides by the silence reason alone, and
  `lightweight` is not one that an offer carries by itself. Baileys adds `vc_init` ("a
  lightweight start without silence rings the group"), whatsapp-rust sends none. The offer
  with a hash carries `vc_init`. The offer that lists the members stays as it is: live
  servers answered it with 200 and 207.
- **Is the roster in the answer complete?** Unknown. It counts until the first group update,
  which replaces it even with the same transaction; `GroupState` gives it as transaction 0.
  Upstream found the answer to a link join to be of the transaction of the update after it.
- **Is a relay in the answer ours?** The request comes before we are in the call. A relay
  that cannot be read is taken as none; a later group update brings one.
- **Which refusals are there?** Unknown. The code is passed on as it came.
- **Is a refused accept final?** After a lobby request it is taken so and the call ends. An
  error on the accept of a call that rang is ignored, as before.
- **When do the relay and the key come?** Unknown. A joined voice chat with people in it that
  has neither for half a minute is left again, also if its media had started and failed.

## Go envelope (signatures only)

```go
package signaling

func VoiceChatMemberHash(members []types.JID) (string, error)
func BuildVoiceChatOffer(params VoiceChatOfferParams) (waBinary.Node, error)
func BuildLobby(callID string, callCreator types.JID, requestID string, rosterOnly bool) (waBinary.Node, error)
func ParseLobbyAck(node *waBinary.Node, requestID, callID string, callCreator types.JID) (*GroupCallUpdate, error)
func ParseVoiceChatOffer(offer *waBinary.Node) (VoiceChatAnnouncement, bool)

package meowcaller

func (c *Client) JoinVoiceChat(ctx context.Context, callID string) (*Call, error)
func (c *Client) VoiceChatRoster(ctx context.Context, callID string) (GroupCallState, error)
```
