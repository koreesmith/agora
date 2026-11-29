package federation

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-466: a Move of an account a member follows.

// moveRemote serves two actors, "old" and "new", over TLS and swaps the
// package's federation client for one that trusts it. What each says about the
// other is set per test, since that handshake is the whole point.
type moveRemote struct {
	srv        *httptest.Server
	oldMovedTo string   // what the old account says it moved to
	newAka     []string // what the new account lists as its other accounts
	newLocked  bool
	hits       atomic.Int32
}

func (r *moveRemote) oldURL() string { return r.srv.URL + "/users/old" }
func (r *moveRemote) newURL() string { return r.srv.URL + "/users/new" }

func newMoveRemote(t *testing.T) *moveRemote {
	t.Helper()
	r := &moveRemote{}
	mux := http.NewServeMux()
	serve := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			r.hits.Add(1)
			doc := map[string]any{
				"id":                r.srv.URL + "/users/" + name,
				"type":              "Person",
				"preferredUsername": name,
				"inbox":             r.srv.URL + "/users/" + name + "/inbox",
			}
			if name == "old" && r.oldMovedTo != "" {
				doc["movedTo"] = r.oldMovedTo
			}
			if name == "new" {
				doc["manuallyApprovesFollowers"] = r.newLocked
				if len(r.newAka) == 1 {
					doc["alsoKnownAs"] = r.newAka[0] // the single-string form
				} else if len(r.newAka) > 1 {
					doc["alsoKnownAs"] = r.newAka
				}
			}
			w.Header().Set("Content-Type", "application/activity+json")
			json.NewEncoder(w).Encode(doc)
		}
	}
	mux.HandleFunc("/users/old", serve("old"))
	mux.HandleFunc("/users/new", serve("new"))
	r.srv = httptest.NewTLSServer(mux)
	t.Cleanup(r.srv.Close)
	orig := fedHTTPClient
	fedHTTPClient = r.srv.Client()
	t.Cleanup(func() { fedHTTPClient = orig })
	return r
}

func moveTestService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	db := agora366TestDB(t)
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &Service{db: db, cfg: &config.Config{InstanceDomain: "https://agora466.example"}}, db
}

// seedFollow makes a member follow actorURL, with non-default settings so a
// carried-over setting is distinguishable from a default.
func seedFollow(t *testing.T, db *store.DB, userID, actorURL string) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted, notify, show_in_feed)
		VALUES ($1, $2, $3, true, true, false)`, userID, actorURL, actorURL+"/inbox"); err != nil {
		t.Fatalf("seed follow: %v", err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1`, userID) })
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, userID) })
}

type followRow struct {
	exists, accepted, notify, showInFeed bool
	movedFrom                            string
}

func followOf(t *testing.T, db *store.DB, userID, actorURL string) followRow {
	t.Helper()
	var r followRow
	err := db.QueryRow(`SELECT accepted, notify, show_in_feed, moved_from_actor_url FROM ap_following
		WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, actorURL).
		Scan(&r.accepted, &r.notify, &r.showInFeed, &r.movedFrom)
	r.exists = err == nil
	return r
}

// queued returns the activities of one type queued for delivery to an inbox.
func queued(t *testing.T, db *store.DB, userID, typ, inbox string) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT activity FROM ap_delivery_queue WHERE actor_user_id = $1 AND inbox_url = $2`, userID, inbox)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		rows.Scan(&raw)
		var a map[string]any
		json.Unmarshal(raw, &a)
		if a["type"] == typ {
			out = append(out, a)
		}
	}
	return out
}

func (r *moveRemote) move(s *Service, signer string) {
	raw := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }
	s.handleInboundMove(signer, r.oldURL(), raw(r.oldURL()), raw(r.newURL()))
}

func TestMoveRepointsAMembersFollow(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_a", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}
	seedFollow(t, db, member, r.oldURL())

	r.move(s, r.oldURL())

	if got := followOf(t, db, member, r.newURL()); !got.exists || !got.accepted || !got.notify || got.showInFeed {
		t.Errorf("new follow = %+v, want it accepted with notify on and show_in_feed off, as the old one had", got)
	}
	if followOf(t, db, member, r.oldURL()).exists {
		t.Error("the follow of the old account is still there after the new one was accepted")
	}
	if n := len(queued(t, db, member, "Follow", r.newURL()+"/inbox")); n != 1 {
		t.Errorf("%d Follow activities queued to the new account, want 1", n)
	}
	if n := len(queued(t, db, member, "Undo", r.oldURL()+"/inbox")); n != 1 {
		t.Errorf("%d Undo(Follow) queued to the old account, want 1", n)
	}
}

