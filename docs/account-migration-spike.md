# AGORA-464: Spike - how Move behaves in practice

Branch: AGORA-464 (from v6.0.0)
Target instance: mastodon.ameth.org

## Goal

Settle the open questions in AGORA-463 before implementing AGORA-465..470:

1. How Mastodon treats a Move whose target is locked (does it skip approval or not).
2. Rate limits (Mastodon allows one move per 30 days; confirm).
3. Which servers honour Move (Mastodon, Pleroma, Akkoma, GoToSocial do; some others do not).
4. Whether a Move can be started once the old server is unreachable (it cannot).

## Test accounts needed

- Account A on mastodon.ameth.org (the "old" account, will be moved): agoraspike_old.
- Account B on mastodon.ameth.org (the "new" account, alias target): agoraspike_new.
- A follower account on the same instance: agoraspike_fan (follows the old account and observes the move).

Credentials are not stored in this repo.

## Scenarios

### S1: Basic Move, unlocked target

1. On B, add A's actor URL to alsoKnownAs.
2. On A, start a move to B.
3. Verify A's actor now has movedTo pointing at B.
4. Verify followers of A receive a Move activity.
5. Verify each follower's server unfollows A and follows B.

Expected: followers move automatically.

### S2: Locked target

1. Make B locked (manually approves followers).
2. Repeat S1.
3. Observe whether followers are auto-accepted or require approval.

Record outcome in the "Findings" section.

### S3: Rate limit

1. Complete one move.
2. Attempt a second move within the same window.
3. Confirm rejection with a clear message and the next-allowed date.

### S4: Move to an alias not set

1. On A, attempt a move to B without adding A to B's alsoKnownAs.
2. Confirm refusal with a message naming what to set on the other side.

### S5: Move from an unreachable old server

1. Simulate the old server being down.
2. Confirm the move cannot be started and the UI explains why.

### S6: Server that ignores Move

1. Use a follower on a server known not to honour Move.
2. Confirm the follower stays on the old account and the UI surfaces this.

## Unauthenticated probes (automatable)

- WebFinger resolve for a handle: /.well-known/webfinger?resource=acct:handle@host
- Fetch actor JSON and inspect alsoKnownAs and movedTo.
- Fetch .well-known/nodeinfo to identify server software.

## Findings

### Unauthenticated probes

- mastodon.ameth.org is reachable (Mastodon 4.6.10, 37 users, open registrations).
- nodeinfo endpoint works with Accept: application/json.

### Review of the first results (checked against the public API, 2026-11-28)

The first draft of these findings did not match what the server shows, so they were rechecked against the unauthenticated Mastodon API (`/api/v1/accounts/lookup` and the follower and following lists).

### S1: basic Move, unlocked target: NOT VERIFIED

- Accounts: agoraspike_old (old), agoraspike_new (new), agoraspike_fan (follower).
- The server shows agoraspike_old with no `moved` account, and agoraspike_fan following nobody. Nothing records a Move having happened, and no follower was ever in place to move.
- The earlier claim that both actor records showed `alsoKnownAs` and `movedTo` is not supported by the current state. Treat S1 as not run.

### S2: Move into a locked target: strong evidence, not proof

- Accounts: agoraspike_old2 (old), agoraspike_locked (new, locked), agoraspike_fan2 (follower).
- agoraspike_old2 is moved to agoraspike_locked, which has manuallyApprovesFollowers true.
- agoraspike_locked has exactly one follower, agoraspike_fan2, and agoraspike_fan2 follows exactly one account, agoraspike_locked. agoraspike_old2 has no followers left. Pending follow requests are not counted in these totals, so the follow was accepted.
- This is what Mastodon moving a follower into a locked account without approval looks like. It cannot show who accepted it: if the account owner approved the request by hand, the result is the same.
- To make it conclusive, repeat once with a fresh trio and do not touch the locked account's follow requests at any point.

### Mastodon's follow-list CSV (read from Mastodon's source, 2026-11-28)

Taken from `app/models/export.rb` and `app/models/form/import.rb` in the Mastodon repository, not from a sample file.

- Export header: `Account address,Show boosts,Notify on new posts,Languages`. One row per followed account: `user@domain,true,false,` with languages joined by commas.
- Import accepts that header, or no header at all (older exports are one address per line). A first cell that is an address means no header.
- Addresses are trimmed and a leading `@` is removed. The two boolean columns are read as true or false. A file whose first header is `List name`, `#domain` or `#uri` is a different kind of export.
- Limits on import: 20,000 rows, 20 MB.
- The blocks export has no header and one column. The mutes export is `Account address,Hide notifications`.
- Built as AGORA-467.

### Not yet tested

- S3 rate limit, S4 move without the alias set, S5 old server unreachable, S6 a server that ignores Move.
- S3 to S6 should record what the other server does only. How Agora presents those cases is built in AGORA-468 and AGORA-471, not decided here.

## Conclusions feeding AGORA-465..470

- Locked-target behaviour: followers appear to move into a locked account without approval (see S2). Agora should still accept them automatically when it is the target, and the epic's rule stands. Confirm with one clean run before relying on it.
- Rate limit window: TBD (expected 30 days)
- Servers honouring Move: TBD
- Unreachable-old-server handling: TBD
