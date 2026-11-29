# Federation Service

**Package:** `internal/federation`
**Files:** `internal/federation/federation.go`, `internal/federation/activitypub.go`, `internal/federation/relay.go`

Agora federates three ways, side by side:

1. **Standard ActivityPub** — talks to the real fediverse (Mastodon, Pleroma, Akkoma, etc.). This is the primary, actively-developed protocol and the subject of most of this document.
2. **Native AT Protocol** — Agora acts as its own PDS and talks directly to Bluesky/the AT Proto network, no bridge involved. Separate service, separate document: see [AT Protocol Service](atproto.md).
3. **Agora-to-Agora peering** on top of ActivityPub. There was once a custom Ed25519-signed protocol here; AGORA-330 deleted it and everything Agora-to-Agora now rides ActivityPub with Agora vocabulary where the standard has no equivalent. See [Agora-to-Agora peering](#agora-to-agora-peering) below and [ADR-002](../adr/002-agora-to-agora-federation-protocol.md).

## Constructor

```go
func NewService(db *store.DB, cfg *config.Config, notif *notifications.Service) *Service
```

`feed.Service` and `users.Service` do **not** get passed in — the historical signature `NewService(db, cfg, feed, users)` documented here previously is stale and hasn't matched the real code since AGORA-147. Instead, `feed.Service`/`users.Service`/`pages.Service` each declare their own small `fedSender` interface (satisfied structurally by `federation.Service`) and call `SetFed(f fedSender)` after construction — avoids an import cycle, and each caller only depends on the handful of methods it actually uses.

## Configuration

Two independent instance-wide toggles, both admin-settable in **Admin → Settings**:

| Setting | Governs | Default |
|---|---|---|
| `federation_enabled` | The Agora-native surface: instance info, peering, cross-instance handle lookup and search. Formerly also the legacy transport, which AGORA-330 removed. | off |
| `activitypub_enabled` | Standard ActivityPub | **on** (any value other than the literal string `"false"`) |

`activityPubEnabled()` defaults *on* deliberately — an instance that already had federation configured shouldn't silently lose fediverse discoverability the moment ActivityPub support shipped.

There's also a **per-account** opt-out: `users.activitypub_enabled` (default `true`). A user can turn this off in Settings → Privacy without affecting the instance-wide toggle — both must be true for that user's own posts to federate. Pages have their own equivalent column on the `pages` table, toggled from the page's own settings.

## ActivityPub: discovery

| Endpoint | Purpose |
|---|---|
| `GET /.well-known/webfinger?resource=acct:user@domain` | Resolves a handle to an actor URL (`WebFinger`). Checks users first, falls back to pages on a slug/username collision — user wins. |
| `GET /.well-known/host-meta` | XRD document pointing back at WebFinger (`HostMeta`). Some implementations still probe this before trying WebFinger directly. |
| `GET /.well-known/nodeinfo` → `GET /nodeinfo/2.0` | NodeInfo (AGORA-171) — software name/version, protocols, user count. Used by instance directories and Mastodon's own "About this server" panel, not by anything Agora itself calls. |
| `GET /federation/users/{handle}` | Content-negotiated: `Accept: application/activity+json` (or `application/ld+json`) returns the actor document (`writeActorObject`); anything else returns Agora's own flat-JSON profile (`GetUser`), which peers and the web client both read. |
| `GET /federation/pages/{slug}` | Actor document for a page. Always ActivityPub JSON, with no flat-JSON alternative (pages never had one). |
| `GET /federation/instance` | The **instance actor** (AGORA-219) — a single actor document representing the instance itself, not any one user. Used for instance-level operations that shouldn't be attributed to a specific admin: relay subscriptions (below) and delivery to instances that require every requester to be a signable actor. |
| `GET /federation/instance/outbox` | Always an empty `OrderedCollection` — the instance actor never authors content, only relay Follow/Undo handshakes. |

The actor document includes `publicKey` (RSA, PEM-encoded — see below), `inbox`, `outbox`, `followers`, and an `icon` if the account has an avatar.

## Per-actor RSA keys & HTTP Signatures

Every user and page actor has its own RSA keypair. (Agora once also had an instance-wide Ed25519 key for the legacy transport; AGORA-330 deleted both the transport and the key.) Stored PEM-encoded in `users.federation_public_key`/`federation_private_key` (and the equivalent `pages` columns), generated lazily on first use (`getOrCreateUserKeyPair`/`getOrCreatePageKeyPair`).

Every outbound POST (activity delivery) and every outbound GET that needs to survive an "authorized fetch" instance (Threads, `AUTHORIZED_FETCH` Mastodon — see below) is signed per [draft-cavage HTTP Signatures](https://datatracker.ietf.org/doc/html/draft-cavage-http-signatures), the scheme real-world ActivityPub implementations actually expect (not the newer RFC 9421). `signRequest`/`verifyInboundSignature`/`buildSigningString` are the shared machinery; `Inbox` verifies every inbound activity's signature before processing it — an unverified activity's `actor`/`attributedTo` fields are treated as untrusted and only `verifiedActor` (derived from the signature's keyId) is ever used for authorization decisions.

**Signed GET, not just signed POST:** some instances 404 an anonymous actor-document fetch. `fetchActorProfileSigned`/`fetchActorProfileSignedAsPage` sign the GET as a specific local user/page so those instances don't reject Agora's outbound follows and lookups. There's no unsigned fallback left in the codebase — the anonymous `fetchActorProfile` was removed once every call site had a real local user/page to sign as (follower-inbox resolution, `getOrCreateRemoteAPUser`'s cache-miss path, the `ListFollowing` stub-backfill loop).

## Inbound activities

`Inbox` (`POST /federation/inbox`) verifies the signature, then dispatches on `type`:

| Type | Handler | Effect |
|---|---|---|
| `Follow` | `handleInboundFollow` → `handleInboundFollowUser`/`handleInboundFollowPage` | Records the follower in `ap_followers`/`page_remote_subscribers`, replies with `Accept`. |
| `Undo(Follow)` | `handleInboundUndoFollow` | Removes the follower record. |
| `Block` | `handleInboundBlock` | Records the block in `ap_blocked_by` (keyed by inbox URL), auto-removes any `ap_following` row where the local user follows the blocker. |
| `Undo(Block)` | `handleInboundUndoBlock` | Removes the block record. |
| `Create` | `handleInboundCreate` | A followed account's top-level post (→ `ingestFollowedPost`) or a reply into a thread Agora owns. Parses image/video attachments. |
| `Update` | `handleInboundUpdate` | Refreshes a previously-ingested post's content/attachments/`edited_at`. Scoped to the post's author actually being the verified signer — a different actor can't edit someone else's ingested post. |
| `Delete` | `handleInboundAPDelete` | Soft-deletes a previously-ingested post (`deleted_at`), same ownership scoping as `Update`. Handles both Delete object shapes (bare id string or `Tombstone`). |
| `Like` | `handleInboundLike` | Writes to `reactions` (`reaction_type='like'`), not the legacy `likes` table. |
| `Undo(Like)` | `handleInboundUndoLike` | Removes the reaction. |
| `Announce` | `handleInboundAnnounce` | A remote repost of a local post — creates a local repost row. |
| `Undo(Announce)` | `handleInboundUndoAnnounce` | Removes it. |
| `Accept`/`Reject` (of a `Follow`) | `handleInboundAcceptFollow`/`handleInboundRejectFollow` | Confirms or clears a pending outbound follow in `ap_following`. An `Accept` also finishes a moved follow (see [Account migration](#account-migration-agora-463)). |
| `Move` | `handleInboundMove` | An account a member follows says it moved. Believed only if the old account sent it and both accounts agree. Re-points the members' follows and tells them. |

**Instance blocking (unified in AGORA-177).** Two independent tables both express an instance-level block: `federated_instances.status = 'blocked'` (managed from Admin → Federation) and `instance_bans` (managed from Admin → Fediverse → Instance Bans). Before AGORA-177 these were checked inconsistently, and `instance_bans` in particular was **never actually enforced anywhere**. `isInstanceBlocked(domain)` (`federation.go`) now checks both tables with one call, and is consulted at every relevant point: inbound `Follow`, inbound replies, inbound `Like`/`Announce` target resolution, mention resolution, actor lookup, and outbound follow. Neither table needs a row in the other to take effect. `BanInstance` normalizes its input (strips scheme/trailing slash, lowercases) so a pasted URL and a bare domain hit the same row. The AT Proto side reuses `instance_bans` as its own PDS-host block scope; see [AT Protocol Service → Blocking](atproto.md#blocking).

## Outbound activities

Fire-and-forget goroutines, called from `feed`/`pages`/`users` via each package's own `fedSender` interface:

| Function | Fired by | Sends |
|---|---|---|
| `BroadcastPublicPost` | new public post | `Create` to followers, plus any resolved fediverse mentions |
| `BroadcastUpdatePost` | edited post | `Update`, same audience re-derived fresh |
| `BroadcastDeletePost` | deleted post | `Delete`/`Tombstone` |
| `DeliverReply` | new comment | `Create` addressed at the remote reply target and/or mentioned actors |
| `DeliverReplyUpdate` | edited comment | `Update`, same target/mention re-derivation as `DeliverReply` |
| `DeliverLike`/`DeliverUnlike` | like/unlike a remote-authored post | `Like`/`Undo(Like)` |
| `DeliverAnnounce`/`DeliverUnannounce` | repost/un-repost | `Announce`/`Undo(Announce)`, addressed at both the reposter's followers and the original author directly |
| `BroadcastPagePost`/`Update`/`Delete` | page post lifecycle | Same shapes, signed with the page's own key, delivered to `page_remote_subscribers` |

Every one of these re-derives current visibility/opt-out state at send time rather than trusting the caller (defense in depth — e.g. `BroadcastUpdatePost` re-checks `profile_private`/`activitypub_enabled` even though the original `Create` already passed that check once).

### Fediverse mentions

`resolveFediverseMentions(userID, content)` finds `@handle@instance.tld`-shaped mentions (capped at 5 per post — each is a live WebFinger + signed actor fetch), resolves them via the same machinery search/follow uses, and returns `Mention` tags plus extra delivery targets. Mentions **add** recipients on top of the normal Public/followers audience — they don't replace it, so a mention reaches its target even if that target isn't a follower or the reply's own parent.

### Delivery queue & blocking

`ap_delivery_queue` (users) / `page_ap_delivery_queue` (pages) hold pending deliveries; `drainAPQueue`/`drainPageAPQueue` process them with exponential backoff, abandoning after enough failed attempts. HTTP Signatures are computed at *send* time (a fresh `Date` header each attempt), not once at enqueue time.

`enqueueAPDelivery` — the single function every outbound path above funnels through — checks `ap_blocked_by` before queuing anything: if the destination inbox belongs to an actor who has blocked this local user, the send is silently skipped. This is the one central guard rather than a check duplicated at each call site.

## Quote posts (FEP-044f)

AGORA-255 adds outbound support for [FEP-044f](https://w3id.org/fep/044f) quote posts, the informal ActivityPub convention Mastodon 4.4+ uses. Every outbound `Note` (`buildNoteObject` — posts, comments, page posts, Outbox history) now carries an `interactionPolicy.canQuote` allowing anyone to quote it, matching the openness Agora already gives boosts. Inbound `QuoteRequest` activities are accepted and recorded, and `GET /federation/users/{handle}/posts/{postID}/quote-authorizations/{authID}` (`GetQuoteAuthorization`) serves a dereferenceable `QuoteAuthorization` object other servers verify against before rendering the quote. This is what lets a Mastodon user quote an Agora post instead of only being able to boost it.

For servers that don't implement FEP-044f at all, a quote-share still degrades gracefully: `quotedPostURL()` appends a `"RE: <url>"` fallback line to the outbound Note's content. When the quoted post originated on Bluesky, `remote_post_id` holds a raw AT-URI (`at://did:plc:.../app.bsky.feed.post/rkey`) — meaningless to a human and unlinkable by the plain-URL linkifier — so `blueskyATURIToWebURL()` (AGORA-262) converts it to `https://bsky.app/profile/{did}/post/{rkey}` before appending; a DID alone resolves fine on bsky.app without a separate handle lookup.

**Reading a quote that arrives (AGORA-453).** The "RE:" line used to be the only thing a receiving instance had, so a quote-share from another Agora instance showed as commentary plus a bare link, not the quoted post's card. Outbound Notes now also carry `quoteUrl`, `quoteUri` and `_misskey_quote` (the quoted post's URL, read by Misskey and its forks, Fedibird, Akkoma and Agora), and an inbound top-level Note is checked by `linkInboundQuote`: the URL comes from `quote`, `quoteUrl`, `quoteUri` or `_misskey_quote`, else from a trailing `RE: <url>` line in the text. `resolveQuotedPost` finds the post it names: one of this instance's own posts (`/federation/users/{name}/posts/{id}`), a remote post already stored under that object URL, or a Bluesky post named by its `bsky.app/profile/{did}/post/{rkey}` URL, which is fetched from the AppView by `atproto.IngestPostByURI` if it has not been seen. If found, the post's `repost_of_id` is set, so the same quote card as a local quote-share shows, and the "RE:" line is removed from the stored text. Only public posts outside groups and pages, and not themselves reposts, can be the target, so a Note that names a friends-only post's address can't be used to show it to anyone. If nothing resolves, the post is stored unchanged. Posts stored before this was added keep their link; it is only looked for when a post arrives.

## Remote profile stats

Agora never tracks a remote account's actual social graph, so a fediverse profile's follower/following/post counts shown on its profile page are a **live fetch**, not cached columns: `GetRemoteActorStats(actorURL)` dereferences the actor's `followers`/`following`/`outbox` collection URLs and reads each one's `totalItems`, independently and best-effort per collection (AGORA-253). The AT Proto equivalent, `atproto.Service.GetRemoteActorStats(did)`, does the same job with a single `app.bsky.actor.getProfile` call.

## Loops (short-video app) compatibility (AGORA-445)

[Loops](https://joinloops.org) is a federated short-video app (a Laravel server,
`github.com/joinloops/loops-server`) that federates over ActivityPub, in beta since
October 2025 and opt-in for an instance. Agora's reels are ordinary video posts, so
they federate to it the way any video post does. This section records what Loops
documents (its `FEDERATION.md` and its "Loops Joins the Fediverse" post), what Agora
does about each point, and what has **not** been checked against a live Loops server.

| Loops documents | Agora |
|---|---|
| A video is a `Create` of a **`Note`** (not a `Video` object) with a video attachment | Same: `buildNoteObject` sends a `Note` |
| The attachment is `{"type":"Document","mediaType":"video/mp4","url":...}` | Same since AGORA-445. Agora used to send `"type":"Video"`; it now sends `Document`, which is also what Mastodon sends. `mediaType` is what receivers read, and Agora's own inbound code reads it first, so Agora-to-Agora is unaffected. The `icon` (thumbnail), `width`, `height` and `duration` (AGORA-437) are extra fields a receiver is free to ignore. |
| The attachment can be a **single object**, not an array, in its own example | Agora now reads either (`apAttachmentList`). Before AGORA-445 a single-object attachment made the whole note fail to decode, and the post was dropped without a trace. |
| Several encodings of one video may be attached | Agora keeps the first video attachment, as it does for any post, and treats the rest as unneeded |
| Replies are Notes with `inReplyTo`; likes are `Like`; shares are `Announce`; follows are `Follow` / `Accept` | All already handled |
| `HTTP Signatures` required on the shared inbox: draft-cavage-12 and RFC 9421 supported, RSA keys of at least 2048 bits | Agora signs with draft-cavage (`rsa-sha256`, with a `Digest` header) from 2048-bit RSA keys |
| WebFinger for actors; HTTPS required | Standard; Agora already provides both |
| Loops **rejects top-level notes without a video** (the blog), and accepts `Note` (FEDERATION.md) | Reels have a video, so they are accepted. Plain text posts are expected to be refused by Loops, which is harmless. |

**What is not known.** Neither source states a maximum video length or aspect ratio
for what a Loops server will ingest, which attachment fields it requires besides
`mediaType` and `url`, or whether it checks the attachment's `type`. Agora allows
reels of up to 2 minutes; Loops' own limit may be shorter, and a video over it might
be refused or truncated on its side.

### Live test plan

This needs an Agora instance and a Loops instance that can both be reached over
HTTPS, with federation switched on for the Loops one, which cannot be done from a
development machine.

1. From a Loops account, follow an Agora account (search its `@name@domain`). Check
   the follow is accepted.
2. Post a public reel from that Agora account. Check it appears on the Loops side,
   plays, and has the right cover and shape. If it doesn't arrive, compare the
   `Create` Agora sent (the outbox, or the delivery log) with one Loops sends.
3. Follow the Loops account from Agora. Post a video on Loops and check it reaches the
   Agora Following tab and plays in Reels. Note whether Loops sends several
   attachments, and what fields they carry.
4. Like, reply to and boost the video each way, and check they round trip.
5. Try a reel longer than Loops' own limit.

## Account migration (AGORA-463)

Moving an account to or from Agora, using the standard ActivityPub `Move`. A move has two halves that must agree: the **new** account lists the old one in `alsoKnownAs`, and the **old** account sets `movedTo` and sends a `Move` to its followers, whose servers follow the new account in its place. Agora never trusts a `Move` it cannot confirm by fetching both accounts.

### Aliases (AGORA-465)

`user_aliases` holds the other accounts a member says are theirs. They are published as `alsoKnownAs` on the actor, on the full document, on the identity-only one a private profile gets, and on the `Update(Person)` sent to followers. `LookupAliasTarget` resolves a typed `name@server` with WebFinger, fetches the actor signed as the member (with the ActivityPub `Accept` header, which Mastodon needs before it serves JSON), and requires a Person. It uses the SSRF-safe `fedHTTPClient`. The cap of four, and the duplicate check, are enforced under a lock on the member's own row, so simultaneous adds cannot exceed it. The aliases are read with their own query, not added to the actor lookups every remote server hits.

### Inbound `Move` (AGORA-466, 469)

`handleInboundMove` acts only if all of these hold:

- the account named in `object` signed the request (the `Move` of somebody else's account is dropped);
- the old account's `movedTo` names the target;
- the target lists the old account in `alsoKnownAs`. For a target on this instance, its own `user_aliases` are checked instead of fetching it.

Both accounts are fetched fresh, never read from a cache. A `Move` for an account nobody here follows and no profile of which is cached does nothing and fetches nothing. When it holds:

- the cached profile of the old account gets `users.moved_to_actor_url`, which the profile endpoint returns;
- each member who follows the old account gets a Follow sent to the new one, keeping their `notify` and `show_in_feed`. The new `ap_following` row remembers the follow it replaces in `moved_from_actor_url`. If the new account takes follows without approval the old follow is dropped at once (with an `Undo(Follow)` to it); a locked account answers later, and until its `Accept` arrives the member keeps the old follow. `handleInboundAcceptFollow` calls `finishMovedFollow` to drop it. An account the member blocked is not followed;
- a Move to an account on this instance marks the old account as moved but creates no follow: following a local account is a friendship here, which a `Move` cannot create on anyone's behalf;
- everyone who follows the old account, or is its friend, gets an `account_moved` notification (see below).

The same `Move` arriving again does nothing more.

A `Move` is **not** what moves followers into an Agora account: their servers send ordinary `Follow`s from their own accounts. A public Agora account already accepts every `Follow`. A private profile deliberately ignores plain Follows, so migrating followers are not an exception.

### Moving away (AGORA-468)

`StartMove` (`move_away.go`) moves a local account. It needs the new account to list this one in `alsoKnownAs`, else it says which handle to add. One move in 30 days is decided by a single `UPDATE` with the window in its `WHERE`, so two requests at once cannot both go through. The move is recorded (`moved_to_actor_url`, `moved_to_handle`, `moved_at`) before anything is sent, because servers fetch the actor to check `movedTo` when the `Move` arrives. A `Move` is then queued to every distinct follower inbox in `ap_followers`, and an `Update(Person)` carrying `movedTo` goes out.

If the process stops between recording the move and queueing the `Move`s, followers are not told, and there is no retry.

**A moved account is a redirect.** `enqueueAPDeliveryRaw` is the one place every outbound activity is queued, and it drops everything from a moved account except `Move`, `Update`, `Delete`, `Undo` and `Reject`. A `Follow` of it is answered with a `Reject`. The actor keeps answering with `movedTo`.

**Bluesky.** A moved account stops writing to its repository: `commitAndPersist` refuses a commit that creates or updates records, and lets a commit of deletes through. Its `did:web` identity keeps resolving, because `atproto_enabled` is left alone. Nothing is torn down.

### Follow list (AGORA-467)

Export and import use Mastodon's CSV (`Account address,Show boosts,Notify on new posts,Languages`). An import is stored as `follow_imports` and `follow_import_rows`; the rows are both the work queue and the report. `runFollowImport` works through them one account at a time with a 300 ms pause, so a restart carries on where it left off (`resumeFollowImports` runs at startup). A row ends as `followed`, `requested` (a locked account), `already`, `skipped` (blocked, this instance, the member's own account), `not_found`, `failed` or `invalid`. Following one account, from the app or from an import, is the same function, `followActor`.

### Friends and notifications (AGORA-469)

A friendship does not move with an account. It is mutual and private to the two instances holding it, so the new account's instance cannot tell a real continuation from someone asking to be added, and accepting it on trust would hand out friends-only posts. Friends are told instead (`account_moved`), and ask the new account to be friends again. `notifyMoved` skips anyone already told about the same move.

### Operating it

```sql
-- accounts that have moved
select username, moved_to_handle, moved_at from users where moved_at is not null;
-- Moves still waiting to be delivered
select count(*) from ap_delivery_queue where activity->>'type' = 'Move';
-- recent follow-list imports and whether they finished
select user_id, created_at, finished_at from follow_imports order by created_at desc limit 10;
```

A member who moved by mistake cannot undo it from the app. Support can clear `moved_at`, `moved_to_actor_url` and `moved_to_handle` on their `users` row, but servers that already moved their followers will not move them back.

### Live test plan

This needs an Agora instance running this version and a Mastodon instance (the project's is `mastodon.ameth.org`), both reachable over HTTPS. A second Agora instance is needed for scenario F. Use throwaway accounts: a move cannot be repeated for 30 days, and moving a real account moves its real followers. Record the result of each step in the table below.

**A. Aliases**
1. In Agora, **Settings → Migration**, add a Mastodon account as an alias. It appears in the list, and the Agora actor (`/federation/users/<name>`) shows it in `alsoKnownAs`. In Mastodon the Agora handle is accepted as a move target.
2. Add a handle with a typo, an account that does not exist, and a non-person account. Each is refused with a clear message.

**B. Mastodon to Agora**
1. With the alias in place and a follower on another Mastodon server, move the Mastodon account to the Agora one. The follower ends up in the Agora account's followers.
2. Repeat with a private Agora profile. No followers arrive, as intended.
3. **Locked target (settles a spike question).** Using three fresh Mastodon accounts (old, locked new, follower), move the follower into the locked account without touching its follow requests, and note whether the follower was accepted automatically.

**C. Someone an Agora member follows moves**
1. An Agora member follows a Mastodon account that then moves. The member follows the new account, keeps the same notification setting, and gets an `account_moved` notification.
2. Repeat with a locked new account. The old follow stays until the new account accepts, then goes.

**D. Follow lists**
1. Export from Agora and import the file into Mastodon.
2. Export from Mastodon and import into Agora, with a locked account, a handle that does not exist and an account you blocked in the file. Check the report. Close the page mid-import and come back.
3. On the phone, paste a list, and export and share one.

**E. Agora to Mastodon**
1. Move an Agora account to a Mastodon account that has the alias. The warnings show first and the username must be typed. A Mastodon follower of the Agora account follows the new account. The Agora profile shows the moved banner, and its actor has `movedTo`.
2. Try the move again: it is refused with the date it is allowed. Try it with the alias missing: the message names the handle to add.
3. Follow the moved account from Mastodon. It is refused. Post publicly from it. Nothing reaches the Fediverse.
4. For an account with Bluesky on: the Bluesky warning shows, a new post does not reach Bluesky, and `/.well-known/atproto-did` on its subdomain still resolves.

**F. Agora to Agora** (two instances)
1. Move an account on one instance to an account on the other. Followers follow the new account. A friend of the old account is notified and can send a friend request to the new one.
2. A friends-only post from the new account does not reach the old account's followers.

**I. Post history import** (see [Post History Import](postimport.md))
1. Request a Mastodon archive, import it into an Agora account that has followers, and check the public posts appear on the profile with their original dates and pictures, and that boosts, replies and videos are left out.
2. Check nothing reached followers: a Mastodon follower of the Agora account sees no flood of old posts, and no notifications were made.
3. Import the same archive again. Nothing is created twice.
4. Through the instance's real proxy (Cloudflare, if used), try an archive over 100 MB and note what happens, then try only the `outbox.json`.

**G. Notifications and banners.** The web and the app show `account_moved`, and tapping it opens the old profile, whose banner links to the new account.

**H. Servers that ignore `Move`.** Try Pleroma, Akkoma, GoToSocial and Misskey if you have access, and record which follow the new account.

| Step | Result | Notes |
|---|---|---|
| A1 | | |
| A2 | | |
| B1 | | |
| B2 | | |
| B3 | | |
| C1 | | |
| C2 | | |
| D1 | | |
| D2 | | |
| D3 | | |
| E1 | | |
| E2 | | |
| E3 | | |
| E4 | | |
| F1 | | |
| F2 | | |
| G | | |
| I1 | | |
| I2 | | |
| I3 | | |
| I4 | | |
| H | | |

## Fediverse relays

AGORA-219–223 add relay support, modeled on Mastodon's own admin Relays feature: an admin enters a relay's **inbox URL** directly (relay implementations vary too much for actor-URL resolution to be reliable), and Agora subscribes via the same "object: Public collection" convention most relay software (Mastodon's bundled relay, `activityrelay`, `aoderrelay`, ...) expects.

- **Instance actor** (AGORA-219, `GetInstanceActor`/`InstanceActorOutbox` above) — relay subscription is an instance-level concern, signed as the instance actor rather than any one admin's own account.
- **Subscription handshake** (AGORA-220): `relays` table tracks `inbox_url`, resolved `actor_url` (cached lazily on first successful profile fetch), and `status` (`pending → enabled`, or `rejected`/`disabled`). `AddRelay` sends a `Follow` from the instance actor; some relays never reply at all and just start forwarding, so `pending` is not treated as an error state. `DisableRelay`/`DeleteRelay` send `Undo(Follow)`.
- **Outbound** (AGORA-221): `enabledRelayInboxes()` adds every enabled relay's inbox as an extra recipient of a local public post's normal delivery (`BroadcastPublicPost`/`Update`/`Delete`), delivered signed as the post's own author — not the instance actor — since at least one popular relay implementation verifies a delivered activity's `attributedTo`/`actor` against the HTTP signature's own `keyId` the same strict way Agora's own inbound handling does.
- **Inbound** (AGORA-222): `Create`/`Announce` activities arriving from a subscribed relay are ingested the same way a directly-followed account's posts are.
- **Delivery queue**: the instance actor gets its own `instance_ap_delivery_queue`, mirroring `ap_delivery_queue`'s shape but with no per-user/per-page owner column — there's only ever one instance actor to sign as.
- **Admin routes**: `RegisterAdminRoutes` (`relay.go`) — see [Admin API → Relays](../api/admin.md#relays).

## Custom feeds integration

Two custom-feed filter types (AGORA-146) surface followed fediverse accounts through the existing custom-feeds engine rather than a dedicated timeline: `fediverse_account` (posts from one specific followed actor) and `fediverse_all` (posts from every followed actor). Per-viewer visibility for an ingested post is enforced at custom-feed query time, not at ingestion — a single ingested post is shared by every local follower of that actor.

## Following & notifications

- `FollowFediverseAccount`/`UnfollowFediverseAccount` (`internal/federation/activitypub.go`) — outbound `Follow`/`Undo(Follow)`, backed by `ap_following`.
- `ap_following.notify` (AGORA-166) — per-followed-account notification opt-in, default `false`. Following someone doesn't imply getting notified of their posts, same as a local profile follow. `ingestFollowedPost`'s notification loop requires both this **and** the account-level `users.fediverse_notifications_enabled` toggle (the global kill switch) to be true.
- `ToggleFollowNotify` — flips the per-account flag; surfaced both on the Fediverse follows list and directly on a followed account's own profile page (AGORA-167).

## Agora-to-Agora peering

Agora instances recognise each other and federate as peers, but they no longer speak a protocol of their own. There was one: Ed25519-signed with an instance-wide key, carrying `post`, `delete_post`, `friend_request`, `friend_accept` and `profile_update` activities. AGORA-330 deleted it. Everything Agora-to-Agora now rides ActivityPub, with Agora vocabulary only where ActivityPub has no equivalent. See [ADR-002](../adr/002-agora-to-agora-federation-protocol.md) for why.

What is left is identification and peering, which were never part of the transport:

- `GET /.well-known/agora-instance` (`InstanceInfo`) answers with this instance's name, description, rules and user count. Only Agora serves it, so answering it at all is how one instance recognises another as Agora, which NodeInfo does not establish with enough specificity. It no longer publishes a `public_key`: nothing signs with an instance-wide key any more, and `api_version` moved to `2` to say so.
- `FetchInstanceInfo(domain)` reads that endpoint behind the SSRF-safe dialer, and is what an admin adding a peer goes through.
- `registerInboundPeer(domain)` records a peer that contacted us first and notifies admins once. This used to be a side effect of fetching a peer's signing key to verify a legacy activity; with that gone it is called deliberately, from the ActivityPub activities that carry Agora vocabulary (a marked `Follow`, or a `Create` with an audience marker). Those are the traffic where peering means something, which keeps every Mastodon server that ever delivers here out of a list that means "Agora instances we federate with".
- `federated_instances` remains the peer list behind Admin → Federation: direction (AGORA-321), disconnect (AGORA-320), first-contact notification (AGORA-314), and the `peered_only` mode of `friend_requests_from`. Its `public_key` column is retained but no longer written.

**Legacy rows still exist.** Users cached over the old protocol are keyed on `(remote_user_id, remote_instance)` with no `ap_actor_url`, and may hold real friendships. They stay, and `remoteAgoraActorURL`/`remoteUserIDForActor` bridge them onto ActivityPub identity. `syncStaleRemoteUsers` still refreshes them through Agora's own `/federation/users/{handle}`, and since AGORA-330 is scoped to exactly those rows: an ActivityPub row has no `remote_user_id` and could never sync there.

**An inbound legacy activity** is no longer understood. It reaches `handleStandardInbox` and is refused as the unrecognised JSON it is, which is the intended outcome rather than a gap.

## Peer timeline exchange (AGORA-322)

An admin can turn a peer's public timeline on, and those posts then appear locally without any local user following anyone there. This is the cold-start problem: a new instance has a sparse Explore tab, and the only bulk alternative is a public relay, which brings the whole fediverse firehose. It also gives peering an observable purpose, since before this an admin added an instance and nothing happened.

**It lands in Explore, never the home feed.** The home feed is friends and follows, and nothing an admin does should put content there. Explore already carries remote posts from any account this instance knows about.

**The two directions are independent**, which is why they are two columns on `federated_instances` rather than one status:

- `timeline_exchange`: our subscription to them. Turning it on sends a `Follow` from the instance actor (the relay handshake's shape, since that is what this is) and makes their signer a relay source for ingest, so `handleInboundCreate` takes the AGORA-222 path that does not require a local follower.
- `carries_our_timeline`: their subscription to us, which they decide and we only report. Set when `handleInboundFollowInstance` accepts a `Follow` of `/federation/instance`.

Conflating them would let one instance's admin silently change another's outbound delivery volume.

Accepted from any instance that is not blocked: public posts are public and already readable through a user's outbox, so `isInstanceBlocked` remains the enforcement point. What a subscription adds is outbound volume, which is why an inbound one goes through `registerInboundPeer` and shows up in the Federation tab with the usual admin notification rather than in a separate, invisible subscriber list.

Delivery folds into `enabledRelayInboxes`, which all three of Create, Update and Delete already call, rather than adding a second loop at each site: separating them was the shape most likely to end with a peer receiving posts but not their edits. Deduplicated, since a host can be both a peer and a relay. Blocking or disconnecting a peer clears both flags, so an unblock does not silently resume the exchange.

Both default off, including for peers that already exist: turning this on changes what every local user sees in Explore.

## Direct messages (AGORA-323)

Messages were local-only until AGORA-323: `internal/dm` had no `fedSender` at all, so a conversation with somebody on another instance was written here and never left. They now ride ActivityPub in the shape Mastodon already uses for a direct message: a `Create` carrying a `Note` addressed to exactly one actor, with no `Public` and no followers collection anywhere. A side effect of using the standard shape is that this works with Mastodon users too, not only with other Agora instances.

- **Outbound** (`internal/federation/dm.go`): `SendDirectMessage`, `SendDirectMessageUpdate`, `SendDirectMessageDelete`, called from `internal/dm` after the local row exists so a delivery failure leaves the sender's own view intact and the queue retries. The object id is `<actor>/messages/<id>`, deliberately not under `/posts/` so `localPostIDFromURL` can never resolve a message as a federatable post target.
- **Inbound**: `handleInboundCreate` tries `handleInboundDirectMessage` first, so a message never reaches the post path. A Note is a direct message when it carries `agora:directMessage`, or (for Mastodon, which has no such marker) when it is addressed to exactly one actor with no `inReplyTo` and no Public.
- **Policy is the local policy.** `dm_privacy` (`everyone`/`friends`/`nobody`), the block check, and the `is_accepted` request state already decide who may message whom here, and an inbound federated message is checked against the same settings. A user's answer to "who can message me" therefore means the same thing whatever instance the sender is on; a separate federated policy would have produced two answers to one question.
- **Dedup** is `messages.remote_message_id`, unique where non-empty. Peers retry on their own schedule and a conversation is the worst place to see a message twice.
- **Live delivery**: federation stores the message and hands it back to `internal/dm` through `DeliverInboundMessage`, which owns the socket hub. Federation owns the wire and the storage; the hub stays where it is.

**Deliberately not built.** Group conversations spanning instances: `conversation_participants` supports more than two people, but a conversation across three instances is a much larger problem, and `remoteRecipient` returns nothing unless the conversation is one-to-one. Read state, which is not something to report to another server. Any form of end-to-end encryption: an ActivityPub direct message is readable by the administrators of both instances, and the conversation UI says so rather than implying a privacy that does not exist.

## Background workers

`StartBackgroundSync(ctx)` starts the delivery pollers: `drainAPQueue` (standard ActivityPub user deliveries), `drainPageAPQueue` (page deliveries) and `drainInstanceAPQueue` (relay traffic), plus `refreshInstances` (peer liveness) and `syncStaleRemoteUsers` (legacy stub profiles). Each delivery poller retries with backoff and gives up after `maxDeliveryAttempts` (10) failed attempts rather than retrying forever. The legacy protocol's own `drainQueue` went with it in AGORA-330.

**Delivery logging (AGORA-325, extended to the ActivityPub queue by AGORA-338).** `drainAPQueue` logs a peer's *first* failure and its eventual abandonment, and stays quiet for the retries in between so an instance that's down for a day doesn't produce a line per activity per attempt. Recording failures only to a `last_error` column, as both queues once did, makes a completely broken federation path indistinguishable from an idle one from outside the database. That is how AGORA-316 stayed hidden long enough for every legacy activity ever sent to be silently rejected, and the reason the ActivityPub queue was not left in the same state. The inbound side logs an activity that verifies but is then dropped (unknown type, unresolvable local user), for the same reason.