// A locked account answers later, and until it does the member must still be
// following the old one.
func TestMoveToALockedAccountKeepsTheOldFollowUntilAccepted(t *testing.T) {
	s, db := moveTestService(t)
	member, username := seedAgora366User(t, db, "agora466_lock", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka, r.newLocked = r.newURL(), []string{r.oldURL()}, true
	seedFollow(t, db, member, r.oldURL())

	r.move(s, r.oldURL())

	if got := followOf(t, db, member, r.newURL()); !got.exists || got.accepted || got.movedFrom != r.oldURL() {
		t.Fatalf("new follow = %+v, want it pending and remembering the old account", got)
	}
	if !followOf(t, db, member, r.oldURL()).exists {
		t.Fatal("the old follow went before the new one was accepted")
	}

	accept, _ := json.Marshal(map[string]any{"type": "Follow", "actor": s.actorURL(username), "object": r.newURL()})
	s.handleInboundAcceptFollow(r.newURL(), accept)

	if got := followOf(t, db, member, r.newURL()); !got.accepted || got.movedFrom != "" {
		t.Errorf("after the Accept the new follow = %+v, want accepted with the marker cleared", got)
	}
	if followOf(t, db, member, r.oldURL()).exists {
		t.Error("the old follow is still there after the Accept")
	}
	if n := len(queued(t, db, member, "Undo", r.oldURL()+"/inbox")); n != 1 {
		t.Errorf("%d Undo(Follow) to the old account, want 1", n)
	}
}

func TestMoveIsIgnoredUnlessBothAccountsAgree(t *testing.T) {
	cases := []struct {
		name       string
		movedTo    func(r *moveRemote) string
		aka        func(r *moveRemote) []string
		wantMarked bool
	}{
		{"the old account does not say it moved", func(*moveRemote) string { return "" }, func(r *moveRemote) []string { return []string{r.oldURL()} }, false},
		{"the old account says it moved somewhere else", func(*moveRemote) string { return "https://elsewhere.example/users/x" }, func(r *moveRemote) []string { return []string{r.oldURL()} }, false},
		{"the new account lists nobody", func(r *moveRemote) string { return r.newURL() }, func(*moveRemote) []string { return nil }, false},
		{"the new account lists someone else", func(r *moveRemote) string { return r.newURL() }, func(*moveRemote) []string { return []string{"https://other.example/users/y"} }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, db := moveTestService(t)
			member, _ := seedAgora366User(t, db, "agora466_no", false)
			r := newMoveRemote(t)
			r.oldMovedTo, r.newAka = c.movedTo(r), c.aka(r)
			seedFollow(t, db, member, r.oldURL())

			r.move(s, r.oldURL())

			if !followOf(t, db, member, r.oldURL()).exists || followOf(t, db, member, r.newURL()).exists {
				t.Error("the follow was moved although the two accounts do not agree")
			}
		})
	}
}

// Anybody can send a Move naming an account that is not theirs. The signature
// says who really sent it.
func TestMoveSignedBySomeoneElseIsIgnored(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_sig", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}
	seedFollow(t, db, member, r.oldURL())

	r.move(s, "https://attacker.example/users/mallory")

	if !followOf(t, db, member, r.oldURL()).exists || followOf(t, db, member, r.newURL()).exists {
		t.Error("a Move signed by another account moved a follow")
	}
	if r.hits.Load() != 0 {
		t.Errorf("%d fetches made for a Move that failed the signer check, want none", r.hits.Load())
	}
}

// Nobody here follows the account, so there is nothing to fetch or to do.
func TestMoveOfAnUnknownAccountFetchesNothing(t *testing.T) {
	s, db := moveTestService(t)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}
	_ = db

	r.move(s, r.oldURL())

	if r.hits.Load() != 0 {
		t.Errorf("%d fetches for an account nobody here follows, want none", r.hits.Load())
	}
}

// The same Move arrives more than once (relays, retries).
func TestMoveDeliveredTwiceChangesNothingTheSecondTime(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_twice", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka, r.newLocked = r.newURL(), []string{r.oldURL()}, true
	seedFollow(t, db, member, r.oldURL())

	r.move(s, r.oldURL())
	r.move(s, r.oldURL())

	var n int
	db.QueryRow(`SELECT COUNT(*) FROM ap_following WHERE follower_user_id = $1`, member).Scan(&n)
	if n != 2 {
		t.Errorf("%d follows after two identical Moves, want 2 (old and the pending new)", n)
	}
	if c := len(queued(t, db, member, "Follow", r.newURL()+"/inbox")); c != 1 {
		t.Errorf("%d Follow requests sent for the same move, want 1", c)
	}
}

