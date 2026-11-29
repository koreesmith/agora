package users

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/agora-social/agora/internal/ctxkeys"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-466: a cached remote account that has moved says where.
func TestProfileOfAMovedAccountSaysWhereItWent(t *testing.T) {
	db, err := store.Open("postgres://agora:agora@localhost:15433/agora_test?sslmode=disable")
	if err != nil {
		t.Skipf("skipping: agora-postgres-test not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	unique := time.Now().UnixNano()
	mk := func(tag, movedTo string) (name, actor string) {
		name = fmt.Sprintf("mv466_%s_%d@far.example", tag, unique)
		actor = fmt.Sprintf("https://far.example/users/%s_%d", tag, unique)
		var id string
		if err := db.QueryRow(`
			INSERT INTO users (username, email, password_hash, is_remote, remote_instance, ap_actor_url, moved_to_actor_url, profile_private)
			VALUES ($1, $1, '', true, 'far.example', $2, $3, false) RETURNING id`, name, actor, movedTo).Scan(&id); err != nil {
			t.Fatalf("seeding %s: %v", tag, err)
		}
		t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, id) })
		return name, actor
	}
	newName, newActor := mk("new", "")
	oldName, _ := mk("old", newActor)
	plainName, _ := mk("plain", "")
	viewer := func() string {
		var id string
		n := fmt.Sprintf("mv466_viewer_%d", unique)
		db.QueryRow(`INSERT INTO users (username,email,password_hash) VALUES ($1,$1,'x') RETURNING id`, n).Scan(&id)
		t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, id) })
		return id
	}()

	s := &Service{db: db}
	get := func(username string) map[string]any {
		rc := chi.NewRouteContext()
		rc.URLParams.Add("username", username)
		ctx := context.WithValue(context.Background(), ctxkeys.UserID, viewer)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, rc)
		w := httptest.NewRecorder()
		s.GetProfile(w, httptest.NewRequest("GET", "/users/"+username, nil).WithContext(ctx))
		if w.Code != 200 {
			t.Fatalf("profile of %s: %d %s", username, w.Code, w.Body.String())
		}
		var body map[string]any
		json.Unmarshal(w.Body.Bytes(), &body)
		return body
	}

	moved := get(oldName)
	if moved["moved_to_actor_url"] != newActor || moved["moved_to_username"] != newName {
		t.Errorf("moved account: moved_to_actor_url=%v moved_to_username=%v, want %s and %s",
			moved["moved_to_actor_url"], moved["moved_to_username"], newActor, newName)
	}
	plain := get(plainName)
	if _, has := plain["moved_to_actor_url"]; has {
		t.Errorf("an account that has not moved reports moved_to_actor_url=%v", plain["moved_to_actor_url"])
	}
}

// AGORA-468: a local account that moved says where, so its profile can show a
// banner and link.
func TestProfileOfAMovedLocalAccountSaysWhereItWent(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	moved, plain, viewer := mkUser("movedlocal"), mkUser("plainlocal"), mkUser("viewerlocal")
	s.db.Exec(`UPDATE users SET moved_to_actor_url = 'https://new.example/users/me', moved_to_handle = 'me@new.example', moved_at = NOW(), profile_private = false WHERE id = $1`, moved)
	s.db.Exec(`UPDATE users SET profile_private = false WHERE id = $1`, plain)
	nameOf := func(id string) string {
		var n string
		s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, id).Scan(&n)
		return n
	}
	get := func(username string) map[string]any {
		rc := chi.NewRouteContext()
		rc.URLParams.Add("username", username)
		ctx := context.WithValue(context.Background(), ctxkeys.UserID, viewer)
		ctx = context.WithValue(ctx, chi.RouteCtxKey, rc)
		w := httptest.NewRecorder()
		s.GetProfile(w, httptest.NewRequest("GET", "/users/"+username, nil).WithContext(ctx))
		var body map[string]any
		json.Unmarshal(w.Body.Bytes(), &body)
		return body
	}
	got := get(nameOf(moved))
	if got["username"] == nil {
		t.Fatalf("no profile came back: %v", got)
	}
	if got["moved_to_handle"] != "me@new.example" || got["moved_to_actor_url"] != "https://new.example/users/me" {
		t.Errorf("moved account: %v %v", got["moved_to_handle"], got["moved_to_actor_url"])
	}
	other := get(nameOf(plain))
	if other["username"] == nil {
		t.Fatalf("no profile came back: %v", other)
	}
	if _, has := other["moved_to_handle"]; has {
		t.Error("an account that has not moved reports a destination")
	}
}
