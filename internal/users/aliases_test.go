package users

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agora-social/agora/internal/ctxkeys"
	"github.com/agora-social/agora/internal/federation"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-465.

type aliasFakeFed struct {
	lookup     func(userID, handle string) (string, string, error)
	broadcasts atomic.Int32
}

func (f *aliasFakeFed) BroadcastActorUpdate(string) { f.broadcasts.Add(1) }
func (f *aliasFakeFed) CanFriend(string) bool       { return false }
func (f *aliasFakeFed) GetRemoteActorStats(string) (int, int, int, string, bool, bool) {
	return 0, 0, 0, "", false, false
}
func (f *aliasFakeFed) RefreshRemoteProfile(string) error { return nil }
func (f *aliasFakeFed) StartMove(string, string) (string, string, error) { return "", "", nil }
func (f *aliasFakeFed) MoveStatus(string) (*federation.MoveStatus, error) {
	return &federation.MoveStatus{}, nil
}
func (f *aliasFakeFed) LookupAliasTarget(userID, handle string) (string, string, error) {
	return f.lookup(userID, handle)
}

// echoLookup resolves name@host to https://host/users/name.
func echoLookup(_, handle string) (string, string, error) {
	h := strings.TrimPrefix(strings.TrimSpace(handle), "@")
	name, host, ok := strings.Cut(h, "@")
	if !ok {
		return "", "", &federation.AliasError{Msg: "Enter the account as name@server."}
	}
	return "https://" + host + "/users/" + name, name + "@" + host, nil
}

