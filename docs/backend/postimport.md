# Post History Import (AGORA-470)

Brings a member's old posts in from a Mastodon archive. Package `internal/postimport`.

## What it creates

Ordinary public posts on the member's account, with their original `created_at`, from the statuses in the archive that are the member's own, public (`to` includes the public collection) and not replies. Boosts (`Announce`), replies, polls (`Question`), unlisted posts and anything else are counted in `post_imports.skipped` by reason, without a row each.

It deliberately goes around the code that creates a post, which is what announces it. An imported post is inserted with `federate_ap` and `federate_atproto` false, nothing is queued for delivery, nothing notifies anyone, and with a date from years ago it does not surface in a feed as new. It keeps no old URLs, replies or likes. The post is still public, so it is on the profile and in the member's ActivityPub outbox like any other public post.

## Flow

1. `Upload` (`POST /users/me/post-import`) inserts a `post_imports` row first. A unique index allows one unfinished import per member (`status IN ('extracting', 'running')`), so two uploads at once cannot both start. The multipart body is read as a stream into `archive.upload` under the working directory, never held in memory.
2. `run` waits for the single worker slot (one import is worked on at a time across the instance), then `extractArchive` copies `outbox.json` and `media_attachments/` out of the `.tar.gz`. A bare `outbox.json` is accepted too.
3. `parseOutbox` streams `outbox.json`, and each post worth importing becomes a `post_import_rows` row, queued. The import becomes `running`.
4. `work` imports the queued rows one at a time (`importOne`), pausing briefly between them. Each row ends `imported`, `already`, `skipped` or `failed`.
5. The import becomes `done`, and the working files are deleted.

The rows are the work queue and the report, so a restart carries on where it stopped (`Resume`, called at startup). One still being unpacked, or whose working files are gone (a rebuilt container), is marked failed and the member uploads again. Only the latest import per member is shown.

## Safety

The archive is untrusted. `extractArchive` extracts plain files only, never links; refuses a name with `..`; keeps only `outbox.json` and `media_attachments/`; and caps the upload (2 GB), what is kept (4 GB, 50,000 files), what it expands to (16 GB) and the post count (20,000). `safeJoin` is the second check on every path, and is used again when a picture is read back.

The working files are under `os.TempDir()/agora-post-imports`, **not** the uploads folder, which is served publicly. Imports interrupted by a rebuild lose them.

## Media

A picture goes through `media.SaveImageBytes`, the same code an upload uses (HEIC conversion, orientation, resizing, re-encoding), so an imported picture is treated exactly like a posted one. Its description is kept as alt text. Up to ten pictures a post. A picture that is missing from the archive, or cannot be read, is noted on the row and the post still comes in. Videos and audio are **not** imported: the video pipeline is a separate asynchronous transcode, and a post that is only a video is skipped.

## Duplicates

`posts.import_source_id` holds the status's id on the old server, with a unique index on `(author_id, import_source_id)`, so importing the same archive twice creates nothing the second time.
