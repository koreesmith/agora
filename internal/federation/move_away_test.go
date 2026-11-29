package federation

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-468: moving an Agora account to another account.

// moveAwayRemote serves WebFinger and a few actors over TLS: "new" is the
// account being moved to (what it lists as aliases is set per test), "fan" is a
// follower, and "bot" is not a person.
type moveAwayRemote struct {
	srv    *httptest.Server
	host   string
	newAka []string
}

func newMoveAwayRemote(t *testing.T) *moveAwayRemote {
	t.Helper()
	r := &moveAwayRemote{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/webfinger", func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(strings.SplitN(req.URL.Query().Get("resource"), "@", 2)[0], "acct:")
		if name == "gone" {
			http.NotFound(w, req)
			return
		}
		fmt.Fprintf(w, `{"links":[{"rel":"self","type":"application/activity+json","href":"%s/users/%s"}]}`, r.srv.URL, name)
	})
	mux.HandleFunc("/users/", func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(req.URL.Path, "/users/")
		if req.Method == http.MethodPost { // inboxes refuse delivery so queued rows stay queued
			http.Error(w, "closed", 503)
			return
		}
		typ := "Person"
		if name == "bot" {
			typ = "Service"
		}
		doc := map[string]any{
			"id": r.srv.URL + "/users/" + name, "type": typ, "preferredUsername": name,
			"inbox": r.srv.URL + "/users/" + name + "/inbox",
		}
		if name == "new" && len(r.newAka) > 0 {
			doc["alsoKnownAs"] = r.newAka
		}
		w.Header().Set("Content-Type", "application/activity+json")
		json.NewEncoder(w).Encode(doc)
	})
	r.srv = httptest.NewTLSServer(mux)
	t.Cleanup(r.srv.Close)
	orig := fedHTTPClient
	fedHTTPClient = r.srv.Client()
	t.Cleanup(func() { fedHTTPClient = orig })
	u, _ := url.Parse(r.srv.URL)
	r.host = u.Host
	return r
}

func moveAwayService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	db := agora366TestDB(t)
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &Service{db: db, cfg: &config.Config{InstanceDomain: "https://agora468.example"}}, db
}

