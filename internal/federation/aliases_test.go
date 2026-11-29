package federation

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-465. The actor document is served to every remote server, so these
// run against a real database: the first version of this feature read its new
// column in a way the driver could not scan, which made every local actor
// answer "not found", and only a test that loads an actor would have said so.

func aliasTestService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	db := agora366TestDB(t)
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &Service{db: db, cfg: &config.Config{InstanceDomain: "https://agora465.example"}}, db
}

func seedAlias(t *testing.T, db *store.DB, userID, actorURL string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO user_aliases (user_id, actor_url, handle) VALUES ($1, $2, '')`, userID, actorURL); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
}

func actorDoc(t *testing.T, s *Service, username string) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.writeActorObject(w, nil, username)
	if w.Code != 200 {
		t.Fatalf("actor for %s: status %d, body %s", username, w.Code, w.Body.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("actor json: %v", err)
	}
	return doc
}

func TestActorPublishesAliasesInOrder(t *testing.T) {
	s, db := aliasTestService(t)
	id, username := seedAgora366User(t, db, "agora465_pub", false)
	a, b := "https://one.example/users/a", "https://two.example/users/b"
	seedAlias(t, db, id, a)
	time.Sleep(5 * time.Millisecond)
	seedAlias(t, db, id, b)

	doc := actorDoc(t, s, username)
	raw, ok := doc["alsoKnownAs"].([]any)
	if !ok || len(raw) != 2 || raw[0] != a || raw[1] != b {
		t.Fatalf("alsoKnownAs = %v, want [%s %s]", doc["alsoKnownAs"], a, b)
	}
}

func TestActorWithoutAliasesOmitsTheField(t *testing.T) {
	s, db := aliasTestService(t)
	_, username := seedAgora366User(t, db, "agora465_none", false)
	if doc := actorDoc(t, s, username); doc["alsoKnownAs"] != nil {
		t.Errorf("alsoKnownAs = %v, want it absent", doc["alsoKnownAs"])
	}
}

// A private profile has to be movable to as well, so its identity-only actor
// carries the aliases. The document still hides everything else.
func TestPrivateActorStillPublishesAliases(t *testing.T) {
	s, db := aliasTestService(t)
	id, username := seedAgora366User(t, db, "agora465_priv", true)
	a := "https://old.example/users/me"
	seedAlias(t, db, id, a)

	doc := actorDoc(t, s, username)
	raw, ok := doc["alsoKnownAs"].([]any)
	if !ok || len(raw) != 1 || raw[0] != a {
		t.Fatalf("alsoKnownAs = %v, want [%s]", doc["alsoKnownAs"], a)
	}
	if doc["summary"] != nil {
		t.Errorf("private actor leaked its bio: %v", doc["summary"])
	}
}

// BroadcastActorUpdate builds its own copy of the actor, so it is checked
// separately: remote servers refresh their cached actor from this Update.
func TestActorUpdateCarriesAliases(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_upd", false)
	a := "https://old.example/users/me"
	seedAlias(t, db, id, a)
	if _, err := db.Exec(`INSERT INTO ap_followers (followed_user_id, follower_actor_url, follower_inbox_url) VALUES ($1, 'https://f.example/users/f', 'https://f.example/inbox')`, id); err != nil {
		t.Fatalf("seed follower: %v", err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, id) })

	s.BroadcastActorUpdate(id)

	var raw []byte
	if err := db.QueryRow(`SELECT activity FROM ap_delivery_queue WHERE actor_user_id = $1 ORDER BY created_at DESC LIMIT 1`, id).Scan(&raw); err != nil {
		t.Skipf("no update was queued (ActivityPub may be off in this setup): %v", err)
	}
	var act struct {
		Object map[string]any `json:"object"`
	}
	if err := json.Unmarshal(raw, &act); err != nil {
		t.Fatal(err)
	}
	aka, _ := act.Object["alsoKnownAs"].([]any)
	if len(aka) != 1 || aka[0] != a {
		t.Fatalf("Update(Person).alsoKnownAs = %v, want [%s]", act.Object["alsoKnownAs"], a)
	}
}

// ── LookupAliasTarget ───────────────────────────────────────────────────────

// fakeRemote serves WebFinger and one actor over TLS, and swaps the package's
// federation client for one that trusts it (the real client refuses loopback
// addresses on purpose, which is tested separately below).
func fakeRemote(t *testing.T, actorType string, check func(r *http.Request)) (host string) {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/webfinger", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Query().Get("resource"), "acct:alice@") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/jrd+json")
		fmt.Fprintf(w, `{"subject":"acct:alice@x","links":[{"rel":"self","type":"application/activity+json","href":"%s/users/alice"}]}`, srv.URL)
	})
	mux.HandleFunc("/users/alice", func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		if !strings.Contains(r.Header.Get("Accept"), "application/activity+json") {
			// What Mastodon does: without the header it answers with HTML.
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html></html>")
			return
		}
		w.Header().Set("Content-Type", "application/activity+json")
		fmt.Fprintf(w, `{"id":"%s/users/alice","type":"%s","preferredUsername":"alice","inbox":"%s/inbox"}`, srv.URL, actorType, srv.URL)
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	orig := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = orig })

	u, _ := url.Parse(srv.URL)
	return u.Host
}

func asAliasError(t *testing.T, err error) *AliasError {
	t.Helper()
	var ae *AliasError
	if !errors.As(err, &ae) {
		t.Fatalf("error = %v (%T), want an *AliasError", err, err)
	}
	return ae
}

func TestLookupAliasTargetAcceptsAPerson(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_look", false)
	sawSignature := false
	host := fakeRemote(t, "Person", func(r *http.Request) { sawSignature = r.Header.Get("Signature") != "" })

	actorURL, handle, err := s.LookupAliasTarget(id, " @alice@"+strings.ToUpper(host)+" ")
	if err != nil {
		t.Fatalf("LookupAliasTarget: %v", err)
	}
	if !strings.HasSuffix(actorURL, "/users/alice") {
		t.Errorf("actorURL = %q", actorURL)
	}
	if want := "alice@" + host; handle != want {
		t.Errorf("handle = %q, want %q", handle, want)
	}
	if !sawSignature {
		t.Error("the actor fetch was not signed, so a server that requires authorized fetch would refuse it")
	}
}

func TestLookupAliasTargetRejectsANonPerson(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_svc", false)
	host := fakeRemote(t, "Service", nil)

	_, _, err := s.LookupAliasTarget(id, "alice@"+host)
	if ae := asAliasError(t, err); !strings.Contains(ae.Msg, "not a person") {
		t.Errorf("message = %q", ae.Msg)
	}
}

func TestLookupAliasTargetReportsAnUnknownAccount(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_unk", false)
	host := fakeRemote(t, "Person", nil)

	_, _, err := s.LookupAliasTarget(id, "nobody@"+host)
	if ae := asAliasError(t, err); !strings.Contains(ae.Msg, "Could not find") {
		t.Errorf("message = %q", ae.Msg)
	}
}

func TestLookupAliasTargetRejectsOwnAccount(t *testing.T) {
	s, db := aliasTestService(t)
	id, username := seedAgora366User(t, db, "agora465_self", false)
	own := s.actorURL(username)

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/webfinger", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"links":[{"rel":"self","type":"application/activity+json","href":"%s"}]}`, own)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	orig := fedHTTPClient
	fedHTTPClient = srv.Client()
	t.Cleanup(func() { fedHTTPClient = orig })
	u, _ := url.Parse(srv.URL)

	_, _, err := s.LookupAliasTarget(id, "me@"+u.Host)
	if ae := asAliasError(t, err); !strings.Contains(ae.Msg, "this account") {
		t.Errorf("message = %q", ae.Msg)
	}
}

func TestLookupAliasTargetRejectsMalformedHandles(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_bad", false)
	for _, typed := range []string{"", "alice", "@alice", "a@b@c.example", "alice@", "@@c.example", "a b@c.example", "a/b@c.example", "alice@localhost", "alice@c.example/path"} {
		if _, _, err := s.LookupAliasTarget(id, typed); err == nil {
			t.Errorf("%q: want an error", typed)
		} else {
			asAliasError(t, err)
		}
	}
}

// The real federation client must refuse an internal address, so a member
// cannot use the lookup to probe the server's own network.
func TestLookupAliasTargetRefusesAnInternalAddress(t *testing.T) {
	s, db := aliasTestService(t)
	id, _ := seedAgora366User(t, db, "agora465_ssrf", false)
	for _, host := range []string{"127.0.0.1:9", "10.0.0.1", "169.254.169.254"} {
		if _, _, err := s.LookupAliasTarget(id, "alice@"+host); err == nil {
			t.Errorf("%s: want a refusal", host)
		}
	}
}