func aliasTestSetup(t *testing.T, lookup func(userID, handle string) (string, string, error)) (*Service, *aliasFakeFed, func(tag string) string) {
	t.Helper()
	db, err := store.Open("postgres://agora:agora@localhost:15433/agora_test?sslmode=disable")
	if err != nil {
		t.Skipf("skipping: agora-postgres-test not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	fed := &aliasFakeFed{lookup: lookup}
	s := &Service{db: db, fed: fed}
	unique := time.Now().UnixNano()
	mkUser := func(tag string) string {
		var id string
		name := fmt.Sprintf("al465_%s_%d", tag, unique)
		if err := db.QueryRow(`INSERT INTO users (username,email,password_hash) VALUES ($1,$1,'x') RETURNING id`, name).Scan(&id); err != nil {
			t.Fatalf("seeding %s: %v", tag, err)
		}
		t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	return s, fed, mkUser
}

type aliasResp struct {
	Aliases []aliasJSON `json:"aliases"`
	Max     int         `json:"max"`
	Error   string      `json:"error"`
}

func callAlias(t *testing.T, h http.HandlerFunc, userID, method, target, body string) (int, aliasResp) {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewBufferString(body)).
		WithContext(context.WithValue(context.Background(), ctxkeys.UserID, userID))
	w := httptest.NewRecorder()
	h(w, req)
	var out aliasResp
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (s *Service) add(t *testing.T, userID, handle string) (int, aliasResp) {
	b, _ := json.Marshal(map[string]string{"handle": handle})
	return callAlias(t, s.AddAlias, userID, "POST", "/users/me/aliases", string(b))
}

func (s *Service) remove(t *testing.T, userID, actorURL string) (int, aliasResp) {
	return callAlias(t, s.RemoveAlias, userID, "DELETE", "/users/me/aliases?actor_url="+url.QueryEscape(actorURL), "")
}

func TestAddAndListAliases(t *testing.T) {
	s, fed, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("add")

	if code, got := s.add(t, u, "@me@old.example"); code != 200 || len(got.Aliases) != 1 ||
		got.Aliases[0].ActorURL != "https://old.example/users/me" || got.Aliases[0].Handle != "me@old.example" || got.Max != 4 {
		t.Fatalf("add: %d %+v", code, got)
	}
	code, got := callAlias(t, s.ListAliases, u, "GET", "/users/me/aliases", "")
	if code != 200 || len(got.Aliases) != 1 {
		t.Fatalf("list: %d %+v", code, got)
	}
	waitFor(t, func() bool { return fed.broadcasts.Load() == 1 }, "an actor update after adding")
}

func TestListWithNoAliasesIsAnEmptyList(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("empty")
	w := httptest.NewRecorder()
	s.ListAliases(w, httptest.NewRequest("GET", "/users/me/aliases", nil).
		WithContext(context.WithValue(context.Background(), ctxkeys.UserID, u)))
	if !strings.Contains(w.Body.String(), `"aliases":[]`) {
		t.Errorf("body = %s, want an empty array, not null", w.Body.String())
	}
}

func TestAddingTheSameAliasTwiceChangesNothing(t *testing.T) {
	s, fed, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("dup")
	s.add(t, u, "me@old.example")
	waitFor(t, func() bool { return fed.broadcasts.Load() == 1 }, "the first update")
	code, got := s.add(t, u, "me@old.example")
	if code != 200 || len(got.Aliases) != 1 {
		t.Fatalf("second add: %d %+v", code, got)
	}
	time.Sleep(50 * time.Millisecond)
	if n := fed.broadcasts.Load(); n != 1 {
		t.Errorf("%d actor updates, want 1: a repeat should not tell every server again", n)
	}
}

func TestAliasLimitIsFour(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("cap")
	for i := 0; i < 4; i++ {
		if code, _ := s.add(t, u, fmt.Sprintf("a%d@old.example", i)); code != 200 {
			t.Fatalf("add %d: %d", i, code)
		}
	}
	code, got := s.add(t, u, "a4@old.example")
	if code != 400 || !strings.Contains(got.Error, "up to 4") {
		t.Fatalf("fifth add: %d %+v, want 400 naming the limit", code, got)
	}
}

// Two adds at once must not both slip under the limit. The adds are released
// together, and repeated for several members, so a missing lock shows up
// reliably instead of now and then.
func TestAliasLimitHoldsUnderConcurrentAdds(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	for round := 0; round < 5; round++ {
		u := mkUser(fmt.Sprintf("race%d", round))
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				if code, _ := s.add(t, u, fmt.Sprintf("r%d@old.example", i)); code == 200 {
					ok.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM user_aliases WHERE user_id = $1`, u).Scan(&n)
		if n != 4 || ok.Load() != 4 {
			t.Fatalf("round %d: %d rows and %d successes from 16 simultaneous adds, want 4 of each", round, n, ok.Load())
		}
	}
}

func TestRemoveAlias(t *testing.T) {
	s, fed, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("rm")
	s.add(t, u, "a@old.example")
	s.add(t, u, "b@old.example")

	code, got := s.remove(t, u, "https://old.example/users/a")
	if code != 200 || len(got.Aliases) != 1 || got.Aliases[0].Handle != "b@old.example" {
		t.Fatalf("remove: %d %+v", code, got)
	}
	waitFor(t, func() bool { return fed.broadcasts.Load() == 3 }, "an actor update after removing")

	if code, _ := s.remove(t, u, "https://old.example/users/a"); code != 404 {
		t.Errorf("removing it again: %d, want 404", code)
	}
	if code, _ := callAlias(t, s.RemoveAlias, u, "DELETE", "/users/me/aliases", ""); code != 400 {
		t.Errorf("no actor_url: %d, want 400", code)
	}
}

func TestAliasesBelongToOneMember(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	a, b := mkUser("ownerA"), mkUser("ownerB")
	s.add(t, a, "me@old.example")

	if _, got := callAlias(t, s.ListAliases, b, "GET", "/users/me/aliases", ""); len(got.Aliases) != 0 {
		t.Errorf("another member sees %+v", got.Aliases)
	}
	if code, _ := s.remove(t, b, "https://old.example/users/me"); code != 404 {
		t.Errorf("removing someone else's alias: %d, want 404", code)
	}
	if _, got := callAlias(t, s.ListAliases, a, "GET", "/users/me/aliases", ""); len(got.Aliases) != 1 {
		t.Errorf("the owner lost their alias: %+v", got.Aliases)
	}
}

func TestAddAliasRefusalShowsItsReason(t *testing.T) {
	s, fed, mkUser := aliasTestSetup(t, func(_, _ string) (string, string, error) {
		return "", "", &federation.AliasError{Msg: "That server is not a person's account."}
	})
	u := mkUser("refused")
	code, got := s.add(t, u, "bot@old.example")
	if code != 400 || got.Error != "That server is not a person's account." {
		t.Fatalf("%d %+v, want 400 with the reason", code, got)
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM user_aliases WHERE user_id = $1`, u).Scan(&n)
	if n != 0 || fed.broadcasts.Load() != 0 {
		t.Errorf("%d rows, %d updates after a refusal, want none", n, fed.broadcasts.Load())
	}
}

// An unexpected failure must not leak its text (it can name internal hosts).
func TestAddAliasHidesInternalErrors(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, func(_, _ string) (string, string, error) {
		return "", "", errors.New("dial tcp 10.1.2.3:443: connect: connection refused")
	})
	u := mkUser("internal")
	code, got := s.add(t, u, "me@old.example")
	if code != 502 || strings.Contains(got.Error, "10.1.2.3") {
		t.Errorf("%d %q, want 502 with a generic message", code, got.Error)
	}
}

func TestAddAliasRejectsABadBody(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("body")
	for _, body := range []string{"", "not json", `{"handle":""}`, `{"handle":"   "}`} {
		if code, _ := callAlias(t, s.AddAlias, u, "POST", "/users/me/aliases", body); code != 400 {
			t.Errorf("body %q: %d, want 400", body, code)
		}
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}