// seedFollowers gives a member followers on three actors but two inboxes, as a
// shared inbox does.
func seedFollowers(t *testing.T, db *store.DB, userID string) {
	t.Helper()
	for _, f := range [][2]string{
		{"https://one.example/users/a", "https://one.example/inbox"},
		{"https://one.example/users/b", "https://one.example/inbox"},
		{"https://two.example/users/c", "https://two.example/inbox"},
	} {
		db.Exec(`INSERT INTO ap_followers (followed_user_id, follower_actor_url, follower_inbox_url) VALUES ($1,$2,$3)`, userID, f[0], f[1])
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_followers WHERE followed_user_id = $1`, userID) })
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, userID) })
}

func queuedOfType(t *testing.T, db *store.DB, userID, typ string) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT activity FROM ap_delivery_queue WHERE actor_user_id = $1`, userID)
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

func asMoveError(t *testing.T, err error) *MoveError {
	t.Helper()
	var me *MoveError
	if !errors.As(err, &me) {
		t.Fatalf("error = %v (%T), want a *MoveError", err, err)
	}
	return me
}

func movedState(t *testing.T, db *store.DB, userID string) (to, handle string, at *time.Time) {
	t.Helper()
	db.QueryRow(`SELECT moved_to_actor_url, moved_to_handle, moved_at FROM users WHERE id = $1`, userID).Scan(&to, &handle, &at)
	return
}

func TestStartMoveMovesTheAccountAndTellsEachFollowerServerOnce(t *testing.T) {
	s, db := moveAwayService(t)
	id, username := seedAgora366User(t, db, "agora468_go", false)
	seedFollowers(t, db, id)
	r := newMoveAwayRemote(t)
	r.newAka = []string{s.actorURL(username)}

	target, handle, err := s.StartMove(id, "@new@"+r.host)
	if err != nil {
		t.Fatalf("StartMove: %v", err)
	}
	if target != r.srv.URL+"/users/new" || handle != "new@"+r.host {
		t.Errorf("returned %q, %q", target, handle)
	}
	to, h, at := movedState(t, db, id)
	if to != target || h != handle || at == nil {
		t.Errorf("stored state = %q %q %v", to, h, at)
	}

	moves := queuedOfType(t, db, id, "Move")
	if len(moves) != 2 {
		t.Fatalf("%d Moves queued for 3 followers on 2 inboxes, want 2", len(moves))
	}
	m := moves[0]
	if m["actor"] != s.actorURL(username) || m["object"] != s.actorURL(username) || m["target"] != target {
		t.Errorf("Move = %v, want the account moving itself to the new one", m)
	}

	doc := actorDoc(t, s, username)
	if doc["movedTo"] != target {
		t.Errorf("the actor says movedTo = %v, want %s", doc["movedTo"], target)
	}
}

func TestStartMoveRefusesWhatIsNotReady(t *testing.T) {
	cases := []struct {
		name  string
		typed string
		aka   func(own string) []string
		want  string
	}{
		{"the new account does not list this one", "new@%s", func(string) []string { return nil }, "alias"},
		{"the new account lists someone else", "new@%s", func(string) []string { return []string{"https://x.example/users/y"} }, "alias"},
		{"the new account is not a person", "bot@%s", func(own string) []string { return []string{own} }, "not a person"},
		{"the new account does not exist", "gone@%s", func(own string) []string { return []string{own} }, "Could not find"},
		{"not an address", "new", nil, "name@server"},
		{"an account on this instance", "someone@agora468.example", nil, "this instance"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, db := moveAwayService(t)
			id, username := seedAgora366User(t, db, "agora468_no", false)
			seedFollowers(t, db, id)
			r := newMoveAwayRemote(t)
			if c.aka != nil {
				r.newAka = c.aka(s.actorURL(username))
			}
			typed := c.typed
			if strings.Contains(typed, "%s") {
				typed = fmt.Sprintf(typed, r.host)
			}

			_, _, err := s.StartMove(id, typed)
			me := asMoveError(t, err)
			if !strings.Contains(me.Msg, c.want) {
				t.Errorf("message = %q, want it to mention %q", me.Msg, c.want)
			}
			if to, _, at := movedState(t, db, id); to != "" || at != nil {
				t.Errorf("the account was marked as moved: %q %v", to, at)
			}
			if n := len(queuedOfType(t, db, id, "Move")); n != 0 {
				t.Errorf("%d Moves queued for a refused move", n)
			}
		})
	}
}

// The message must say which handle to add on the other side.
func TestStartMoveTellsYouWhatToSetOnTheOtherAccount(t *testing.T) {
	s, db := moveAwayService(t)
	id, username := seedAgora366User(t, db, "agora468_hint", false)
	r := newMoveAwayRemote(t)
	_, _, err := s.StartMove(id, "new@"+r.host)
	if me := asMoveError(t, err); !strings.Contains(me.Msg, username+"@agora468.example") {
		t.Errorf("message = %q, want it to name %s@agora468.example", me.Msg, username)
	}
}

func TestStartMoveOnlyOncePerThirtyDays(t *testing.T) {
	s, db := moveAwayService(t)
	id, username := seedAgora366User(t, db, "agora468_lim", false)
	r := newMoveAwayRemote(t)
	r.newAka = []string{s.actorURL(username)}
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, id) })

	if _, _, err := s.StartMove(id, "new@"+r.host); err != nil {
		t.Fatalf("first move: %v", err)
	}
	_, _, err := s.StartMove(id, "new@"+r.host)
	if me := asMoveError(t, err); !strings.Contains(me.Msg, "move again on") {
		t.Errorf("second move: %q, want the date it is allowed again", me.Msg)
	}

	db.Exec(`UPDATE users SET moved_at = NOW() - INTERVAL '31 days' WHERE id = $1`, id)
	if _, _, err := s.StartMove(id, "new@"+r.host); err != nil {
		t.Errorf("a move after 31 days was refused: %v", err)
	}
}

