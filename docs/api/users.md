# Users API

All endpoints require `Authorization: Bearer <token>` unless noted.

---

## `GET /api/users/{username}`
Get a user's profile. Public profiles are accessible without auth.

**Response 200:** Profile object (see below)
**Errors:** `404` user not found or blocked

## `PATCH /api/users/me`
Update own profile.

**Body (all optional):**
```json
{
  "display_name": "string",
  "pronouns": "string",
  "bio": "string",
  "location": "string",
  "website": "string",
  "profile_private": false,
  "hide_timeline": false,
  "wall_approval_required": false,
  "cover_position": "50% 50%"
}
```
**Response 200:** Updated profile object

## `POST /api/users/me/avatar`
Multipart form. Field: `avatar`. Resized to 400×400 JPEG.
**Response 200:** `{"avatar_url": "/uploads/avatars/..."}`

## `POST /api/users/me/cover`
Multipart form. Field: `cover`. Resized to 1400×500 JPEG.
**Response 200:** `{"cover_url": "/uploads/covers/..."}`

## `GET /api/users/me/export`
Download GDPR data export as a ZIP file.
**Response 200:** `Content-Type: application/zip`

## `POST /api/users/me/request-deletion`
Request account deletion. Account deleted after grace period.
**Response 200:** `{"deletion_at": "timestamp"}`

## `DELETE /api/users/me/request-deletion`
Cancel a pending deletion request.
**Response 204**

## `POST /api/users/me/delete-immediately`
**Body:** `{"confirm": true}`
**Response 204**

## `GET /api/users/discover`
Returns public profiles for discovery.
**Response 200:** `[...profile objects...]`

## `POST /api/onboarding/complete` 🔒
Marks the caller as done with the getting started wizard, whether they finished or skipped it. Idempotent: the first timestamp is kept.
**Response 200:** `{"onboarding_completed": true}`

## `GET /api/onboarding/suggestions` 🔒
People for the wizard's Find people step. `inviter` is the account whose invite code the caller registered with, or `null` (email invites don't record one). `people` is up to 5 of the newest verified local accounts, leaving out the caller, the inviter, existing friends, private profiles, and blocks in either direction.
**Response 200:** `{"inviter": person | null, "people": [person]}`, where a person is `{ "id", "username", "display_name", "avatar_url", "bio", "friend_status" }` and `friend_status` is `""`, `"pending"` (the caller sent a request), `"pending_incoming"`, or `"friends"`.

## `GET /api/users/mention-search?q=...`
Autocomplete search for @mentions. Returns up to 10 results.
**Response 200:** `[{ "id", "username", "display_name", "avatar_url" }]`

## `POST /api/users/{username}/notify`
Subscribe to post notifications for a user.
**Response 204**

## `DELETE /api/users/{username}/notify`
Unsubscribe from post notifications.
**Response 204**

## `GET /api/users/me/aliases`
The other accounts the caller says are also theirs, published as `alsoKnownAs` on their actor (AGORA-465). The first half of a Fediverse move.

**Response 200:** `{ "aliases": [{ "actor_url": "https://...", "handle": "name@server" }], "max": 4 }`

## `POST /api/users/me/aliases`
**Body:** `{ "handle": "name@server" }` (a leading `@` is fine). Resolves the handle with WebFinger, fetches the actor (signed as the caller, with the ActivityPub `Accept` header) and requires a Person. Adding the same account twice changes nothing. Limited to 20 a hour per account.

**Response 200:** the same shape as `GET`. **Response 400** with a reason safe to show (unknown account, not a person, this account, limit reached). **Response 502** if the other server could not be reached.

## `DELETE /api/users/me/aliases?actor_url=...`
Removes an alias. **Response 200:** the remaining list. **Response 404** if it is not an alias of the caller.

## `POST /api/users/me/post-import`
Brings the caller's old posts in from a Mastodon archive (AGORA-470). **Multipart field `file`:** the `.tar.gz` Mastodon gives you, or its `outbox.json` alone (which brings in the text without the pictures). Stored and unpacked in the background. Up to 2 GB, one import at a time per member (**409** while one runs), three uploads a hour (**429**). **Response 202:** `{ "id": "uuid" }`. **Response 413** if the archive is too large.

Only the member's own public posts that are not replies are imported, as ordinary public posts with their original dates and pictures. Videos, boosts, polls and non-public posts are left out. Imported posts are never delivered to followers or Bluesky, never notify anyone, and cannot be created twice from the same archive.

## `GET /api/users/me/post-import`
The report of the caller's latest post import. **Response 200:** `{ "import": null }` or

```json
{
  "import": {
    "id": "uuid", "status": "done", "running": false, "message": "why it failed, when it did",
    "created_at": "timestamp", "finished_at": "timestamp", "total": 120,
    "counts": { "imported": 110, "already": 0, "skipped": 4, "failed": 1 },
    "left_out": { "boost": 300, "reply": 80, "not public": 12, "poll": 2 },
    "problems": [{ "source": "https://old.example/statuses/1", "result": "skipped", "detail": "Nothing to import. 1 video or audio file not imported" }]
  }
}
```
`status` is `extracting`, `running`, `done` or `failed`. `counts` are the posts that were queued; `left_out` counts what was set aside on purpose without a row each. `problems` carries up to 500 rows.

## `GET /api/users/me/move`
Where the caller stands on moving their account (AGORA-468).

**Response 200:**
```json
{
  "moved": false,
  "moved_to_actor_url": "https://...",
  "moved_to_handle": "name@server",
  "moved_at": "timestamp",
  "can_move": true,
  "next_move_allowed_at": "timestamp",
  "your_handle": "username@this-instance",
  "username": "username",
  "warnings": [{ "id": "people", "text": "..." }]
}
```
`warnings` is what to show before the confirm button, so the web and the app say the same thing. Its ids are `people`, `follows`, `posts`, `friends`, `bluesky` (only when the account has Bluesky on), `keep` and `limit`. The `moved_*` and `next_move_allowed_at` fields appear once the account has moved.

## `POST /api/users/me/move`
Moves the account to another Fediverse account, leaving this one as a redirect.

**Body:** `{ "handle": "name@server", "confirm_username": "the caller's own username" }`. The new account must already list this one in its `alsoKnownAs`. One move in 30 days. Limited to 10 a hour per account.

**Response 200:** the same body as `GET /api/users/me/move`. **Response 400** with a reason safe to show: the username does not match, the new account does not list this one as an alias (the message names the handle to add), a move too soon, an unknown or non-person account, an account on this instance, a blocked server. **Response 502** if the other server could not be reached.

---

## Profile Object

```json
{
  "id": "uuid",
  "username": "string",
  "email": "string (own profile only)",
  "display_name": "string",
  "pronouns": "string",
  "bio": "string",
  "avatar_url": "string",
  "cover_url": "string",
  "cover_position": "string",
  "location": "string",
  "website": "string",
  "role": "user|moderator|admin",
  "profile_private": false,
  "hide_timeline": false,
  "wall_approval_required": false,
  "is_remote": false,
  "remote_instance": "string",
  "friend_status": "self|accepted|pending|pending_incoming|declined|blocked|none",
  "friend_count": 0,
  "post_notifications_enabled": false,
  "is_blocked": false,
  "email_verified": true,
  "deletion_requested_at": "timestamp",
  "moved_to_actor_url": "string, only for an account that has moved (AGORA-466, 468)",
  "moved_to_handle": "string, only for a local account that has moved",
  "moved_to_username": "string, only when the account it moved to is cached here too; link to /profile/<it>",
  "created_at": "timestamp"
}
```
