package atproto

import (
	"fmt"
	"testing"
	"time"

	comatproto "github.com/bluesky-social/indigo/api/atproto"

	"github.com/agora-social/agora/internal/store"
)

// AGORA-468: an account that moved away stops publishing to Bluesky, but its
// identity keeps resolving and a delete still goes through.
func TestMovedAccountStopsPublishingButMayDelete(t *testing.T) {
	db, err := store.Open("postgres://agora:agora@localhost:15433/agora_test?sslmode=disable")
	if err != nil {
		t.Skipf("skipping: agora-postgres-test not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var id string
	name := fmt.Sprintf("at468_%d", time.Now().UnixNano())
	if err := db.QueryRow(`INSERT INTO users (username,email,password_hash) VALUES ($1,$1,'x') RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, id) })

	s := &Service{db: db}
	op := func(action string) []*comatproto.SyncSubscribeRepos_RepoOp {
		return []*comatproto.SyncSubscribeRepos_RepoOp{{Action: action, Path: "app.bsky.feed.post/x"}}
	}

	for _, action := range []string{"create", "update", "delete"} {
		if s.publishingStopped(id, op(action)) {
			t.Errorf("an account that has not moved was stopped from a %s", action)
		}
	}

	db.Exec(`UPDATE users SET moved_to_actor_url = 'https://new.example/users/me', moved_at = NOW() WHERE id = $1`, id)
	for action, want := range map[string]bool{"create": true, "update": true, "delete": false} {
		if got := s.publishingStopped(id, op(action)); got != want {
			t.Errorf("moved account, %s: stopped = %v, want %v", action, got, want)
		}
	}
	mixed := append(op("delete"), op("create")...)
	if !s.publishingStopped(id, mixed) {
		t.Error("a commit that deletes one record and creates another was allowed")
	}
	if s.publishingStopped(id, nil) {
		t.Error("an empty commit was stopped")
	}

	// The identity is untouched: Bluesky stays enabled for the account.
	var enabled bool
	db.QueryRow(`SELECT atproto_enabled FROM users WHERE id = $1`, id).Scan(&enabled)
	if !enabled {
		t.Error("moving turned the account's Bluesky identity off")
	}
}