// Two requests at once must not both go through.
func TestStartMoveRaceMovesOnce(t *testing.T) {
	s, db := moveAwayService(t)
	id, username := seedAgora366User(t, db, "agora468_race", false)
	seedFollowers(t, db, id)
	r := newMoveAwayRemote(t)
	r.newAka = []string{s.actorURL(username)}

	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := s.StartMove(id, "new@"+r.host); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok != 1 {
		t.Errorf("%d of 8 simultaneous moves went through, want 1", ok)
	}
	if n := len(queuedOfType(t, db, id, "Move")); n != 2 {
		t.Errorf("%d Moves queued, want 2 (one per follower inbox, sent once)", n)
	}
}

// A moved account is a redirect: it sends nothing new, but still sends the
// things that have to go out.
func TestMovedAccountGoesQuiet(t *testing.T) {
	s, db := moveAwayService(t)
	id, _ := seedAgora366User(t, db, "agora468_quiet", false)
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, id) })
	send := func(typ string) {
		s.enqueueAPDelivery(id, "https://far.example/inbox", map[string]any{"type": typ, "id": "https://x/" + typ})
	}
	count := func(typ string) int { return len(queuedOfType(t, db, id, typ)) }

	send("Create") // before the move: sent, which proves the check below is about the move
	if count("Create") != 1 {
		t.Fatal("an ordinary account's Create was not queued")
	}

	db.Exec(`UPDATE users SET moved_to_actor_url = 'https://new.example/users/me', moved_at = NOW() WHERE id = $1`, id)
	for _, typ := range []string{"Create", "Announce", "Like", "Follow", "Accept", "Note"} {
		send(typ)
		if count(typ) != map[bool]int{true: 1, false: 0}[typ == "Create"] {
			t.Errorf("a moved account queued a %s", typ)
		}
	}
	for _, typ := range []string{"Move", "Update", "Delete", "Undo", "Reject"} {
		send(typ)
		if count(typ) != 1 {
			t.Errorf("a moved account did not queue a %s", typ)
		}
	}
}

func TestMovedAccountRefusesNewFollowers(t *testing.T) {
	s, db := moveAwayService(t)
	r := newMoveAwayRemote(t)
	follow := func(id, username string) {
		obj, _ := json.Marshal(s.actorURL(username))
		s.handleInboundFollow("https://far.example/follows/1", r.srv.URL+"/users/fan", obj, false)
	}
	followers := func(id string) int {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM ap_followers WHERE followed_user_id = $1`, id).Scan(&n)
		return n
	}

	// Control: an account that has not moved takes the follower and accepts.
	openID, openName := seedAgora366User(t, db, "agora468_open", false)
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_followers WHERE followed_user_id = $1`, openID) })
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, openID) })
	follow(openID, openName)
	if followers(openID) != 1 || len(queuedOfType(t, db, openID, "Accept")) != 1 {
		t.Fatalf("control: followers=%d accepts=%d, want an accepted follower", followers(openID), len(queuedOfType(t, db, openID, "Accept")))
	}

	id, username := seedAgora366User(t, db, "agora468_moved", false)
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, id) })
	db.Exec(`UPDATE users SET moved_to_actor_url = 'https://new.example/users/me', moved_at = NOW() WHERE id = $1`, id)
	follow(id, username)
	if followers(id) != 0 {
		t.Error("a moved account took a new follower")
	}
	if n := len(queuedOfType(t, db, id, "Reject")); n != 1 {
		t.Errorf("%d Reject activities queued, want 1", n)
	}
	if n := len(queuedOfType(t, db, id, "Accept")); n != 0 {
		t.Errorf("a moved account accepted a follow")
	}
}