func TestMoveDoesNotFollowAnAccountTheMemberBlocked(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_blk", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}
	seedFollow(t, db, member, r.oldURL())

	profile, err := s.fetchActorProfileSignedAsInstance(r.newURL())
	if err != nil {
		t.Fatalf("fetching the fake account: %v", err)
	}
	stub, err := s.upsertRemoteAPUser(r.newURL(), profile)
	if err != nil {
		t.Fatalf("stub: %v", err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, stub) })
	db.Exec(`INSERT INTO blocks (blocker_id, blocked_id) VALUES ($1, $2)`, member, stub)

	r.move(s, r.oldURL())

	if followOf(t, db, member, r.newURL()).exists {
		t.Error("a Move made a member follow an account they had blocked")
	}
	if !followOf(t, db, member, r.oldURL()).exists {
		t.Error("the old follow was dropped although nothing replaced it")
	}
}

func TestMoveMarksTheCachedProfileAsMoved(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_mark", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}
	seedFollow(t, db, member, r.oldURL())
	profile, _ := s.fetchActorProfileSignedAsInstance(r.oldURL())
	oldStub, err := s.upsertRemoteAPUser(r.oldURL(), profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE ap_actor_url IN ($1, $2)`, r.oldURL(), r.newURL()) })

	r.move(s, r.oldURL())

	var movedTo string
	db.QueryRow(`SELECT moved_to_actor_url FROM users WHERE id = $1`, oldStub).Scan(&movedTo)
	if movedTo != r.newURL() {
		t.Errorf("moved_to_actor_url = %q, want %q", movedTo, r.newURL())
	}
}

// A Move to an account on this instance is checked against that account's own
// aliases, not by fetching it, and does not create a follow (following a local
// account is a friendship here).
func TestMoveToALocalAccountNeedsItsAlias(t *testing.T) {
	s, db := moveTestService(t)
	member, _ := seedAgora366User(t, db, "agora466_m", false)
	target, targetName := seedAgora366User(t, db, "agora466_t", false)
	r := newMoveRemote(t)
	local := s.actorURL(targetName)
	r.oldMovedTo = local
	seedFollow(t, db, member, r.oldURL())
	profile, _ := s.fetchActorProfileSignedAsInstance(r.oldURL())
	s.upsertRemoteAPUser(r.oldURL(), profile)
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE ap_actor_url = $1`, r.oldURL()) })
	moved := func() string {
		var v string
		db.QueryRow(`SELECT moved_to_actor_url FROM users WHERE ap_actor_url = $1`, r.oldURL()).Scan(&v)
		return v
	}
	raw := func(v string) json.RawMessage { b, _ := json.Marshal(v); return b }

	s.handleInboundMove(r.oldURL(), r.oldURL(), raw(r.oldURL()), raw(local))
	if moved() != "" {
		t.Fatal("a Move to a local account that does not list the old one was accepted")
	}

	seedAlias(t, db, target, r.oldURL())
	s.handleInboundMove(r.oldURL(), r.oldURL(), raw(r.oldURL()), raw(local))
	if moved() != local {
		t.Errorf("moved_to_actor_url = %q, want %q", moved(), local)
	}
	if followOf(t, db, member, local).exists {
		t.Error("a follow of a local account was created through ActivityPub")
	}
}

func TestMoveFieldParsing(t *testing.T) {
	for in, want := range map[string]string{
		`"https://a.example/u/x"`:              "https://a.example/u/x",
		`{"id":"https://a.example/u/x"}`:       "https://a.example/u/x",
		`{"id":"https://a.example/u/x","a":1}`: "https://a.example/u/x",
		`42`:                                   "",
		`null`:                                 "",
	} {
		if got := apIDFromRaw(json.RawMessage(in)); got != want {
			t.Errorf("apIDFromRaw(%s) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		`"https://a.example/u/x"`:                       "https://a.example/u/x",
		`["https://a.example/u/x","https://b.example"]`: "https://a.example/u/x,https://b.example",
		`[]`:   "",
		`null`: "",
		`7`:    "",
	} {
		var l apURLList
		if err := json.Unmarshal([]byte(in), &l); err != nil {
			t.Errorf("alsoKnownAs %s: %v", in, err)
		}
		if got := strings.Join(l, ","); got != want {
			t.Errorf("alsoKnownAs %s = %q, want %q", in, got, want)
		}
	}
	_ = fmt.Sprint
}
