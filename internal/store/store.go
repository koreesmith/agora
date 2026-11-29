package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"

	_ "github.com/lib/pq"
)

type DB struct {
	*sql.DB
}

func Open(dsn string) (*DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(5)
	return &DB{db}, nil
}

// migrationLockKey names the advisory lock Migrate holds. Any constant works,
// as long as nothing else in the database uses the same one.
const migrationLockKey int64 = 0x61676f7261 // "agora"

// Migrate brings the schema up to date.
//
// AGORA-399: it holds a Postgres advisory lock while it runs, so concurrent
// migrators (two backends starting at once, or parallel test packages sharing
// one database) take turns instead of running the same statement together,
// which failed with errors like `constraint ... already exists`. The lock is
// session-level, so the statements run on the one connection that holds it.
// A migrator that waits finds everything already applied.
func (db *DB) Migrate() error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("migrate: lock: %w", err)
	}
	defer conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey)

	log.Println("store: running migrations")
	for i, m := range schema {
		if _, err := conn.ExecContext(ctx, m); err != nil {
			return fmt.Errorf("migration %d: %w", i, err)
		}
	}
	log.Println("store: migrations complete")
	return nil
}

// NeedsSetup returns true if no admin user exists yet.
func (db *DB) NeedsSetup() (bool, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE role = 'admin'`).Scan(&count)
	if err != nil {
		return false, err
	}
	return count == 0, nil
}

var schema = []string{
	`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`,
	`CREATE EXTENSION IF NOT EXISTS "pg_trgm"`,

	// ── Users ──────────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS users (
		id                        UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
		username                  VARCHAR(50)  UNIQUE NOT NULL,
		email                     VARCHAR(255) UNIQUE NOT NULL,
		password_hash             TEXT         NOT NULL,
		display_name              VARCHAR(100) NOT NULL DEFAULT '',
		bio                       TEXT         NOT NULL DEFAULT '',
		avatar_url                TEXT         NOT NULL DEFAULT '',
		cover_url                 TEXT         NOT NULL DEFAULT '',
		location                  VARCHAR(100) NOT NULL DEFAULT '',
		website                   VARCHAR(255) NOT NULL DEFAULT '',
		role                      VARCHAR(20)  NOT NULL DEFAULT 'user'
		                            CHECK (role IN ('user','moderator','admin')),
		is_suspended              BOOLEAN      NOT NULL DEFAULT FALSE,
		suspension_reason         TEXT         NOT NULL DEFAULT '',
		email_verified            BOOLEAN      NOT NULL DEFAULT FALSE,
		email_verify_token        TEXT         NOT NULL DEFAULT '',
		email_verify_expires      TIMESTAMPTZ,
		password_reset_token      TEXT         NOT NULL DEFAULT '',
		password_reset_expires    TIMESTAMPTZ,
		profile_private           BOOLEAN      NOT NULL DEFAULT TRUE,
		deletion_requested_at     TIMESTAMPTZ,
		deletion_scheduled_at     TIMESTAMPTZ,
		is_remote                 BOOLEAN      NOT NULL DEFAULT FALSE,
		remote_instance           TEXT         NOT NULL DEFAULT '',
		remote_user_id            TEXT         NOT NULL DEFAULT '',
		federation_public_key     TEXT         NOT NULL DEFAULT '',
		federation_private_key    TEXT         NOT NULL DEFAULT '',
		email_notifications_enabled BOOLEAN    NOT NULL DEFAULT TRUE,
		created_at                TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		updated_at                TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	)`,
	// Migration: add column if upgrading from older schema
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS email_notifications_enabled BOOLEAN NOT NULL DEFAULT TRUE`,
	`CREATE INDEX IF NOT EXISTS idx_users_username_trgm ON users USING gin(username gin_trgm_ops)`,
	`CREATE INDEX IF NOT EXISTS idx_users_dispname_trgm ON users USING gin(display_name gin_trgm_ops)`,
	`CREATE INDEX IF NOT EXISTS idx_users_remote        ON users(is_remote, remote_instance)`,

	// ── Friend groups ──────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS friend_groups (
		id         UUID         PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id    UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       VARCHAR(100) NOT NULL,
		created_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		UNIQUE(user_id, name)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_fg_user ON friend_groups(user_id)`,

	`CREATE TABLE IF NOT EXISTS friend_group_members (
		group_id   UUID NOT NULL REFERENCES friend_groups(id) ON DELETE CASCADE,
		friend_id  UUID NOT NULL REFERENCES users(id)         ON DELETE CASCADE,
		PRIMARY KEY (group_id, friend_id)
	)`,

	// ── Friendships ────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS friendships (
		id           UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		requester_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		addressee_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		status       VARCHAR(20) NOT NULL DEFAULT 'pending'
		               CHECK (status IN ('pending','accepted','declined','blocked')),
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(requester_id, addressee_id),
		CHECK (requester_id <> addressee_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_fs_requester ON friendships(requester_id, status)`,
	`CREATE INDEX IF NOT EXISTS idx_fs_addressee ON friendships(addressee_id, status)`,

	// ── Posts ──────────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS posts (
		id              UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		author_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		content         TEXT        NOT NULL DEFAULT '',
		image_url       TEXT        NOT NULL DEFAULT '',
		visibility      VARCHAR(20) NOT NULL DEFAULT 'friends'
		                  CHECK (visibility IN ('public','friends','group','private')),
		group_id        UUID        REFERENCES friend_groups(id) ON DELETE SET NULL,
		parent_id       UUID        REFERENCES posts(id)         ON DELETE CASCADE,
		repost_of_id    UUID        REFERENCES posts(id)         ON DELETE SET NULL,
		is_remote       BOOLEAN     NOT NULL DEFAULT FALSE,
		remote_post_id  TEXT        NOT NULL DEFAULT '',
		remote_instance TEXT        NOT NULL DEFAULT '',
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		deleted_at      TIMESTAMPTZ
	)`,
	`CREATE INDEX IF NOT EXISTS idx_posts_author  ON posts(author_id, created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_posts_parent  ON posts(parent_id)`,
	`CREATE INDEX IF NOT EXISTS idx_posts_created ON posts(created_at DESC)`,

	// ── Likes ──────────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS likes (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id    UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,

	// ── Reactions (AGORA-25) ──────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS reactions (
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id         UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		reaction_type   VARCHAR(20) NOT NULL CHECK (reaction_type IN ('like','love','laugh','wow','care','thankful','pride','sad','angry','dislike')),
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_reactions_post ON reactions(post_id)`,

	// ── Notifications ──────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS notifications (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		actor_id   UUID        REFERENCES users(id) ON DELETE SET NULL,
		type       VARCHAR(50) NOT NULL,
		post_id    UUID        REFERENCES posts(id) ON DELETE CASCADE,
		data       TEXT        NOT NULL DEFAULT '',
		read       BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_notif_user ON notifications(user_id, read, created_at DESC)`,
	// AGORA-460: the comment a notification is about, so the apps can open the post at it.
	`ALTER TABLE notifications ADD COLUMN IF NOT EXISTS comment_id UUID REFERENCES posts(id) ON DELETE SET NULL`,

	// ── Reports ────────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS reports (
		id                 UUID         PRIMARY KEY DEFAULT uuid_generate_v4(),
		reporter_id        UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		reported_user_id   UUID         REFERENCES users(id)  ON DELETE CASCADE,
		reported_post_id   UUID         REFERENCES posts(id)  ON DELETE CASCADE,
		reason             VARCHAR(100) NOT NULL,
		details            TEXT         NOT NULL DEFAULT '',
		status             VARCHAR(20)  NOT NULL DEFAULT 'pending'
		                     CHECK (status IN ('pending','reviewed','dismissed','actioned')),
		reviewed_by        UUID         REFERENCES users(id)  ON DELETE SET NULL,
		reviewed_at        TIMESTAMPTZ,
		review_notes       TEXT         NOT NULL DEFAULT '',
		created_at         TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_reports_status ON reports(status, created_at DESC)`,

	// ── Invite codes ───────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS invite_codes (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		code       TEXT        UNIQUE NOT NULL,
		created_by UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		used_by    UUID        REFERENCES users(id) ON DELETE SET NULL,
		used_at    TIMESTAMPTZ,
		expires_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// ── Instance settings ──────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS instance_settings (
		key        VARCHAR(100) PRIMARY KEY,
		value      TEXT         NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	)`,
	`INSERT INTO instance_settings (key, value) VALUES
		('instance_name',        'Agora'),
		('instance_description', 'A federated, privacy-first social network.'),
		('registration_mode',    'open'),
		('federation_enabled',   'false'),
		('deletion_grace_days',  '30'),
		('smtp_host',            ''),
		('smtp_port',            '587'),
		('smtp_user',            ''),
		('smtp_password',        ''),
		('smtp_from',            'noreply@localhost'),
		('smtp_enabled',         'false'),
		('logo_url',             ''),
		('atproto_enabled',      'false'),
		-- AGORA-438: whether the Reels Discover tab is offered. 'true' unless an
		-- admin turns it off.
		('reels_discover_enabled', 'true'),
		-- AGORA-444: the longest video this instance accepts, in seconds (at most
		-- 120), and how much video storage each account may use, in MB (0 = no
		-- limit).
		('video_max_seconds', '120'),
		('video_quota_mb', '0'),
		-- AGORA-285: 'manual' or 'auto'. Defaults to manual so the feature
		-- can't silently start binding handles on an instance that upgrades
		-- into it — DNS verification already proves the user controls the
		-- domain, so auto is a perfectly reasonable choice, just not one to
		-- make on an admin's behalf.
		('custom_domain_approval', 'manual'),
		-- AGORA-329: 'anyone' or 'peered_only'. A friend request is the one
		-- inbound activity that demands a human response, which makes it a spam
		-- surface an ordinary follow is not. Defaults open, matching the
		-- position everywhere else in the federation layer; the setting is the
		-- lever for an admin receiving sprayed requests, so they do not need a
		-- code change to respond.
		('friend_requests_from', 'anyone'),
		-- AGORA-361: 'true' or 'false'. Lets the sole user of a single-user
		-- instance claim the instance's own domain as their AT Proto handle
		-- with no DNS setup, since the instance's own web server already
		-- answers for that domain. Defaults false: it only ever does anything
		-- when the instance also genuinely has exactly one real user, but an
		-- admin should still turn it on deliberately rather than have it
		-- appear automatically on every upgrade.
		('single_user_domain_handle', 'false')
	ON CONFLICT (key) DO NOTHING`,

	// ── Federated instances ────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS federated_instances (
		id           UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		domain       TEXT        UNIQUE NOT NULL,
		name         TEXT        NOT NULL DEFAULT '',
		public_key   TEXT        NOT NULL DEFAULT '',
		instance_url TEXT        NOT NULL DEFAULT '',
		status       VARCHAR(20) NOT NULL DEFAULT 'active'
		               CHECK (status IN ('active','blocked','pending')),
		last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// ── Audit log ──────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS audit_log (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		actor_id    UUID        REFERENCES users(id) ON DELETE SET NULL,
		action      TEXT        NOT NULL,
		target_type TEXT        NOT NULL DEFAULT '',
		target_id   TEXT        NOT NULL DEFAULT '',
		details     TEXT        NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_actor ON audit_log(actor_id, created_at DESC)`,

	// ── Sessions ───────────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS sessions (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		token_hash  TEXT        NOT NULL,
		user_agent  TEXT        NOT NULL DEFAULT '',
		ip_address  TEXT        NOT NULL DEFAULT '',
		last_active TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_user  ON sessions(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_token ON sessions(token_hash)`,

	// ── Community Groups ───────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS community_groups (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		name        VARCHAR(100) NOT NULL,
		slug        VARCHAR(110) UNIQUE NOT NULL,
		description TEXT         NOT NULL DEFAULT '',
		cover_url   TEXT         NOT NULL DEFAULT '',
		avatar_url  TEXT         NOT NULL DEFAULT '',
		privacy     VARCHAR(20)  NOT NULL DEFAULT 'public'
		                CHECK (privacy IN ('public','private')),
		created_by  UUID         NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
		member_count INT         NOT NULL DEFAULT 1,
		post_count  INT          NOT NULL DEFAULT 0,
		created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cg_slug    ON community_groups(slug)`,
	`CREATE INDEX IF NOT EXISTS idx_cg_created ON community_groups(created_at DESC)`,

	`CREATE TABLE IF NOT EXISTS community_group_members (
		group_id   UUID        NOT NULL REFERENCES community_groups(id) ON DELETE CASCADE,
		user_id    UUID        NOT NULL REFERENCES users(id)            ON DELETE CASCADE,
		role       VARCHAR(20) NOT NULL DEFAULT 'member'
		               CHECK (role IN ('owner','mod','member')),
		joined_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (group_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cgm_user  ON community_group_members(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_cgm_group ON community_group_members(group_id, role)`,

	// community_group_posts links existing posts to a group
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS community_group_id UUID REFERENCES community_groups(id) ON DELETE SET NULL`,
	`CREATE INDEX IF NOT EXISTS idx_posts_community_group ON posts(community_group_id, created_at DESC)`,

	`CREATE TABLE IF NOT EXISTS community_group_invites (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		group_id   UUID        NOT NULL REFERENCES community_groups(id) ON DELETE CASCADE,
		token      TEXT        UNIQUE NOT NULL,
		created_by UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		max_uses   INT         NOT NULL DEFAULT 0,
		uses       INT         NOT NULL DEFAULT 0,
		expires_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cgi_token ON community_group_invites(token)`,
	`CREATE INDEX IF NOT EXISTS idx_cgi_group ON community_group_invites(group_id)`,

	`CREATE TABLE IF NOT EXISTS community_group_join_requests (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		group_id    UUID        NOT NULL REFERENCES community_groups(id) ON DELETE CASCADE,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		message     TEXT        NOT NULL DEFAULT '',
		status      VARCHAR(20) NOT NULL DEFAULT 'pending'
		                CHECK (status IN ('pending','approved','rejected')),
		reviewed_by UUID        REFERENCES users(id) ON DELETE SET NULL,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		reviewed_at TIMESTAMPTZ,
		UNIQUE(group_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_cgjr_group ON community_group_join_requests(group_id, status)`,
	`CREATE INDEX IF NOT EXISTS idx_cgjr_user  ON community_group_join_requests(user_id)`,

	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS edited_at TIMESTAMPTZ`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS content_warning TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS cover_position TEXT NOT NULL DEFAULT '50% 50%'`,
	`ALTER TABLE community_groups ADD COLUMN IF NOT EXISTS cover_position TEXT NOT NULL DEFAULT '50% 50%'`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS link_url         TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS link_title       TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS link_description TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS link_image       TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS link_domain      TEXT NOT NULL DEFAULT ''`,

	`CREATE TABLE IF NOT EXISTS instance_rules (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		position   INT         NOT NULL DEFAULT 0,
		text       TEXT        NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_rules_position ON instance_rules(position ASC)`,

	// Track when remote user profiles were last synced
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS remote_synced_at TIMESTAMPTZ`,

	// Standard ActivityPub followers — remote actors (e.g. Mastodon accounts)
	// following a local user's public posts. Distinct from Agora's own
	// friendships/federation_queue, which serve the older Agora-to-Agora protocol.
	`CREATE TABLE IF NOT EXISTS ap_followers (
		id                  UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		followed_user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		follower_actor_url  TEXT        NOT NULL,
		follower_inbox_url  TEXT        NOT NULL,
		created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (followed_user_id, follower_actor_url)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_ap_followers_user ON ap_followers(followed_user_id)`,

	// Outbound ActivityPub delivery queue — separate from federation_queue
	// because standard HTTP Signatures must be computed at send time (fresh
	// Date header per attempt), not once at enqueue time.
	`CREATE TABLE IF NOT EXISTS ap_delivery_queue (
		id            UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		actor_user_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		inbox_url     TEXT        NOT NULL,
		activity      JSONB       NOT NULL,
		attempts      INT         NOT NULL DEFAULT 0,
		last_error    TEXT        NOT NULL DEFAULT '',
		next_attempt  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_ap_delivery_next ON ap_delivery_queue(next_attempt ASC) WHERE attempts < 10`,

	`CREATE TABLE IF NOT EXISTS albums (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		owner_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title       VARCHAR(100) NOT NULL,
		description TEXT        NOT NULL DEFAULT '',
		cover_url   TEXT        NOT NULL DEFAULT '',
		visibility  VARCHAR(20) NOT NULL DEFAULT 'friends'
		                CHECK (visibility IN ('public','friends','private')),
		photo_count INT         NOT NULL DEFAULT 0,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_albums_owner   ON albums(owner_id, created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_albums_public  ON albums(visibility, created_at DESC)`,

	`CREATE TABLE IF NOT EXISTS album_photos (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		album_id    UUID        NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
		uploader_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		url         TEXT        NOT NULL,
		caption     TEXT        NOT NULL DEFAULT '',
		position    INT         NOT NULL DEFAULT 0,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_album_photos_album ON album_photos(album_id, position ASC, created_at ASC)`,

	// Pronouns support
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS pronouns VARCHAR(50) NOT NULL DEFAULT ''`,

	// ── Post notifications (AGORA-33) ─────────────────────────────────────
	// follower_id wants to be notified when followed_id posts
	`CREATE TABLE IF NOT EXISTS post_notifications (
		follower_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		followed_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (follower_id, followed_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_notif_followed ON post_notifications(followed_id)`,

	// ── Wall posts (AGORA-19) ──────────────────────────────────────────────
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS wall_user_id UUID REFERENCES users(id) ON DELETE CASCADE`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS wall_status  VARCHAR(20) NOT NULL DEFAULT 'approved'
		CHECK (wall_status IN ('approved','pending','rejected'))`,
	`CREATE INDEX IF NOT EXISTS idx_posts_wall ON posts(wall_user_id, wall_status, created_at DESC)`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS wall_approval_required BOOLEAN NOT NULL DEFAULT FALSE`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS expo_push_token TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS unsubscribe_token TEXT NOT NULL DEFAULT ''`,
	// Backfill unsubscribe tokens using uuid instead of gen_random_bytes
	`UPDATE users SET unsubscribe_token = replace(uuid_generate_v4()::text, '-', '') || replace(uuid_generate_v4()::text, '-', '') WHERE unsubscribe_token = ''`,

	// ── Polls (AGORA-5) ────────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS poll_options (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		post_id    UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		text       VARCHAR(200) NOT NULL,
		position   INT         NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_poll_options_post ON poll_options(post_id, position ASC)`,

	`CREATE TABLE IF NOT EXISTS poll_votes (
		user_id    UUID NOT NULL REFERENCES users(id)         ON DELETE CASCADE,
		option_id  UUID NOT NULL REFERENCES poll_options(id)  ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, option_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_poll_votes_option ON poll_votes(option_id)`,

	// ── Blocks (AGORA-45) ─────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS blocks (
		blocker_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		blocked_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (blocker_id, blocked_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_blocks_blocker ON blocks(blocker_id)`,
	`CREATE INDEX IF NOT EXISTS idx_blocks_blocked ON blocks(blocked_id)`,

	// ── Direct Messages (AGORA-34) ─────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS conversations (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE TABLE IF NOT EXISTS conversation_participants (
		conversation_id UUID NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
		user_id         UUID NOT NULL REFERENCES users(id)         ON DELETE CASCADE,
		last_read_at    TIMESTAMPTZ,
		read_receipts   BOOLEAN NOT NULL DEFAULT TRUE,
		is_accepted     BOOLEAN NOT NULL DEFAULT TRUE,
		PRIMARY KEY (conversation_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_conv_participants_user ON conversation_participants(user_id)`,
	`CREATE TABLE IF NOT EXISTS messages (
		id              UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		conversation_id UUID        NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
		author_id       UUID        NOT NULL REFERENCES users(id)         ON DELETE CASCADE,
		content         TEXT        NOT NULL DEFAULT '',
		image_url       TEXT        NOT NULL DEFAULT '',
		edited_at       TIMESTAMPTZ,
		deleted_at      TIMESTAMPTZ,
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_conv ON messages(conversation_id, created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS message_reactions (
		message_id UUID NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		user_id    UUID NOT NULL REFERENCES users(id)    ON DELETE CASCADE,
		reaction   VARCHAR(50) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (message_id, user_id)
	)`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS dm_privacy VARCHAR(20) NOT NULL DEFAULT 'everyone'`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS waitlist_status VARCHAR(20) NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS waitlist_token TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS idx_users_waitlist ON users(waitlist_status, created_at) WHERE waitlist_status = 'pending'`,
	`ALTER TABLE reactions DROP CONSTRAINT IF EXISTS reactions_reaction_type_check`,
	// AGORA-305: 'vomit' retired in favour of 'dislike'. Must sit between the
	// DROP and the ADD above/below, because with either constraint in force the
	// UPDATE violates it (the old list has no 'dislike', the new one no 'vomit').
	// Idempotent by nature rather than guarded: once the new constraint is on,
	// no row can become 'vomit' again, so this can never re-fire on live data.
	`UPDATE reactions SET reaction_type = 'dislike' WHERE reaction_type = 'vomit'`,
	`ALTER TABLE reactions ADD CONSTRAINT reactions_reaction_type_check CHECK (reaction_type IN ('like','love','laugh','wow','care','thankful','pride','sad','angry','dislike'))`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS poll_expires_at TIMESTAMPTZ`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS poll_multiple_choice BOOLEAN NOT NULL DEFAULT FALSE`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS poll_allows_new_options BOOLEAN NOT NULL DEFAULT FALSE`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS hide_timeline BOOLEAN NOT NULL DEFAULT FALSE`,
	// AGORA-74: Enhanced moderation
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS suspension_expires_at TIMESTAMPTZ`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS suspension_notes TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS banned_at TIMESTAMPTZ`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS ban_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS ban_notes TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE reports ADD COLUMN IF NOT EXISTS violation_type VARCHAR(50) NOT NULL DEFAULT ''`,
	`ALTER TABLE reports ADD COLUMN IF NOT EXISTS rule_id UUID REFERENCES instance_rules(id) ON DELETE SET NULL`,
	`ALTER TABLE reports ADD COLUMN IF NOT EXISTS reported_comment_id UUID REFERENCES posts(id) ON DELETE CASCADE`,
	`CREATE TABLE IF NOT EXISTS instance_bans (
		id           UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		instance     TEXT        NOT NULL UNIQUE,
		reason       TEXT        NOT NULL DEFAULT '',
		notes        TEXT        NOT NULL DEFAULT '',
		banned_by    UUID        REFERENCES users(id) ON DELETE SET NULL,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`ALTER TABLE reports ALTER COLUMN reason SET DEFAULT ''`,

	// ── Email change (AGORA-81) ────────────────────────────────────────────
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS pending_email TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS email_change_token TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS email_change_expires TIMESTAMPTZ`,

	// ── Online presence (AGORA-91) ─────────────────────────────────────────
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS last_active_at TIMESTAMPTZ`,

	// ── Album friend-list privacy (AGORA-64) ──────────────────────────────
	`ALTER TABLE albums DROP CONSTRAINT IF EXISTS albums_visibility_check`,
	`ALTER TABLE albums ADD CONSTRAINT albums_visibility_check CHECK (visibility IN ('public','friends','group','private'))`,
	`ALTER TABLE albums ADD COLUMN IF NOT EXISTS friend_group_id UUID REFERENCES friend_groups(id) ON DELETE SET NULL`,

	// ── Custom feeds (AGORA-99) ────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS custom_feeds (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		owner_id   UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       VARCHAR(100) NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_custom_feeds_owner ON custom_feeds(owner_id, created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS custom_feed_filters (
		id          UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		feed_id     UUID        NOT NULL REFERENCES custom_feeds(id) ON DELETE CASCADE,
		filter_type VARCHAR(30) NOT NULL CHECK (filter_type IN ('friend_group','community_group','exclude_friend','exclude_group','post_type')),
		value       TEXT        NOT NULL,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	// AGORA-111/AGORA-146: filter_type's allowed set is defined once, further
	// down (search custom_feed_filters_filter_type_check) — it must stay a
	// single statement covering every currently-valid value. This migration
	// runner re-executes the whole schema list on every startup with no
	// "already applied" tracking, so an earlier, narrower version of this
	// same ALTER TABLE...ADD CONSTRAINT would permanently fail once any row
	// used a value only the later version allows (exactly what happened when
	// AGORA-146 added a second such statement instead of widening this one).
	`CREATE INDEX IF NOT EXISTS idx_custom_feed_filters_feed ON custom_feed_filters(feed_id)`,

	// ── Multi-photo posts (AGORA-93) ───────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS post_photos (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		post_id    UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		url        TEXT        NOT NULL,
		position   INT         NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_photos_post ON post_photos(post_id, position ASC)`,

	// ── Pages (AGORA-106) ─────────────────────────────────────────────────
	`CREATE TABLE IF NOT EXISTS pages (
		id               UUID         PRIMARY KEY DEFAULT uuid_generate_v4(),
		slug             VARCHAR(50)  UNIQUE NOT NULL,
		display_name     VARCHAR(100) NOT NULL,
		bio              TEXT         NOT NULL DEFAULT '',
		avatar_url       TEXT         NOT NULL DEFAULT '',
		cover_url        TEXT         NOT NULL DEFAULT '',
		cover_position   TEXT         NOT NULL DEFAULT '50% 50%',
		page_type        VARCHAR(30)  NOT NULL DEFAULT ''
		                   CHECK (page_type IN ('band','business','organization','creator','')),
		owner_id         UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		privacy          VARCHAR(20)  NOT NULL DEFAULT 'public'
		                   CHECK (privacy IN ('public','private')),
		subscriber_count INT          NOT NULL DEFAULT 0,
		post_count       INT          NOT NULL DEFAULT 0,
		is_verified      BOOLEAN      NOT NULL DEFAULT FALSE,
		is_featured      BOOLEAN      NOT NULL DEFAULT FALSE,
		created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		updated_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_pages_slug    ON pages(slug)`,
	`CREATE INDEX IF NOT EXISTS idx_pages_owner   ON pages(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_pages_popular ON pages(subscriber_count DESC) WHERE privacy = 'public'`,

	`CREATE TABLE IF NOT EXISTS page_subscribers (
		page_id    UUID        NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (page_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_page_subs_user ON page_subscribers(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_page_subs_page ON page_subscribers(page_id)`,

	// Link posts to a page
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS page_id UUID REFERENCES pages(id) ON DELETE SET NULL`,
	`CREATE INDEX IF NOT EXISTS idx_posts_page ON posts(page_id, created_at DESC)`,

	// ── Feed interaction tracking (AGORA-102) ─────────────────────────────
	`CREATE TABLE IF NOT EXISTS feed_interactions (
		id               UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id          UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		target_user_id   UUID        REFERENCES users(id) ON DELETE CASCADE,
		post_id          UUID        REFERENCES posts(id) ON DELETE CASCADE,
		interaction_type VARCHAR(30) NOT NULL
		                   CHECK (interaction_type IN ('like','comment','repost','profile_view','link_click','post_view')),
		created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_feed_int_user    ON feed_interactions(user_id, created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_feed_int_target  ON feed_interactions(target_user_id, created_at DESC)`,

	// ── AGORA-128: page reporting (must come after pages table is created) ────
	`ALTER TABLE reports ADD COLUMN IF NOT EXISTS reported_page_id UUID REFERENCES pages(id) ON DELETE CASCADE`,

	// ── AGORA-119: video posts ─────────────────────────────────────────────
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_url       TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_thumb_url TEXT NOT NULL DEFAULT ''`,

	// ── AGORA-113: page analytics events ──────────────────────────────────
	`CREATE TABLE IF NOT EXISTS page_analytics_events (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		page_id    UUID        NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		event_type VARCHAR(30) NOT NULL
		             CHECK (event_type IN ('subscribe','unsubscribe','post_view','post_like','post_comment','post_repost')),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_pae_page_time ON page_analytics_events(page_id, created_at DESC)`,
	`ALTER TABLE custom_feeds ADD COLUMN IF NOT EXISTS smart_ranking BOOLEAN NOT NULL DEFAULT false`,

	// ── AGORA-137: async video transcoding jobs ───────────────────────────
	`CREATE TABLE IF NOT EXISTS video_transcode_jobs (
		id              UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		status          VARCHAR(20) NOT NULL DEFAULT 'processing'
		                  CHECK (status IN ('processing','done','failed')),
		video_url       TEXT        NOT NULL DEFAULT '',
		video_thumb_url TEXT        NOT NULL DEFAULT '',
		error           TEXT        NOT NULL DEFAULT '',
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_video_jobs_user ON video_transcode_jobs(user_id, created_at DESC)`,

	// ── AGORA-437: a video's shape, so players can lay it out before it loads ──
	// 0 means unknown (older videos until the startup backfill reaches them,
	// and remote videos whose source doesn't say).
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_width       INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_height      INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_duration_ms INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE video_transcode_jobs ADD COLUMN IF NOT EXISTS video_width       INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE video_transcode_jobs ADD COLUMN IF NOT EXISTS video_height      INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE video_transcode_jobs ADD COLUMN IF NOT EXISTS video_duration_ms INTEGER NOT NULL DEFAULT 0`,

	// ── AGORA-444: how much disk a video takes (the video and its thumbnail), for
	// per-account storage limits. A post's figure is copied from its upload job.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS video_bytes BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE video_transcode_jobs ADD COLUMN IF NOT EXISTS video_bytes BIGINT NOT NULL DEFAULT 0`,

	// ── AGORA-447: pinned posts. A person pins a few of their own posts to the
	// top of their profile. The post itself decides who can see it, so this only
	// records the choice and when it was made (newest pin first). Rows go with the
	// post or the account.
	`CREATE TABLE IF NOT EXISTS pinned_posts (
		user_id   UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id   UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		pinned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_pinned_posts_post ON pinned_posts(post_id)`,

	// ── AGORA-431: draft posts. What someone had in the compose box and chose to
	// save and finish later, on any device. The composer's own fields are kept as
	// one JSON object, so a new field in the composer needs no migration, and the
	// uploaded files it points to are listed apart so cleaning up unused media
	// leaves them alone.
	`CREATE TABLE IF NOT EXISTS post_drafts (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		content    TEXT        NOT NULL DEFAULT '',
		data       JSONB       NOT NULL DEFAULT '{}',
		media_urls TEXT[]      NOT NULL DEFAULT '{}',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_drafts_user ON post_drafts(user_id, updated_at DESC)`,

	// ── AGORA-438: Reels ───────────────────────────────────────────────────────
	// Which reels a user has watched, so the feed doesn't show them again.
	`CREATE TABLE IF NOT EXISTS reel_views (
		user_id   UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id   UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		viewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,

	// AGORA-145: per-account opt-out of standard ActivityPub federation,
	// separate from the instance-wide federation_enabled toggle.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS activitypub_enabled BOOLEAN NOT NULL DEFAULT true`,

	// AGORA-147: remote-actor identity for standard-ActivityPub user stubs
	// (distinct from remote_user_id/remote_instance, which the older custom
	// protocol's stubs use), plus idempotency for inbound remote posts/replies.
	// The posts unique index also fixes a pre-existing bug in the old custom
	// protocol's handleInboundPost, whose bare ON CONFLICT DO NOTHING had no
	// matching constraint to target — Postgres's bare ON CONFLICT DO NOTHING
	// applies to any unique-constraint violation on the table, so this index
	// makes that existing code correctly dedupe too.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS ap_actor_url TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS ap_inbox_url TEXT NOT NULL DEFAULT ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_ap_actor_url ON users(ap_actor_url) WHERE ap_actor_url != ''`,
	// Defensive cleanup before adding the constraint below: the old protocol's
	// dedup bug means duplicate (remote_post_id, remote_instance) rows may
	// already exist. Keep the earliest row per pair, drop the rest. No-op if
	// there are no duplicates (idempotent, safe to run on every startup).
	`DELETE FROM posts a USING posts b
	 WHERE a.is_remote = true AND a.remote_post_id != ''
	   AND b.is_remote = true AND b.remote_post_id != ''
	   AND a.remote_post_id = b.remote_post_id AND a.remote_instance = b.remote_instance
	   AND a.id > b.id`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_posts_remote_unique ON posts(remote_post_id, remote_instance) WHERE is_remote = true AND remote_post_id != ''`,

	// AGORA-115: standard ActivityPub federation for Pages. Each page gets
	// its own actor identity and keypair, independent of any member's
	// personal user actor. Followers/delivery queue are separate tables from
	// ap_followers/ap_delivery_queue (both NOT NULL FKs to users) rather than
	// widening those constraints on a live, populated table.
	`ALTER TABLE pages ADD COLUMN IF NOT EXISTS federation_public_key TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE pages ADD COLUMN IF NOT EXISTS federation_private_key TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE pages ADD COLUMN IF NOT EXISTS activitypub_enabled BOOLEAN NOT NULL DEFAULT true`,

	`CREATE TABLE IF NOT EXISTS page_remote_subscribers (
		id                 UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		page_id            UUID        NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		follower_actor_url TEXT        NOT NULL,
		follower_inbox_url TEXT        NOT NULL,
		created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (page_id, follower_actor_url)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_page_remote_subs_page ON page_remote_subscribers(page_id)`,

	`CREATE TABLE IF NOT EXISTS page_ap_delivery_queue (
		id            UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		actor_page_id UUID        NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		inbox_url     TEXT        NOT NULL,
		activity      JSONB       NOT NULL,
		attempts      INT         NOT NULL DEFAULT 0,
		last_error    TEXT        NOT NULL DEFAULT '',
		next_attempt  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_page_ap_delivery_next ON page_ap_delivery_queue(next_attempt ASC) WHERE attempts < 10`,

	// AGORA-112: page team membership/roles. Referenced extensively by
	// internal/pages/pages.go (ListMembers, InviteMember, AcceptInvite,
	// SetMemberRole, RemoveMember, hasRole) but had no migration anywhere in
	// this file — every one of those handlers has been failing at runtime
	// with a "relation page_members does not exist" error. The page owner
	// itself is tracked via pages.owner_id, not a row here; only invited
	// admin/editor members get a page_members row (accepted=false until the
	// invite is accepted).
	`CREATE TABLE IF NOT EXISTS page_members (
		page_id    UUID        NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		role       VARCHAR(20) NOT NULL CHECK (role IN ('admin', 'editor')),
		accepted   BOOLEAN     NOT NULL DEFAULT false,
		joined_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (page_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_page_members_user ON page_members(user_id)`,

	// AGORA-146: outbound fediverse follows — the reverse of ap_followers
	// ("who follows me"), this is "who I follow" on the fediverse. accepted
	// stays false until the remote instance's Accept arrives (async, unlike
	// ap_followers which only ever records already-confirmed followers).
	`CREATE TABLE IF NOT EXISTS ap_following (
		id                 UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		follower_user_id   UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		followed_actor_url TEXT        NOT NULL,
		followed_inbox_url TEXT        NOT NULL,
		accepted           BOOLEAN     NOT NULL DEFAULT false,
		created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (follower_user_id, followed_actor_url)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_ap_following_actor ON ap_following(followed_actor_url)`,

	// AGORA-146/195: custom-feed filter types surface followed fediverse and
	// (later) Bluesky accounts through the existing custom-feeds engine
	// rather than a new timeline UI — same drop-and-readd pattern AGORA-111
	// used to add include_page/exclude_page. This must stay the *only*
	// DROP+ADD pair for this constraint in the whole migration list: since
	// every statement here replays on every boot (no per-migration tracking
	// table), a second drop-and-narrower-readd pair added later for a new
	// filter type would transiently drop back to this older, narrower CHECK
	// and fail on any row already using the newer type — a bug Agora's own
	// AGORA-195 introduced by adding a second pair instead of widening this
	// one, fixed here.
	// Extend the list in place here going forward.
	`ALTER TABLE custom_feed_filters DROP CONSTRAINT IF EXISTS custom_feed_filters_filter_type_check`,
	`ALTER TABLE custom_feed_filters ADD CONSTRAINT custom_feed_filters_filter_type_check
		CHECK (filter_type IN ('friend_group','community_group','exclude_friend','exclude_group','post_type','include_page','exclude_page','fediverse_account','fediverse_all','atproto_account','atproto_all','exclude_fediverse_account','exclude_atproto_account'))`,

	// AGORA-164: remote-actor stubs (created by upsertRemoteAPUser) never
	// explicitly set profile_private, which defaults to TRUE — every
	// followed fediverse account's stub was created private, so GetPost's
	// non-author access check 403'd its permalink for everyone (the post
	// still rendered fine inside a custom feed, which doesn't check
	// profile_private). upsertRemoteAPUser itself now sets it to false for
	// new/updated stubs; this backfills rows created before that fix.
	`UPDATE users SET profile_private = false WHERE is_remote = true AND ap_actor_url != '' AND profile_private = true`,

	// AGORA-164: per-account opt-out for the fediverse_post notification
	// specifically, distinct from activitypub_enabled (which controls
	// whether YOUR OWN posts federate, not whether you're notified about
	// accounts you follow).
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS fediverse_notifications_enabled BOOLEAN NOT NULL DEFAULT true`,

	// AGORA-166: per-followed-account notification opt-in. Defaults false —
	// following a fediverse account should not, by itself, start notifying
	// you of their posts, mirroring how following a local profile doesn't
	// either. fediverse_notifications_enabled above is still checked too and
	// remains the global kill switch; both must be true for a notification
	// to fire.
	`ALTER TABLE ap_following ADD COLUMN IF NOT EXISTS notify BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-170: records a remote actor's Block of a local user, keyed by
	// inbox URL (not just actor URL) so enqueueAPDelivery — which only ever
	// sees an inbox URL, not the actor behind it — can filter every outbound
	// delivery path (followers broadcast, direct replies, mentions, likes,
	// announces) from one central place, rather than needing a guard at each
	// of its dozen-plus call sites. The fediverse-facing analog of the local
	// blocks table, which only governs local-to-local visibility.
	`CREATE TABLE IF NOT EXISTS ap_blocked_by (
		id                  UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		local_user_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		blocker_actor_url   TEXT        NOT NULL,
		blocker_inbox_url   TEXT        NOT NULL DEFAULT '',
		created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (local_user_id, blocker_actor_url)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_ap_blocked_by_inbox ON ap_blocked_by(local_user_id, blocker_inbox_url)`,

	// ── AT Protocol / Bluesky identity (AGORA-187) ────────────────────────────
	// Separate columns from federation_public_key/federation_private_key —
	// AT Proto signs with secp256k1, not RSA, and the key material has no PEM
	// convention of its own (stored as hex-encoded raw bytes instead).
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_did TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_private_key TEXT NOT NULL DEFAULT ''`,

	// ── AT Protocol repo storage (AGORA-189) ──────────────────────────────────
	// atproto_repo_head is the current signed commit CID (as text) — the
	// entry point for reopening a user's repo/MST across requests, mirroring
	// how a git ref points at a commit rather than the tree contents
	// themselves. atproto_blocks is the content-addressed block store the MST
	// and every record/commit object actually live in; scoped by user_id
	// (rather than a single global cid-keyed table) so an account deletion
	// can drop a user's entire repo with one DELETE, without having to walk
	// the MST to figure out which blocks are reachable from their root.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_repo_head TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS atproto_blocks (
		user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		cid      TEXT NOT NULL,
		data     BYTEA NOT NULL,
		PRIMARY KEY (user_id, cid)
	)`,

	// ── AT Protocol post records (AGORA-190) ──────────────────────────────────
	// Maps an Agora post to the repo record that federates it — the rkey
	// (TID) CreateRecord mints is only ever produced at creation time, so it
	// has to be persisted then or it's unrecoverable later. record_cid is
	// stored alongside for AGORA-199/201's reply/like strong-refs, which
	// need to point at a specific record version, not just "whatever's at
	// this rkey right now."
	`CREATE TABLE IF NOT EXISTS atproto_posts (
		post_id     UUID PRIMARY KEY REFERENCES posts(id) ON DELETE CASCADE,
		user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		rkey        TEXT NOT NULL,
		record_cid  TEXT NOT NULL,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// ── AT Proto firehose (AGORA-191) ─────────────────────────────────────────
	// atproto_repo_rev tracks each repo's last-emitted rev string (distinct
	// from atproto_repo_head, the commit *CID* used to reopen the MST) —
	// firehose commit events carry a "since" field naming the *previous* rev,
	// which nothing else persists. atproto_firehose_events is the durable,
	// replayable event log a subscribeRepos client's cursor reconnects
	// against — stored in Postgres rather than indigo's own disk/Pebble
	// persister options, consistent with the rest of Agora's storage.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_repo_rev TEXT NOT NULL DEFAULT ''`,
	`CREATE SEQUENCE IF NOT EXISTS atproto_firehose_seq`,
	`CREATE TABLE IF NOT EXISTS atproto_firehose_events (
		seq        BIGINT PRIMARY KEY,
		data       BYTEA NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// ── Unified connections (AGORA-182) ───────────────────────────────────────
	// show_in_feed opts a specific fediverse follow into the main feed.
	// Per-follow rather than a global switch, so a few noisy accounts don't
	// force an all-or-nothing choice. Off by default here; AGORA-413 below
	// moved the default to on.
	`ALTER TABLE ap_following ADD COLUMN IF NOT EXISTS show_in_feed BOOLEAN NOT NULL DEFAULT false`,

	// ── AT Proto opt-out toggle (AGORA-193) ───────────────────────────────────
	// Independent pair of flags from activitypub_enabled — a user/instance may
	// want ActivityPub on and AT Proto off or vice versa, different networks
	// with different tradeoffs. Per-account defaults true (opt-out), matching
	// activitypub_enabled's own default; the instance-wide flag defaults off
	// (checked in atprotoEnabled() below, absent-key-means-off) since — unlike
	// AGORA-156's AP toggle, which defaulted on to avoid yanking discoverability
	// out from under instances that already had federation configured — no
	// instance has AT Proto configured yet, so there's nothing to preserve by
	// defaulting it on.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_enabled BOOLEAN NOT NULL DEFAULT true`,

	// ── Native Bluesky following (AGORA-195) ──────────────────────────────────
	// Deliberately not reusing ap_following: an AT Proto follow is an
	// app.bsky.graph.follow record written into the local user's own repo (an
	// outbound repo write), not an inbox-delivered activity requiring an
	// Accept/Reject handshake — no "accepted" boolean, since AT Proto follows
	// are asymmetric and unilateral. rkey/record_cid mirror atproto_posts'
	// shape, needed to delete the right repo record on unfollow. display_name/
	// avatar_url are cached from the resolve-time profile lookup for display —
	// there's no per-DID "cached remote user" row the way fediverse follows
	// get one, since that's populated by inbound Note ingestion, which has no
	// AT Proto equivalent until AGORA-197.
	`CREATE TABLE IF NOT EXISTS at_following (
		id            UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		local_user_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		remote_did    TEXT        NOT NULL,
		remote_handle TEXT        NOT NULL DEFAULT '',
		display_name  TEXT        NOT NULL DEFAULT '',
		avatar_url    TEXT        NOT NULL DEFAULT '',
		rkey          TEXT        NOT NULL DEFAULT '',
		record_cid    TEXT        NOT NULL DEFAULT '',
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (local_user_id, remote_did)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_at_following_user ON at_following(local_user_id)`,

	// AGORA-313: the inbound counterpart to at_following, and the AT Proto
	// counterpart to ap_followers. It exists because nothing tells us about a
	// Bluesky follow: the follow is a record in the *follower's* own repo,
	// never delivered here (see the AGORA-249 note in internal/atproto/
	// follow.go), so the only way to notice one is to poll getFollowers and
	// diff it against what we saw last time. That makes this table the memory
	// the diff needs, not a cache we could rebuild on demand.
	`CREATE TABLE IF NOT EXISTS at_followers (
		id            UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		local_user_id UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		follower_did  TEXT        NOT NULL,
		first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (local_user_id, follower_did)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_at_followers_user ON at_followers(local_user_id)`,

	// AGORA-313: set once the first getFollowers walk for this account has
	// been persisted. The first walk is a silent fill, since every follower it
	// finds predates the feature and notifying for those would mean a
	// notification per existing follower on the first boot after deploy. This
	// is a per-user flag rather than an "is at_followers empty for them" test
	// because those differ for an account with no followers at all: the empty
	// test would swallow that account's genuine first follower forever.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_followers_seeded BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-348: when pollFollowersFor last completed a getFollowers walk for
	// this account, successful or not — at_followers is only ever as current
	// as this timestamp, since AT Proto never delivers a follow to us the way
	// ap_followers gets pushed to. Lets the followers list distinguish "no
	// followers yet" from "not synced yet" rather than rendering both as an
	// empty list.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_followers_synced_at TIMESTAMPTZ`,

	// atproto_account/atproto_all custom-feed filter types (analogous to
	// fediverse_account/fediverse_all, AGORA-146) were added to the single
	// authoritative filter_type CHECK constraint above (search
	// custom_feed_filters_filter_type_check) rather than a new drop-and-readd
	// pair here — see that statement's own comment for why a second pair
	// would be a latent bug, not just redundant.

	// ── Bluesky post ingestion (AGORA-197) ────────────────────────────────────
	// Cached local stub for a followed Bluesky account, mirroring
	// ap_actor_url's shape/index — keyed by DID (stable) rather than handle
	// (which can change), same reasoning ap_actor_url uses actor URL over a
	// display name.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_remote_did TEXT NOT NULL DEFAULT ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_atproto_remote_did ON users(atproto_remote_did) WHERE atproto_remote_did != ''`,

	// AGORA-198: notify on a followed Bluesky account's new posts, mirroring
	// fediverse_notifications_enabled (global kill switch) and
	// ap_following.notify (AGORA-166's per-follow opt-in, default false since
	// following alone shouldn't start notifying you).
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS atproto_notifications_enabled BOOLEAN NOT NULL DEFAULT true`,
	`ALTER TABLE at_following ADD COLUMN IF NOT EXISTS notify BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-199: a Bluesky reply strong-ref needs both a URI and a CID —
	// remote_post_id already carries the URI (shared with fediverse's own
	// remote_post_id convention), but AP has no CID equivalent, so this
	// column is AT-Proto-specific rather than folded into the existing one.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS remote_post_cid TEXT NOT NULL DEFAULT ''`,

	// AGORA-201: tracks outbound app.bsky.feed.like/repost records this
	// instance wrote into a local user's own repo, keyed by the target post
	// (not a separate row id) since a user can only like/repost a given post
	// once — needed to find the record's rkey again on unlike/unrepost,
	// mirroring atproto_posts' role for app.bsky.feed.post records.
	`CREATE TABLE IF NOT EXISTS atproto_reactions (
		post_id    UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind       VARCHAR(10) NOT NULL CHECK (kind IN ('like','repost')),
		rkey       TEXT        NOT NULL,
		record_cid TEXT        NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (post_id, user_id, kind)
	)`,

	// AGORA-205: DID-scoped block list — AT Proto identity is DID-first (a
	// specific account), distinct from instance_bans' domain scope, which
	// this epic reuses as-is for the PDS-host scope (a domain is still
	// meaningful at the transport layer even though AT Proto identity isn't
	// domain-first the way a fediverse actor's is).
	`CREATE TABLE IF NOT EXISTS blocked_dids (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		did        TEXT        NOT NULL UNIQUE,
		reason     TEXT        NOT NULL DEFAULT '',
		notes      TEXT        NOT NULL DEFAULT '',
		blocked_by UUID        REFERENCES users(id) ON DELETE SET NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// AGORA-210: an inbound Mastodon/AP poll (a "Question" object) reports
	// its own vote tallies per option (oneOf/anyOf[].replies.totalItems) —
	// nobody local necessarily voted, so there's no poll_votes row to COUNT
	// the way a local poll's vote count is computed. remote_votes caches
	// that source-of-truth count directly; always 0 for a locally-created
	// poll, added to the local COUNT(poll_votes) when rendering (a remote
	// poll is read-only from Agora today, so that sum is just remote_votes
	// in practice, but the addition keeps the query correct either way).
	`ALTER TABLE poll_options ADD COLUMN IF NOT EXISTS remote_votes INT NOT NULL DEFAULT 0`,

	// AGORA-220: a relay is a third-party server the instance actor (AGORA-219)
	// Follows to receive its firehose — the same Follow/Accept/Reject/Undo
	// handshake shape as ap_following, but scoped to the whole instance rather
	// than any one user, so there's no follower_user_id-equivalent column.
	// actor_url is resolved (and cached) lazily on first successful profile
	// fetch — only inbox_url is known/needed to send the initial Follow.
	`CREATE TABLE IF NOT EXISTS relays (
		id         UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		inbox_url  TEXT        NOT NULL UNIQUE,
		actor_url  TEXT        NOT NULL DEFAULT '',
		status     VARCHAR(20) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','enabled','rejected','disabled')),
		added_by   UUID        REFERENCES users(id) ON DELETE SET NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// The instance actor's own outbound delivery queue, mirroring
	// ap_delivery_queue/page_ap_delivery_queue's shape — no actor_user_id/
	// actor_page_id-equivalent column since there's only ever one instance
	// actor to sign as.
	`CREATE TABLE IF NOT EXISTS instance_ap_delivery_queue (
		id           UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		inbox_url    TEXT        NOT NULL,
		activity     JSONB       NOT NULL,
		attempts     INT         NOT NULL DEFAULT 0,
		last_error   TEXT        NOT NULL DEFAULT '',
		next_attempt TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS idx_instance_ap_delivery_next ON instance_ap_delivery_queue(next_attempt ASC) WHERE attempts < 10`,

	// AGORA-213: a hashtag is a first-class queryable concept, not a content
	// substring — one row per (post, tag), tag always lowercased so lookup
	// is a plain equality match rather than a case-insensitive scan.
	// Extracted at creation/edit time for local posts, or from the source
	// Note "tag" array / AT Proto "facets" data directly at ingestion time
	// for remote posts — never re-derived from rendered HTML, which would
	// lose or corrupt tags a renderer reformatted.
	`CREATE TABLE IF NOT EXISTS post_hashtags (
		post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		tag     TEXT NOT NULL,
		PRIMARY KEY (post_id, tag)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_hashtags_tag ON post_hashtags(tag)`,

	// AGORA-236: show_in_feed for a native Bluesky follow, mirroring
	// ap_following.show_in_feed (AGORA-182), including AGORA-413 moving the
	// default to on.
	`ALTER TABLE at_following ADD COLUMN IF NOT EXISTS show_in_feed BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-255: FEP-044f quote-post approval. A Mastodon (or other
	// FEP-044f-aware) server sends a QuoteRequest to a post's author's inbox
	// before it'll let its own user's quote of that post render anywhere;
	// the author's server has to answer with an Accept whose "result" is a
	// dereferenceable QuoteAuthorization URL. This table is that
	// dereferenceable record — one row per (post, quoting post), so a
	// redelivered QuoteRequest just re-resolves the same authorization
	// (unique constraint) instead of minting a new URL every retry, and
	// other servers re-fetching the URL later to re-verify the stamp always
	// see the same content.
	`CREATE TABLE IF NOT EXISTS quote_authorizations (
		id                 UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		post_id            UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		quoting_actor_url  TEXT        NOT NULL,
		quoting_object_url TEXT        NOT NULL,
		created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (post_id, quoting_object_url)
	)`,

	// AGORA-258: Mastodon custom emoji — a remote actor's display_name/bio (or
	// a post/comment's content) can reference a shortcode like ":stl_blues:"
	// that only resolves to an image via a separate "tag" array on the same
	// AP object (entries with type "Emoji", carrying the shortcode and an
	// icon URL). The shortcode text itself is already stored as-is in
	// display_name/bio/content; this column is just the resolved
	// shortcode->image-URL map alongside it, so a renderer can substitute
	// inline images without needing a second network fetch. Bluesky has no
	// equivalent protocol concept, so this is fediverse-only in practice —
	// always '{}' for a native Bluesky stub/post.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS emojis JSONB NOT NULL DEFAULT '{}'`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS emojis JSONB NOT NULL DEFAULT '{}'`,

	// AGORA-270: created_at was overloaded to mean "when this row was
	// inserted", for every post, local or remote — for an ingested
	// Bluesky/Fediverse post that meant the feed displayed and sorted by
	// when Agora happened to poll/receive it, not when the post was
	// actually published on the origin network. published_at is the real
	// origin timestamp (record.createdAt / Note.published) for a remote
	// post, and mirrors created_at for a locally-authored one. Backfilled
	// to the existing created_at for every already-stored row — correct
	// for local posts, best-effort/unchanged for already-ingested remote
	// ones, since the real origin time was never captured before now.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS published_at TIMESTAMPTZ`,
	`UPDATE posts SET published_at = created_at WHERE published_at IS NULL`,
	`ALTER TABLE posts ALTER COLUMN published_at SET DEFAULT NOW()`,
	`ALTER TABLE posts ALTER COLUMN published_at SET NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_posts_published ON posts(published_at DESC)`,

	// AGORA-438: every feed counts a post's reposts and checks whether the viewer
	// reposted it with `repost_of_id = p.id`, once per post shown, and nothing
	// indexed that column, so each count scanned the whole posts table. Only
	// reposts are indexed, which is a small fraction of posts.
	`CREATE INDEX IF NOT EXISTS idx_posts_repost_of ON posts(repost_of_id) WHERE repost_of_id IS NOT NULL`,

	// AGORA-438: the Reels feed. Placed here because it needs published_at.
	// Keeps "newest videos first" fast on an instance with many posts: only
	// the (small) video subset is indexed.
	`CREATE INDEX IF NOT EXISTS idx_posts_video_published ON posts (published_at DESC, id DESC)
	   WHERE video_url <> '' AND parent_id IS NULL AND deleted_at IS NULL`,

	// AGORA-281: a user's claim on their own domain as a handle alias. The
	// protocol column is what makes this table shared rather than AT-Proto-
	// specific: AGORA-278 only ever writes 'atproto' rows, but the fediverse
	// custom-domain epic (AGORA-279) verifies domain ownership the same way
	// and differs only in what it does with a verified domain, so it lands as
	// a second protocol value here rather than a parallel table.
	//
	// verification_status and approval_status are deliberately separate axes,
	// not one lifecycle column: DNS proves the user controls the domain,
	// approval is the instance's policy decision about whether to honor it
	// (AGORA-285), and either can change without the other. A handle only
	// goes live when both say yes — see liveCustomDomain in internal/domains.
	`CREATE TABLE IF NOT EXISTS custom_domains (
		id                  UUID        PRIMARY KEY DEFAULT uuid_generate_v4(),
		user_id             UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		domain              TEXT        NOT NULL,
		protocol            VARCHAR(20) NOT NULL DEFAULT 'atproto'
		                      CHECK (protocol IN ('atproto','activitypub')),
		verification_method VARCHAR(20) NOT NULL DEFAULT ''
		                      CHECK (verification_method IN ('','dns','well-known')),
		verification_status VARCHAR(20) NOT NULL DEFAULT 'pending'
		                      CHECK (verification_status IN ('pending','verified','failed')),
		approval_status     VARCHAR(20) NOT NULL DEFAULT 'pending'
		                      CHECK (approval_status IN ('pending','approved','rejected')),
		last_error          TEXT        NOT NULL DEFAULT '',
		rejection_reason    TEXT        NOT NULL DEFAULT '',
		reviewed_by         UUID        REFERENCES users(id) ON DELETE SET NULL,
		verified_at         TIMESTAMPTZ,
		last_checked_at     TIMESTAMPTZ,
		reviewed_at         TIMESTAMPTZ,
		created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	// AGORA-290: one live claimant per domain. Rejected rows are excluded so an
	// admin's rejection doesn't permanently burn the domain for everybody —
	// the row sticks around only so the rejected user can still see why.
	// Claim-jumping an *unverified* row is handled in ClaimDomain (stale
	// claims are reclaimable), not here; this index is the hard backstop that
	// keeps two accounts from ever holding the same live handle.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_custom_domains_domain
		ON custom_domains(domain, protocol) WHERE approval_status <> 'rejected'`,
	// One row per user per protocol, full stop — an AT Proto DID has exactly
	// one handle, so a second claim would only raise the question of which of
	// them is the handle. Claiming a new domain replaces the row rather than
	// adding to it (see ClaimDomain), which also means a rejected claim can't
	// accumulate as clutter the user can never clear.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_custom_domains_user
		ON custom_domains(user_id, protocol)`,
	// Drives both the admin approval queue (AGORA-286) and the periodic
	// re-verification sweep (AGORA-289), which scan by status, not by user.
	`CREATE INDEX IF NOT EXISTS idx_custom_domains_status
		ON custom_domains(verification_status, approval_status)`,

	// AGORA-303: pinned feeds drive the feed picker. Only pinned feeds get a
	// pill; the rest live in the picker's overflow menu. position orders the
	// pinned set and is meaningless for unpinned rows.
	`ALTER TABLE custom_feeds ADD COLUMN IF NOT EXISTS pinned   BOOLEAN NOT NULL DEFAULT false`,
	`ALTER TABLE custom_feeds ADD COLUMN IF NOT EXISTS position INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_custom_feeds_pinned ON custom_feeds(owner_id, pinned, position)`,

	// One-shot data backfills, which this migration list cannot otherwise
	// express: it re-runs every statement on every startup, so any backfill
	// whose WHERE clause can become true again will silently undo the user's
	// later edits. A named marker row is the guard. Backfills stay as two
	// statements (do the work, then claim the name) so that a crash between
	// them just repeats an idempotent update rather than skipping it.
	`CREATE TABLE IF NOT EXISTS schema_backfills (
		name       TEXT        PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// AGORA-303: existing users predate pinning and would otherwise land on a
	// picker showing only Home with every feed buried in the overflow menu, so
	// pin their 3 oldest feeds. Oldest-first because the pre-AGORA-303 picker
	// listed newest-first, which means the feeds a user has lived with longest
	// are the ones that kept getting pushed rightward off the row.
	//
	// Guarded rather than idempotent-by-nature: "user has no pinned feeds" goes
	// true again the moment someone unpins everything, and re-pinning on the
	// next restart would read as the picker undoing their choice.
	`UPDATE custom_feeds cf
		SET pinned   = true,
		    position = r.rn - 1
		FROM (
			SELECT id, ROW_NUMBER() OVER (PARTITION BY owner_id ORDER BY created_at ASC) AS rn
			  FROM custom_feeds
		) r
		WHERE cf.id = r.id
		  AND r.rn <= 3
		  AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'agora_303_pin_oldest_feeds')`,
	`INSERT INTO schema_backfills (name) VALUES ('agora_303_pin_oldest_feeds')
		ON CONFLICT (name) DO NOTHING`,

	// AGORA-305: DM reactions predate the shared reaction set and stored the
	// raw glyph, while post reactions have always stored a type name. Fold DMs
	// onto the type names so both surfaces read from one source of truth and a
	// future emoji change applies retroactively here too, instead of leaving
	// historical DM reactions frozen at whatever glyph was current when they
	// were sent. The six glyphs the picker ever offered map one-to-one, so
	// nothing is lost. The heart is matched both with and without its
	// variation selector, since only the composed form was ever sent but the
	// bare codepoint is indistinguishable to a reader.
	`UPDATE message_reactions
		SET reaction = CASE reaction
			WHEN '❤️' THEN 'love'
			WHEN '❤'  THEN 'love'
			WHEN '😂' THEN 'laugh'
			WHEN '😮' THEN 'wow'
			WHEN '😢' THEN 'sad'
			WHEN '👍' THEN 'like'
			WHEN '👎' THEN 'dislike'
		END
		WHERE reaction IN ('❤️','❤','😂','😮','😢','👍','👎')`,

	// The react endpoint accepted any non-empty string before AGORA-305 added
	// validation, so a crafted request could have stored a value the picker
	// never offered. Those rows would block the constraint below and cannot
	// render as anything meaningful now, so they're dropped rather than left to
	// fail startup. Real reactions are covered by the remap above.
	`DELETE FROM message_reactions
		WHERE reaction NOT IN ('like','love','laugh','wow','care','thankful','pride','sad','angry','dislike')`,
	`ALTER TABLE message_reactions DROP CONSTRAINT IF EXISTS message_reactions_reaction_check`,
	`ALTER TABLE message_reactions ADD CONSTRAINT message_reactions_reaction_check
		CHECK (reaction IN ('like','love','laugh','wow','care','thankful','pride','sad','angry','dislike'))`,

	// AGORA-306: the remote actor's own "manuallyApprovesFollowers" (Mastodon's
	// "require follow requests" — a locked account). ap_following.accepted
	// already records the outcome of a follow, but never the cause, so a follow
	// waiting on a human's approval was indistinguishable from one whose Accept
	// was merely slow or whose delivery failed outright.
	//
	// Defaults false so an actor document that omits the field, and every stub
	// cached before this column existed, reads as unlocked rather than
	// spuriously locked; upsertRemoteAPUser corrects each row on its next
	// actor fetch, which is why there's no backfill statement here.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS manually_approves_followers BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-317: the same defect AGORA-164 fixed for ActivityPub stubs (783),
	// on the legacy Agora-to-Agora protocol's own stub path. profile_private
	// defaults to TRUE, getOrCreateRemoteUser never set it, so every account
	// cached from a federated Agora instance was created private: filtered
	// out of PublicFeed and 403ing on its own permalink, which meant nothing
	// ingested over that protocol was ever visible. getOrCreateRemoteUser now
	// sets it explicitly; this repairs the rows created before that.
	//
	// Scoped on remote_user_id rather than remote_instance: all three remote
	// sources populate remote_instance, but only the legacy path writes
	// remote_user_id, so this cannot reach an ActivityPub stub (ap_actor_url)
	// or a Bluesky one (atproto_remote_did), both of which already set
	// profile_private themselves. Unguarded, like 783: once the insert above
	// sets the column, no code path turns a remote stub private again, so the
	// WHERE clause cannot become true a second time and there is nothing for
	// a schema_backfills marker to protect.
	`UPDATE users SET profile_private = false
		WHERE is_remote = true AND profile_private = true
		  AND remote_user_id != '' AND ap_actor_url = '' AND atproto_remote_did = ''`,

	// AGORA-331: the legacy profile_update broadcast sent avatar_url straight
	// from the origin's database, where an upload is a relative /uploads/...
	// path (media.SaveUpload). The receiving instance stored that verbatim and
	// its frontend then requested it from its own domain, so a federated
	// friend's avatar broke the moment they next edited their profile. The
	// broadcast is gone (AGORA-327) and both the inbound handler and the stub
	// refresh now absolutize, but rows corrupted before that need repairing.
	//
	// Rebuilt from remote_instance, which is the domain the path belongs to.
	// Scoped to legacy stubs (remote_user_id set), the only ones that path
	// could reach: an ActivityPub or Bluesky stub always stored an absolute URL
	// and must not be touched.
	//
	// Unguarded and idempotent by nature: once a value starts with http it no
	// longer matches, and nothing writes a relative avatar to a remote stub any
	// more, so the predicate cannot become true again.
	//
	// AGORA-382: except a local copy from the remote media cache (AGORA-380),
	// which is relative on purpose and lives on this instance, not the remote
	// one. The remote_user_id scoping above never kept ActivityPub stubs out
	// either (upsertRemoteAPUser sets it too), so without this exclusion every
	// restart pointed every cached avatar at the remote server.
	`UPDATE users SET avatar_url = 'https://' || remote_instance || '/' || LTRIM(avatar_url, '/')
		WHERE is_remote = true
		  AND remote_user_id != '' AND remote_instance != ''
		  AND avatar_url != '' AND avatar_url NOT LIKE 'http%'
		  AND avatar_url NOT LIKE '/uploads/remote/%'`,

	// AGORA-336: an accepted friendship with a remote Agora user implies a
	// follow of them (ADR-002), because that is what makes their posts flow.
	// AGORA-329 sent the Follow activity but never wrote the local
	// ap_following row, so the remote instance delivered posts that
	// ingestFollowedPost then dropped for want of an accepted follow. The send
	// path now records it; friendships accepted before that need repairing, or
	// they stay permanently silent.
	//
	// accepted = true because the friendship itself is the evidence: both sides
	// agreed, which is a stronger signal than the Accept this row would
	// otherwise be waiting on and which is never coming a second time.
	//
	// The inbox is derived rather than fetched. Agora advertises a single
	// shared /federation/inbox on every actor document, so for a peer known to
	// be Agora (ap_actor_url set, which only the AP path writes) it is
	// deterministic and needs no network round trip during a migration.
	//
	// Guarded: "friends but not following" goes true again the moment someone
	// deliberately unfollows a friend, and re-adding it on the next restart
	// would read as the instance overriding their choice.
	`INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted)
		SELECT l.id, r.ap_actor_url, 'https://' || r.remote_instance || '/federation/inbox', true
		  FROM friendships f
		  JOIN users l ON l.id = f.requester_id AND l.is_remote = false
		  JOIN users r ON r.id = f.addressee_id AND r.is_remote = true
		 WHERE f.status = 'accepted'
		   AND COALESCE(r.ap_actor_url,'') != '' AND COALESCE(r.remote_instance,'') != ''
		   AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'agora_336_friendship_following')
		ON CONFLICT (follower_user_id, followed_actor_url) DO NOTHING`,
	`INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted)
		SELECT l.id, r.ap_actor_url, 'https://' || r.remote_instance || '/federation/inbox', true
		  FROM friendships f
		  JOIN users l ON l.id = f.addressee_id AND l.is_remote = false
		  JOIN users r ON r.id = f.requester_id AND r.is_remote = true
		 WHERE f.status = 'accepted'
		   AND COALESCE(r.ap_actor_url,'') != '' AND COALESCE(r.remote_instance,'') != ''
		   AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'agora_336_friendship_following')
		ON CONFLICT (follower_user_id, followed_actor_url) DO NOTHING`,
	`INSERT INTO schema_backfills (name) VALUES ('agora_336_friendship_following')
		ON CONFLICT (name) DO NOTHING`,

	// AGORA-342: who an inbound limited-audience post was addressed to.
	//
	// A friends-only post needs no such record, because the audience is
	// derivable at both ends from a friendship both ends already hold
	// (AGORA-337). A friend-list post is not: the list is the author's own
	// private categorization, and ADR-002 keeps its membership off the wire, so
	// the receiving instance is told only that it was addressed and to whom on
	// its own side. That per-recipient fact has nowhere else to live.
	//
	// Deliberately not a friend_groups reference. The receiving instance has no
	// row for somebody else's "Close Friends" and must never invent one; all it
	// knows, and all it needs, is which of its users may see this post.
	`CREATE TABLE IF NOT EXISTS post_audience (
		post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		PRIMARY KEY (post_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_audience_user ON post_audience(user_id)`,

	// AGORA-321: how a peering started. Two unrelated events wrote
	// federated_instances rows that were then indistinguishable: an admin
	// deliberately adding a peer (AddInstance), and an unknown instance being
	// registered as a side effect of fetching its key to verify an inbound
	// activity (getRemotePublicKey). An admin had no way to answer "who has
	// federated with us", which is the question this column exists for.
	//
	// 'unknown' rather than a guess for pre-existing rows: direction cannot be
	// reconstructed after the fact, and the backfill below only claims the
	// ones the audit log can actually prove.
	`ALTER TABLE federated_instances ADD COLUMN IF NOT EXISTS direction VARCHAR(10) NOT NULL DEFAULT 'unknown'`,
	`ALTER TABLE federated_instances DROP CONSTRAINT IF EXISTS federated_instances_direction_check`,
	`ALTER TABLE federated_instances ADD CONSTRAINT federated_instances_direction_check
		CHECK (direction IN ('outbound','inbound','mutual','unknown'))`,

	// AddInstance writes an audit_log row per add (target_type = 'instance',
	// target_id = the domain), so a row with a matching entry was added from
	// this side. Everything else stays 'unknown' rather than being assumed
	// inbound. An audit log that has been trimmed would otherwise turn every
	// old outbound peering into a false "they connected to you".
	//
	// Guarded: an admin may legitimately correct a direction later, and this
	// list replays on every boot, so an unguarded version would keep
	// overwriting their edit.
	`UPDATE federated_instances fi
		SET direction = 'outbound'
		WHERE fi.direction = 'unknown'
		  AND EXISTS (
		    SELECT 1 FROM audit_log al
		     WHERE al.action = 'add_instance' AND al.target_id = fi.domain
		  )
		  AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'agora_321_instance_direction')`,
	`INSERT INTO schema_backfills (name) VALUES ('agora_321_instance_direction')
		ON CONFLICT (name) DO NOTHING`,

	// ── AGORA-330: the legacy Agora-to-Agora transport is gone ──────────────
	//
	// Nothing signs, verifies, queues or dispatches one of its activities any
	// more, so the storage it needed goes with it rather than sitting around as
	// a thing a future reader has to work out the status of.
	//
	// The instance-wide Ed25519 keypair goes first and deliberately. A signing
	// key that nothing signs with is worse than dead weight: it is a credential
	// with no owner, and AGORA-143 already had to specially exclude it from the
	// admin settings API to keep it from being read back over HTTP. Deleting it
	// is the point of this step, not tidying afterwards.
	//
	// Note this is instance_settings, not the users/pages columns of the same
	// name. Those hold the per-actor RSA keys that ActivityPub's HTTP Signatures
	// sign with, which are load-bearing and stay.
	`DELETE FROM instance_settings WHERE key IN ('federation_public_key', 'federation_private_key')`,

	// Anything still queued here was undeliverable regardless: the receiving end
	// of this protocol no longer exists on either instance.
	`DROP TABLE IF EXISTS federation_queue`,

	// federated_instances.public_key held the peer's key for the same protocol
	// and is no longer written. The column stays, blanked: dropping a column
	// from a live table earns nothing here, and an empty value says "not used"
	// as clearly as a missing column would.
	`UPDATE federated_instances SET public_key = '' WHERE public_key != ''`,

	// ── AGORA-346: one person, one row ─────────────────────────────────────
	//
	// The old protocol cached a remote person keyed on
	// (remote_user_id, remote_instance) with no ap_actor_url. ActivityPub caches
	// the same person keyed on ap_actor_url with no remote_user_id. Meet
	// somebody both ways and there are two rows for one human, with the
	// friendship on one and the posts on the other.
	//
	// AGORA-329 added the bridges that make that survivable and
	// adoptActorURLForLegacyStub repairs a stub in place, but it declines when a
	// twin already holds the actor URL, because the partial unique index on
	// ap_actor_url would refuse it. That decline is where a duplicate becomes
	// permanent, and merging is the only thing that resolves it.
	//
	// The merge lives in the database rather than in Go because it has to
	// enumerate every foreign key pointing at users(id), and reading that from
	// information_schema is the only version that cannot fall behind the schema.
	// A hand-written list would be wrong the first time a table is added, and
	// wrong in the worst way: posts.author_id is ON DELETE CASCADE, so a missed
	// table means deleting the loser destroys somebody's posts.
	`CREATE OR REPLACE FUNCTION agora_merge_duplicate_identity(loser UUID, winner UUID)
	 RETURNS TEXT LANGUAGE plpgsql AS $fn$
	 DECLARE
	   fk       RECORD;
	   row_ref  RECORD;
	   leftover BIGINT;
	   remaining BIGINT := 0;
	 BEGIN
	   IF loser IS NULL OR winner IS NULL OR loser = winner THEN
	     RETURN 'skipped: not a pair';
	   END IF;

	   -- Repoint every reference, one row at a time. Per-row rather than a bulk
	   -- UPDATE so a unique collision (both rows are friends with the same local
	   -- user, both reacted to the same post) can be resolved precisely: the
	   -- winner already holds the equivalent row, so the loser's copy is the
	   -- redundant one and only that copy is dropped. A bulk UPDATE would fail
	   -- the whole table and a bulk fallback would drop rows that never
	   -- collided.
	   FOR fk IN
	     SELECT tc.table_name AS tbl, kcu.column_name AS col
	       FROM information_schema.table_constraints tc
	       JOIN information_schema.key_column_usage kcu
	         ON kcu.constraint_name = tc.constraint_name
	       JOIN information_schema.constraint_column_usage ccu
	         ON ccu.constraint_name = tc.constraint_name
	      WHERE tc.constraint_type = 'FOREIGN KEY'
	        AND ccu.table_name = 'users' AND ccu.column_name = 'id'
	        AND tc.table_schema = current_schema()
	   LOOP
	     FOR row_ref IN EXECUTE format('SELECT ctid FROM %I WHERE %I = $1', fk.tbl, fk.col) USING loser
	     LOOP
	       BEGIN
	         EXECUTE format('UPDATE %I SET %I = $1 WHERE ctid = $2', fk.tbl, fk.col) USING winner, row_ref.ctid;
	       EXCEPTION
	         WHEN unique_violation OR check_violation THEN
	           EXECUTE format('DELETE FROM %I WHERE ctid = $1', fk.tbl) USING row_ref.ctid;
	       END;
	     END LOOP;
	   END LOOP;

	   -- Carry the legacy key across so the historical identity still resolves,
	   -- and so remoteUserIDForActor's second lookup keeps working.
	   UPDATE users w
	      SET remote_user_id  = COALESCE(NULLIF(w.remote_user_id, ''),  l.remote_user_id),
	          remote_instance = COALESCE(NULLIF(w.remote_instance, ''), l.remote_instance)
	     FROM users l
	    WHERE w.id = winner AND l.id = loser;

	   -- Only delete once the row provably has nothing left. The enumeration
	   -- above is complete by construction, so this should always hold; it is
	   -- checked anyway because the cost of being wrong is somebody's posts.
	   FOR fk IN
	     SELECT tc.table_name AS tbl, kcu.column_name AS col
	       FROM information_schema.table_constraints tc
	       JOIN information_schema.key_column_usage kcu
	         ON kcu.constraint_name = tc.constraint_name
	       JOIN information_schema.constraint_column_usage ccu
	         ON ccu.constraint_name = tc.constraint_name
	      WHERE tc.constraint_type = 'FOREIGN KEY'
	        AND ccu.table_name = 'users' AND ccu.column_name = 'id'
	        AND tc.table_schema = current_schema()
	   LOOP
	     EXECUTE format('SELECT COUNT(*) FROM %I WHERE %I = $1', fk.tbl, fk.col) INTO leftover USING loser;
	     remaining := remaining + leftover;
	   END LOOP;

	   IF remaining > 0 THEN
	     -- Neutered rather than deleted: blanking both keys stops it resolving
	     -- by either identity, so it cannot claim traffic meant for the winner,
	     -- and whatever is still attached is preserved for a human to look at.
	     UPDATE users SET ap_actor_url = '', remote_user_id = '' WHERE id = loser;
	     RETURN 'neutered: ' || remaining || ' reference(s) could not be moved';
	   END IF;

	   DELETE FROM users WHERE id = loser;
	   RETURN 'merged';
	 END;
	 $fn$`,

	// The one-shot pass over pairs that already exist. A twin is findable
	// because the derivation is deterministic: a stub for handle h on instance i
	// is the same person as the actor at https://i/federation/users/h, which is
	// exactly what remoteAgoraActorURL computes.
	//
	// Guarded, and a no-op on an instance that never ran the old protocol, which
	// is most of them.
	`DO $do$
	 DECLARE pair RECORD; n INT := 0;
	 BEGIN
	   IF EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'agora_346_identity_merge') THEN
	     RETURN;
	   END IF;
	   FOR pair IN
	     SELECT l.id AS loser, a.id AS winner
	       FROM users l
	       JOIN users a
	         ON a.ap_actor_url = 'https://' || l.remote_instance || '/federation/users/' || l.remote_user_id
	      WHERE l.is_remote = true
	        AND COALESCE(l.remote_user_id, '')  != ''
	        AND COALESCE(l.remote_instance, '') != ''
	        AND COALESCE(l.ap_actor_url, '')     = ''
	        AND a.id != l.id
	   LOOP
	     PERFORM agora_merge_duplicate_identity(pair.loser, pair.winner);
	     n := n + 1;
	   END LOOP;
	   IF n > 0 THEN
	     RAISE NOTICE 'agora-346: merged % duplicate identity row(s)', n;
	   END IF;
	 END
	 $do$`,
	`INSERT INTO schema_backfills (name) VALUES ('agora_346_identity_merge')
		ON CONFLICT (name) DO NOTHING`,

	// ── AGORA-323: direct messages across instances ────────────────────────
	//
	// A federated message needs an identity of its own. remote_message_id is
	// the sender's own object id, which is what an edit, a delete or a
	// redelivery arrives quoting, and the only thing that can tie those back to
	// the row here. Unique so a redelivered message is dropped rather than
	// duplicated: peers retry, and a conversation is the worst place to see a
	// message twice.
	`ALTER TABLE messages ADD COLUMN IF NOT EXISTS remote_message_id TEXT NOT NULL DEFAULT ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_remote_id
		ON messages(remote_message_id) WHERE remote_message_id != ''`,

	// ── AGORA-322: peer timeline exchange ──────────────────────────────────
	//
	// Two independent directions, which is why they are two columns rather than
	// one status. An admin here turning a peer's timeline on says nothing about
	// whether that peer wants ours, and conflating them would have made one
	// instance's decision silently change the other's outbound volume.
	//
	// On federated_instances rather than a table of their own, so peering stays
	// in one place: direction (AGORA-321), disconnect (AGORA-320) and blocking
	// already live here, and disconnecting a peer should stop the exchange
	// without a second row having to be found and cleaned up.
	//
	// Both default false, including for peers that already exist. Turning this
	// on changes what every local user sees in Explore, so it is not something
	// an upgrade should decide on an admin's behalf.
	`ALTER TABLE federated_instances ADD COLUMN IF NOT EXISTS timeline_exchange BOOLEAN NOT NULL DEFAULT false`,
	`ALTER TABLE federated_instances ADD COLUMN IF NOT EXISTS carries_our_timeline BOOLEAN NOT NULL DEFAULT false`,

	// ── AGORA-299: the Bluesky thread root, captured at ingest ──────────────
	//
	// Every inbound Bluesky post is stored flat, with parent_id NULL, whatever
	// its real position in a thread. rootPostIDFor then walks parent_id upward
	// and concludes the post is its own root, so a local reply federates with
	// reply.root naming the ingested post rather than the true thread root, and
	// Bluesky clients thread on root. The reply renders as a detached
	// mini-thread instead of appearing in the conversation, silently: the
	// record is written and committed, and nothing on this side looks wrong.
	//
	// The record already carries what is needed. bsky.FeedPost.Reply.Root is a
	// strong ref (uri + cid) present on any ingested post that was itself a
	// reply, so it is captured at ingest rather than derived later, with no
	// extra AppView call.
	//
	// Empty for a genuinely top-level post, which is what tells the delivery
	// side to fall back to the local walk rather than guess.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS bsky_root_uri TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS bsky_root_cid TEXT NOT NULL DEFAULT ''`,

	// ── AGORA-309: hide a single post from your own timeline ────────────────
	//
	// A client-of-one visibility record, shaped after blocks. Sometimes one
	// specific post is unwanted without the author being unwanted, and until
	// now the only ways to say so were unfollow, block or report, all three of
	// which are about the person.
	//
	// Server-side rather than local, so it holds across web, mobile and a
	// re-login. Cascades on both sides: deleting the post or the user leaves
	// nothing behind.
	`CREATE TABLE IF NOT EXISTS hidden_posts (
		user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id    UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_hidden_posts_post ON hidden_posts(post_id)`,

	// AGORA-354: cache a remote actor's HTTP-Signature public key instead of
	// re-fetching it (a live, signed HTTP GET) on every single inbound
	// federated request. Keyed by actor URL rather than folded into `users`
	// because a signer doesn't necessarily have a local stub row yet (e.g. a
	// Like from an account nobody here follows) — decoupling the cache from
	// that upsert lifecycle means it works for every signer, not just ones
	// we've already ingested. fetched_at drives the TTL check in
	// fetchActorPublicKeySigned; a signature that fails to verify against a
	// cached key triggers one live re-fetch before failing, so key rotation
	// on the remote side doesn't get stuck on a stale cache entry.
	`CREATE TABLE IF NOT EXISTS remote_actor_keys (
		actor_url      TEXT        PRIMARY KEY,
		public_key_pem TEXT        NOT NULL,
		fetched_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// AGORA-353: a row that exhausts maxDeliveryAttempts used to just sit
	// excluded from the drain query's own `attempts < 10` filter forever —
	// abandoned but with nothing distinguishing it from "still pending" to
	// anyone querying the table. dead_at makes that state explicit and
	// queryable (`WHERE dead_at IS NOT NULL`) instead of implicit in an
	// attempts count nobody thought to check.
	`ALTER TABLE ap_delivery_queue ADD COLUMN IF NOT EXISTS dead_at TIMESTAMPTZ`,
	`ALTER TABLE page_ap_delivery_queue ADD COLUMN IF NOT EXISTS dead_at TIMESTAMPTZ`,
	`ALTER TABLE instance_ap_delivery_queue ADD COLUMN IF NOT EXISTS dead_at TIMESTAMPTZ`,

	// AGORA-355: GetProfile used to synchronously fetch a remote account's
	// live follower/following/post stats on every single profile view — for
	// a fediverse actor, four sequential signed HTTP round trips (an actor
	// doc fetch plus three collection totals), each up to fedHTTPClient's
	// 10s timeout, with no caching at all. Shared by both the ActivityPub
	// and AT Proto stats fetchers (actor_key holds either an ap_actor_url or
	// a Bluesky DID — the two never collide in practice, one is always an
	// https:// URL and the other always starts with "did:") since both are
	// keyed by the same kind of opaque remote-identity string and need
	// identical TTL/staleness handling.
	`CREATE TABLE IF NOT EXISTS remote_actor_stats (
		actor_key  TEXT        PRIMARY KEY,
		followers  INT         NOT NULL DEFAULT 0,
		following  INT         NOT NULL DEFAULT 0,
		posts      INT         NOT NULL DEFAULT 0,
		bio        TEXT        NOT NULL DEFAULT '',
		locked     BOOLEAN     NOT NULL DEFAULT false,
		fetched_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// AGORA-360: caches whether a remote domain is confirmed to be running
	// Agora (via FetchInstanceInfo's existing .well-known/agora-instance
	// check, previously only used for admin-initiated peering), so
	// DeliverLike can decide whether to send a reaction's exact type
	// without a live fetch on every single reaction.
	`CREATE TABLE IF NOT EXISTS remote_instance_software (
		domain     TEXT        PRIMARY KEY,
		is_agora   BOOLEAN     NOT NULL,
		checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,

	// AGORA-370: per-post network targeting. DEFAULT true keeps every
	// existing post, and every client that never sends the new
	// federate_activitypub/federate_atproto request fields, federating
	// exactly as before.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS federate_ap BOOLEAN NOT NULL DEFAULT true`,
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS federate_atproto BOOLEAN NOT NULL DEFAULT true`,

	// AGORA-371: marks a post that was never meant to appear on Agora at all
	// — only delivered outbound to the Fediverse and/or Bluesky. Stored
	// alongside visibility = 'private' (see CreatePost) rather than as a new
	// visibility value, so it inherits every existing feed/profile/search/
	// hashtag/notification exclusion that already keys off 'private' instead
	// of needing its own case in each of those switch statements.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS external_only BOOLEAN NOT NULL DEFAULT false`,

	// AGORA-377: a GIF picked on Bluesky arrives as a link card to a Tenor
	// or KLIPY .gif, and ingest stored it in the link_* columns. Comments
	// only carry image_url, so a GIF reply showed up empty. Ingest now writes
	// such a GIF to image_url; this moves the rows ingested before that.
	// Mirrors atproto.isBlueskyGifURL; image_url = '' leaves alone any row
	// that already has an image, and makes a rerun a no-op.
	`UPDATE posts
	 SET image_url = link_url, link_url = '', link_title = '', link_description = '', link_image = '', link_domain = ''
	 WHERE is_remote = true AND remote_instance = 'bsky.app' AND image_url = ''
	   AND (lower(link_url) LIKE 'https://media.tenor.com/%' OR lower(link_url) LIKE 'https://static.klipy.com/ii/%')
	   AND lower(split_part(link_url, '?', 1)) LIKE '%.gif'`,

	// Following an unlocked fediverse account used to sit at accepted = false
	// until the remote's Accept arrived and matched, so any follow whose Accept
	// went missing stayed on "Requested" and had every post dropped.
	// FollowFediverseAccount now records such a follow as accepted up front;
	// this repairs the ones already stuck, so nobody has to withdraw and
	// follow again. The remote auto-accepted on its side long ago, so only our
	// own flag was ever wrong and nothing needs resending.
	//
	// Scoped to accounts whose cached stub says they don't require approval.
	// Agora actors (/federation/users/) are left alone: older Agora peers
	// never advertised manuallyApprovesFollowers, so their omission says
	// nothing, and friend-request follows run through that path too.
	//
	// Guarded: a follow left pending by an account that has since unlocked is
	// fixed by following again, not by a rerun on every restart.
	`UPDATE ap_following af SET accepted = true
	 FROM users u
	 WHERE af.accepted = false
	   AND u.is_remote = true AND u.ap_actor_url = af.followed_actor_url
	   AND u.manually_approves_followers = false
	   AND af.followed_actor_url NOT LIKE '%/federation/users/%'
	   AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'unlocked_fediverse_follows_accepted')`,
	`INSERT INTO schema_backfills (name) VALUES ('unlocked_fediverse_follows_accepted')
		ON CONFLICT (name) DO NOTHING`,

	// AGORA-380: local copies of remote media (mediacache). Remote avatars and
	// covers were hot-linked, so a Mastodon account that changed its avatar
	// (the old file is deleted) or a Threads account (Instagram CDN links
	// expire) showed a broken image. source_url is the remote URL a copy was
	// made from, which is what a profile falls back to if the copy is evicted.
	// local_url is content-addressed, so several source URLs serving the same
	// bytes share one file.
	`CREATE TABLE IF NOT EXISTS remote_media_cache (
		source_url   TEXT        PRIMARY KEY,
		local_url    TEXT        NOT NULL,
		kind         TEXT        NOT NULL,
		content_type TEXT        NOT NULL,
		bytes        BIGINT      NOT NULL,
		fetched_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS remote_media_cache_local_url_idx ON remote_media_cache (local_url)`,
	`CREATE INDEX IF NOT EXISTS remote_media_cache_fetched_at_idx ON remote_media_cache (fetched_at)`,
	`INSERT INTO instance_settings (key, value) VALUES
		('remote_media_cache_enabled',     'true'),
		('remote_media_cache_max_mb',      '1024'),
		('remote_media_cache_max_file_mb', '5')
	 ON CONFLICT (key) DO NOTHING`,

	// AGORA-382: repair the avatars the AGORA-331 statement above broke before
	// it learned to leave cached copies alone. A broken one is this instance's
	// own cache path with the remote server's host in front of it. Where the
	// copy is still in the cache, point back at it; the hourly prune will
	// have removed it if the row has been broken for a while, in which case
	// clear the avatar (better a placeholder than a broken image) and put the
	// account at the front of the refresh queue to fetch it again.
	//
	// Unguarded: the pattern is the cache's exact file naming behind a host,
	// which nothing produces any more, so once repaired a row can't match.
	//
	// The cache row is found by extracting the path from the broken URL and
	// matching it to local_url, which is indexed, rather than by building
	// 'https://' || remote_instance || local_url for every user and cache row
	// pair. That first version compared every remote user with every cached
	// file: 16s at 20k of each, growing with the product, long enough on a
	// larger instance for startup to outlast the backend's health check.
	`UPDATE users u SET avatar_url = c.local_url
		FROM remote_media_cache c
		WHERE u.is_remote = true
		  AND u.avatar_url LIKE 'https://%/uploads/remote/%'
		  AND c.local_url = substring(u.avatar_url from '^https://[^/]+(/uploads/remote/.+)$')
		  AND u.avatar_url = 'https://' || u.remote_instance || c.local_url`,
	`UPDATE users SET avatar_url = '', remote_synced_at = NULL
		WHERE is_remote = true
		  AND avatar_url ~ '^https://[^/]+/uploads/remote/[0-9a-f]{2}/[0-9a-f]{64}\.(jpg|png|gif|webp|avif)$'`,

	// AGORA-387: the getting started wizard. NULL means the account hasn't
	// finished or skipped it yet, which is what sends it to /welcome.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS onboarding_completed_at TIMESTAMPTZ`,

	// AGORA-393: accounts that predate the wizard see it too, once, as a
	// re-introduction. AGORA-387 first shipped with a guarded backfill
	// ('onboarding_existing_accounts') that stamped every account existing at
	// the time so only new sign-ups would see it. That backfill is gone, and
	// where it already ran, its stamps are cleared here once. Only stamps at
	// or before its own marker go: those are the backfill's, while anyone who
	// has been through the wizard since has a later one and keeps it. Where it
	// never ran, the subquery is NULL and this matches nothing.
	//
	// The earlier of the two markers is when the wizard first shipped on this
	// instance; /auth/me compares created_at with it (onboarding_returning).
	`UPDATE users SET onboarding_completed_at = NULL
	 WHERE onboarding_completed_at <= (SELECT applied_at FROM schema_backfills WHERE name = 'onboarding_existing_accounts')
	   AND NOT EXISTS (SELECT 1 FROM schema_backfills WHERE name = 'onboarding_reintroduction')`,
	`INSERT INTO schema_backfills (name) VALUES ('onboarding_reintroduction')
		ON CONFLICT (name) DO NOTHING`,

	// AGORA-400: image descriptions (alt text). image_alt describes image_url,
	// which is a single-image post's only image and a multi-photo post's first;
	// post_photos.alt describes each photo of a multi-photo post.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS image_alt TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE post_photos ADD COLUMN IF NOT EXISTS alt TEXT NOT NULL DEFAULT ''`,

	// AGORA-407: the proof-of-work signup challenge. 'on' or 'off', seeded on
	// so an upgrading instance is protected straight away; a signup without a
	// valid solution goes to the waitlist rather than failing, so old mobile
	// builds still get through. used_signup_challenges records each solved
	// challenge's signature until it expires, so one solution can't be replayed
	// for a batch of accounts.
	`INSERT INTO instance_settings (key, value) VALUES ('signup_challenge', 'on')
		ON CONFLICT (key) DO NOTHING`,
	`CREATE TABLE IF NOT EXISTS used_signup_challenges (
		signature  TEXT        PRIMARY KEY,
		expires_at TIMESTAMPTZ NOT NULL
	)`,

	// AGORA-413: a new Fediverse or Bluesky follow now shows in the main feed
	// by default, since most people expect the accounts they follow to appear
	// there; the home toggle in Connections still turns one off. Only the
	// default changes: an existing follow at false can't be told apart from
	// one its owner deliberately turned off, so none are flipped. No insert
	// names the column, so the default is the whole change.
	`ALTER TABLE ap_following ALTER COLUMN show_in_feed SET DEFAULT true`,
	`ALTER TABLE at_following ALTER COLUMN show_in_feed SET DEFAULT true`,

	// AGORA-419: what a standalone remote post (a boosted reply, or one of its
	// ancestors) was replying to, so its post page can show the conversation.
	// Nullable on purpose: NULL means not known yet, '' means not a reply.
	// Existing rows stay NULL and learn theirs the first time they're opened.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS ap_in_reply_to TEXT`,

	// AGORA-420: one row per device a user gets pushes on, replacing the single
	// users.expo_push_token that only ever reached the last device registered.
	// The token is the key because it names a device, and a device belongs to
	// whichever account it last registered. Seeded from the old column, which
	// is still written alongside (internal/users/push_tokens.go).
	`CREATE TABLE IF NOT EXISTS push_tokens (
		token        TEXT        PRIMARY KEY,
		user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE INDEX IF NOT EXISTS push_tokens_user_id_idx ON push_tokens (user_id)`,
	`INSERT INTO push_tokens (token, user_id)
		SELECT DISTINCT ON (expo_push_token) expo_push_token, id FROM users
		WHERE expo_push_token != ''
		ORDER BY expo_push_token, updated_at DESC
		ON CONFLICT (token) DO NOTHING`,

	// AGORA-423: a Find Friends suggestion the viewer waved away. kind says
	// which network the target belongs to ('user' for a local account id,
	// 'peer' for username@instance on a federated Agora instance, 'fediverse'
	// for an actor URL, 'bluesky' for a DID), and target is that network's key
	// for the person. Not a foreign key because three of the four are not rows
	// here at all.
	`CREATE TABLE IF NOT EXISTS suggestion_dismissals (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind       VARCHAR(20) NOT NULL,
		target     TEXT        NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, kind, target)
	)`,

	// AGORA-429: a post the user saved to come back to. Private to the user and
	// never federated. Cascades on both sides, so a deleted post or account
	// leaves nothing behind.
	`CREATE TABLE IF NOT EXISTS bookmarks (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		post_id    UUID        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, post_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_bookmarks_user_created ON bookmarks(user_id, created_at DESC)`,

	// AGORA-428: words a user has muted from their timelines. pattern is the
	// whole-word regex built from keyword when the row is written, so feed
	// queries never escape user text. expires_at NULL means forever; a lapsed
	// row is ignored by the feed and swept out the next time one is added.
	`CREATE TABLE IF NOT EXISTS keyword_mutes (
		id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		keyword    TEXT        NOT NULL,
		pattern    TEXT        NOT NULL,
		expires_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_keyword_mutes_user_keyword ON keyword_mutes(user_id, lower(keyword))`,

	// AGORA-465: the other accounts a member says are also theirs, published
	// as alsoKnownAs on their actor. It is the first half of a Fediverse move:
	// a server only moves its followers to a new account that names the old
	// one here. A table rather than an array column so the limit and the
	// duplicate check can be enforced by the database. handle is what the
	// member typed and the server resolved (name@host), kept for display.
	`CREATE TABLE IF NOT EXISTS user_aliases (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		actor_url  TEXT        NOT NULL,
		handle     TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, actor_url)
	)`,

	// AGORA-466: when someone a member follows moves to a new account, the
	// follow is re-pointed. The new row remembers which follow it replaces, so
	// the old one can be dropped once the new account has accepted (a locked
	// account answers later, and until then the member keeps the old follow).
	`ALTER TABLE ap_following ADD COLUMN IF NOT EXISTS moved_from_actor_url TEXT NOT NULL DEFAULT ''`,
	// AGORA-466: a cached remote account that has verifiably moved, and where.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS moved_to_actor_url TEXT NOT NULL DEFAULT ''`,

	// AGORA-467: a follow list a member uploaded (a Mastodon export, say) and
	// how each line of it went. The rows are the work queue as well as the
	// report: a long import is worked through slowly in the background and
	// picks up where it left off after a restart, and the member can come back
	// to see which accounts were followed, which are waiting for approval and
	// which could not be found.
	`CREATE TABLE IF NOT EXISTS follow_imports (
		id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		finished_at TIMESTAMPTZ
	)`,
	`CREATE INDEX IF NOT EXISTS idx_follow_imports_user ON follow_imports(user_id, created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS follow_import_rows (
		import_id UUID    NOT NULL REFERENCES follow_imports(id) ON DELETE CASCADE,
		position  INT     NOT NULL,
		acct      TEXT    NOT NULL,
		notify    BOOLEAN NOT NULL DEFAULT false,
		result    TEXT    NOT NULL DEFAULT 'queued',
		detail    TEXT    NOT NULL DEFAULT '',
		PRIMARY KEY (import_id, position)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_follow_import_rows_queued ON follow_import_rows(import_id, position) WHERE result = 'queued'`,

	// AGORA-468: a local account that has moved to another account. The URL
	// column is the one AGORA-466 added for cached remote profiles; it now also
	// says where a local account went. moved_at is what the one-move-in-30-days
	// rule is measured from.
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS moved_at TIMESTAMPTZ`,
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS moved_to_handle TEXT NOT NULL DEFAULT ''`,

	// AGORA-470: posts brought in from a Mastodon archive. import_source_id is
	// the status's id on the old server, so importing the same archive twice
	// cannot create a post twice; '' for every post that was not imported.
	`ALTER TABLE posts ADD COLUMN IF NOT EXISTS import_source_id TEXT NOT NULL DEFAULT ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_posts_import_source ON posts(author_id, import_source_id) WHERE import_source_id <> ''`,
	// One archive a member uploaded and how each post in it went. The rows are
	// the work queue as well as the report: a long import is worked through
	// slowly in the background. skipped counts what was left out on purpose
	// (boosts, replies, non-public posts), by reason, without a row each.
	`CREATE TABLE IF NOT EXISTS post_imports (
		id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		status      TEXT        NOT NULL DEFAULT 'extracting',
		message     TEXT        NOT NULL DEFAULT '',
		skipped     JSONB       NOT NULL DEFAULT '{}',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		finished_at TIMESTAMPTZ
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_imports_user ON post_imports(user_id, created_at DESC)`,
	// One unfinished import a member at a time, decided by the database.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_post_imports_one_running ON post_imports(user_id) WHERE status IN ('extracting', 'running')`,
	`CREATE TABLE IF NOT EXISTS post_import_rows (
		import_id    UUID        NOT NULL REFERENCES post_imports(id) ON DELETE CASCADE,
		position     INT         NOT NULL,
		source_id    TEXT        NOT NULL,
		published    TEXT        NOT NULL DEFAULT '',
		content_html TEXT        NOT NULL DEFAULT '',
		summary      TEXT        NOT NULL DEFAULT '',
		attachments  JSONB       NOT NULL DEFAULT '[]',
		result       TEXT        NOT NULL DEFAULT 'queued',
		detail       TEXT        NOT NULL DEFAULT '',
		PRIMARY KEY (import_id, position)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_post_import_rows_queued ON post_import_rows(import_id, position) WHERE result = 'queued'`,
}