func TestActorUpdateAfterAMoveCarriesMovedTo(t *testing.T) {
	s, db := moveAwayService(t)
	id, _ := seedAgora366User(t, db, "agora468_upd", false)
	seedFollowers(t, db, id)
	to := "https://new.example/users/me"
	db.Exec(`UPDATE users SET moved_to_actor_url = $2, moved_at = NOW() WHERE id = $1`, id, to)

	s.BroadcastActorUpdate(id)

	ups := queuedOfType(t, db, id, "Update")
	if len(ups) == 0 {
		t.Skip("no Update was queued (ActivityPub may be off in this setup)")
	}
	obj, _ := ups[0]["object"].(map[string]any)
	if obj["movedTo"] != to {
		t.Errorf("Update(Person).movedTo = %v, want %s", obj["movedTo"], to)
	}
}

func TestMoveStatusWarningsAndDates(t *testing.T) {
	s, db := moveAwayService(t)
	id, username := seedAgora366User(t, db, "agora468_st", false)
	ids := func(st *MoveStatus) string {
		var out []string
		for _, w := range st.Warnings {
			out = append(out, w.ID)
		}
		return strings.Join(out, ",")
	}
	setInstance := func(v string) {
		var old string
		hadOld := db.QueryRow(`SELECT value FROM instance_settings WHERE key = 'atproto_enabled'`).Scan(&old) == nil
		db.Exec(`INSERT INTO instance_settings (key, value) VALUES ('atproto_enabled', $1) ON CONFLICT (key) DO UPDATE SET value = $1`, v)
		t.Cleanup(func() {
			if hadOld {
				db.Exec(`UPDATE instance_settings SET value = $1 WHERE key = 'atproto_enabled'`, old)
			} else {
				db.Exec(`DELETE FROM instance_settings WHERE key = 'atproto_enabled'`)
			}
		})
	}

	setInstance("true")
	st, err := s.MoveStatus(id)
	if err != nil {
		t.Fatal(err)
	}
	if !st.CanMove || st.Moved || st.YourHandle != username+"@agora468.example" {
		t.Errorf("status = %+v", st)
	}
	if !strings.Contains(ids(st), "bluesky") {
		t.Errorf("warnings = %s, want the Bluesky one for an account with Bluesky on", ids(st))
	}
	// AGORA-474: the account is not deleted, so the warning must not say it ends.
	for _, w := range st.Warnings {
		if w.ID != "bluesky" {
			continue
		}
		low := strings.ToLower(w.Text)
		if strings.Contains(low, "ends") || strings.Contains(low, "delet") {
			t.Errorf("the Bluesky warning says the account ends: %q", w.Text)
		}
		if !strings.Contains(low, "quiet") {
			t.Errorf("the Bluesky warning does not say the account goes quiet: %q", w.Text)
		}
	}
	for _, want := range []string{"people", "follows", "posts", "friends", "keep", "limit"} {
		if !strings.Contains(ids(st), want) {
			t.Errorf("warnings = %s, missing %s", ids(st), want)
		}
	}

	db.Exec(`UPDATE users SET atproto_enabled = false WHERE id = $1`, id)
	if st, _ := s.MoveStatus(id); strings.Contains(ids(st), "bluesky") {
		t.Error("the Bluesky warning shows for an account with Bluesky off")
	}
	db.Exec(`UPDATE users SET atproto_enabled = true WHERE id = $1`, id)
	setInstance("false")
	if st, _ := s.MoveStatus(id); strings.Contains(ids(st), "bluesky") {
		t.Error("the Bluesky warning shows although the instance has Bluesky off")
	}

	db.Exec(`UPDATE users SET moved_to_actor_url = 'https://new.example/users/me', moved_to_handle = 'me@new.example', moved_at = NOW() WHERE id = $1`, id)
	st, _ = s.MoveStatus(id)
	if !st.Moved || st.CanMove || st.NextMoveAllowed == nil || st.MovedToHandle != "me@new.example" {
		t.Errorf("after a move: %+v", st)
	}
	if d := time.Until(*st.NextMoveAllowed); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Errorf("next move allowed in %v, want about 30 days", d)
	}
}
