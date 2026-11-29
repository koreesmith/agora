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

### S2 result: Move into a locked target

- Test accounts: agoraspike_old2 (old), agoraspike_locked (new, locked), agoraspike_fan2 (follower).
- agoraspike_locked has manuallyApprovesFollowers = true.
- After completing the Move via the Mastodon UI, actor records confirmed:
  - agoraspike_locked alsoKnownAs = [agoraspike_old2 actor URL]
  - agoraspike_old2 movedTo = agoraspike_locked actor URL
- The two-way handshake succeeds even when the target is locked.
- Follower result: the locked target shows "Followed by agoraspike_fan2" but also displays a "request" button. Interpretation is ambiguous; needs further manual confirmation. Recorded as inconclusive for the auto-accept question.

### S1 result: basic Move, unlocked target

- Test accounts: agoraspike_old (old), agoraspike_new (new), agoraspike_fan (follower).
- After completing the Move via the Mastodon UI, actor records confirmed:
  - agoraspike_new alsoKnownAs = [agoraspike_old actor URL]
  - agoraspike_old movedTo = agoraspike_new actor URL
- The two-way handshake (alsoKnownAs on new, movedTo on old) is exactly as described in the epic.
- Followers are expected to re-point to the new account on servers that honour Move.

## Conclusions feeding AGORA-465..470

- Locked-target behaviour: TBD
- Rate limit window: TBD (expected 30 days)
- Servers honouring Move: TBD
- Unreachable-old-server handling: TBD
