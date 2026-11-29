package federation

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/ctxkeys"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-467.

// ── Parsing ─────────────────────────────────────────────────────────────────

func TestParseFollowCSVModernExport(t *testing.T) {
	in := "Account address,Show boosts,Notify on new posts,Languages\r\n" +
		"alice@one.example,true,true,\r\n" +
		"bob@two.example,false,false,\"en, fr\"\r\n"
	got, err := parseFollowCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].acct != "alice@one.example" || !got[0].notify || got[1].acct != "bob@two.example" || got[1].notify {
		t.Errorf("got %+v", got)
	}
}

// Older exports have no header row and only addresses.
func TestParseFollowCSVWithoutAHeader(t *testing.T) {
	got, err := parseFollowCSV(strings.NewReader("alice@one.example\nbob@two.example\n"))
	if err != nil || len(got) != 2 || got[0].acct != "alice@one.example" {
		t.Fatalf("got %+v, err %v", got, err)
	}
}

func TestParseFollowCSVToleratesWhatServersSend(t *testing.T) {
	in := "\xef\xbb\xbfAccount address\n  @Alice@One.Example  \n\nbob@two.example,true\n"
	got, err := parseFollowCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].acct != "Alice@one.example" || got[1].acct != "bob@two.example" {
		t.Errorf("got %+v", got)
	}
}

func TestParseFollowCSVKeepsBadLinesAndDropsDuplicates(t *testing.T) {
	in := "Account address\nalice@one.example\nnot an address\nALICE@ONE.EXAMPLE\nbob@two.example\n"
	got, err := parseFollowCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d entries %+v, want 3", len(got), got)
	}
	if got[1].result != importInvalid || got[1].acct != "not an address" {
		t.Errorf("bad line = %+v, want it kept as invalid", got[1])
	}
}

func TestParseFollowCSVRefusesOtherKindsOfFile(t *testing.T) {
	for name, in := range map[string]string{
		"a lists export":   "List name,Account address\nfriends,alice@one.example\n",
		"a blocked domain": "#domain\nbad.example\n",
		"bookmarks":        "#uri\nhttps://one.example/p/1\n",
		"empty":            "",
		"header only":      "Account address,Show boosts\n",
	} {
		if _, err := parseFollowCSV(strings.NewReader(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseFollowCSVLimits(t *testing.T) {
	var b strings.Builder
	b.WriteString("Account address\n")
	for i := 0; i <= maxFollowImportRows; i++ {
		fmt.Fprintf(&b, "u%d@one.example\n", i)
	}
	if _, err := parseFollowCSV(strings.NewReader(b.String())); err == nil {
		t.Error("a file over the row limit was accepted")
	}
	if _, err := parseFollowCSV(strings.NewReader(strings.Repeat("a", maxFollowImportBytes+10))); err == nil {
		t.Error("a file over the size limit was accepted")
	}
}

// ── Export ──────────────────────────────────────────────────────────────────

func importTestService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	db := agora366TestDB(t)
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &Service{db: db, cfg: &config.Config{InstanceDomain: "https://agora467.example"}}, db
}

func asMember(userID string, r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxkeys.UserID, userID))
}

func TestExportFollowingIsMastodonFormatAndRoundTrips(t *testing.T) {
	s, db := importTestService(t)
	member, _ := seedAgora366User(t, db, "agora467_exp", false)
	add := func(actor string, accepted, notify bool) {
		db.Exec(`INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted, notify) VALUES ($1,$2,$2,$3,$4)`,
			member, actor, accepted, notify)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1`, member) })
	add("https://one.example/users/alice", true, true)
	add("https://two.example/@bob", true, false)            // a profile address of the other common shape
	add("https://three.example/users/locked", false, false) // still waiting for approval
	// A cached profile gives the account's own name.
	db.Exec(`INSERT INTO users (username,email,password_hash,is_remote,remote_instance,ap_actor_url) VALUES ('alice@one.example','alice@one.example','',true,'one.example','https://one.example/users/alice') ON CONFLICT DO NOTHING`)
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE ap_actor_url = 'https://one.example/users/alice'`) })

	w := httptest.NewRecorder()
	s.ExportFollowing(w, asMember(member, httptest.NewRequest("GET", "/federation/following/export", nil)))

	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "following_accounts.csv") {
		t.Fatalf("status %d, headers %v", w.Code, w.Header())
	}
	recs, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(recs[0], ",") != "Account address,Show boosts,Notify on new posts,Languages" {
		t.Errorf("header = %v", recs[0])
	}
	if len(recs) != 3 || recs[1][0] != "alice@one.example" || recs[1][2] != "true" || recs[2][0] != "bob@two.example" || recs[2][2] != "false" {
		t.Errorf("rows = %v, want alice and bob only (the pending request is left out)", recs[1:])
	}

	back, err := parseFollowCSV(strings.NewReader(w.Body.String()))
	if err != nil || len(back) != 2 || !back[0].notify {
		t.Errorf("the export did not read back: %+v, %v", back, err)
	}
}

// ── Import ──────────────────────────────────────────────────────────────────

// importRemote serves WebFinger and actors for any name over TLS: "locked"
// asks for approval, "gone" does not exist, "me" answers with the member's own
// actor URL.
type importRemote struct {
	srv  *httptest.Server
	host string
	own  string
}

func newImportRemote(t *testing.T, ownActor string) *importRemote {
	t.Helper()
	r := &importRemote{own: ownActor}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/webfinger", func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(strings.SplitN(req.URL.Query().Get("resource"), "@", 2)[0], "acct:")
		if name == "gone" {
			http.NotFound(w, req)
			return
		}
		href := r.srv.URL + "/users/" + name
		if name == "me" {
			href = r.own
		}
		fmt.Fprintf(w, `{"links":[{"rel":"self","type":"application/activity+json","href":"%s"}]}`, href)
	})
	mux.HandleFunc("/users/", func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(req.URL.Path, "/users/")
		// Deliveries to an inbox are refused, so a queued Follow stays queued
		// for the test to count instead of racing the queue worker.
		if req.Method == http.MethodPost {
			http.Error(w, "inbox closed", 503)
			return
		}
		if name == "broken" {
			http.Error(w, "nope", 500)
			return
		}
		w.Header().Set("Content-Type", "application/activity+json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": r.srv.URL + "/users/" + name, "type": "Person", "preferredUsername": name,
			"inbox": r.srv.URL + "/users/" + name + "/inbox", "manuallyApprovesFollowers": name == "locked",
		})
	})
	r.srv = httptest.NewTLSServer(mux)
	t.Cleanup(r.srv.Close)
	orig := fedHTTPClient
	fedHTTPClient = r.srv.Client()
	t.Cleanup(func() { fedHTTPClient = orig })
	u, _ := url.Parse(r.srv.URL)
	r.host = u.Host
	followImportPace = 0
	t.Cleanup(func() { followImportPace = 300 * time.Millisecond })
	return r
}

func upload(t *testing.T, s *Service, userID, csvText string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "following_accounts.csv")
	fw.Write([]byte(csvText))
	mw.Close()
	req := httptest.NewRequest("POST", "/federation/following/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.ImportFollowing(w, asMember(userID, req))
	return w
}

type importReport struct {
	Import *struct {
		Running  bool           `json:"running"`
		Total    int            `json:"total"`
		Counts   map[string]int `json:"counts"`
		Requests []struct {
			Acct string `json:"acct"`
		} `json:"requested"`
		Problems []struct {
			Acct   string `json:"acct"`
			Result string `json:"result"`
			Detail string `json:"detail"`
		} `json:"problems"`
	} `json:"import"`
}

func report(t *testing.T, s *Service, userID string) importReport {
	t.Helper()
	w := httptest.NewRecorder()
	s.ImportFollowingStatus(w, asMember(userID, httptest.NewRequest("GET", "/federation/following/import", nil)))
	var out importReport
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("report: %v: %s", err, w.Body.String())
	}
	return out
}

func waitUntilDone(t *testing.T, s *Service, userID string) importReport {
	t.Helper()
	for i := 0; i < 400; i++ {
		if rep := report(t, s, userID); rep.Import != nil && !rep.Import.Running {
			return rep
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("the import did not finish")
	return importReport{}
}

func TestImportFollowsEveryKindOfLine(t *testing.T) {
	s, db := importTestService(t)
	member, username := seedAgora366User(t, db, "agora467_imp", false)
	r := newImportRemote(t, "")
	r.own = s.actorURL(username)
	t.Cleanup(func() {
		db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1`, member)
		db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, member)
		db.Exec(`DELETE FROM users WHERE ap_actor_url LIKE $1`, r.srv.URL+"%")
	})

	// bob is followed already, carl is blocked.
	bobURL, carlURL := r.srv.URL+"/users/bob", r.srv.URL+"/users/carl"
	db.Exec(`INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted) VALUES ($1,$2,$2,true)`, member, bobURL)
	var carl string
	db.QueryRow(`INSERT INTO users (username,email,password_hash,is_remote,remote_instance,ap_actor_url) VALUES ($1,$1,'',true,'x',$2) RETURNING id`,
		"carl@"+r.host, carlURL).Scan(&carl)
	db.Exec(`INSERT INTO blocks (blocker_id, blocked_id) VALUES ($1,$2)`, member, carl)

	csvText := "Account address,Show boosts,Notify on new posts,Languages\n" +
		"alice@" + r.host + ",true,true,\n" + // followed, with notifications
		"locked@" + r.host + ",true,false,\n" + // waits for approval
		"gone@" + r.host + ",true,false,\n" + // does not exist
		"broken@" + r.host + ",true,false,\n" + // its profile cannot be read
		"bob@" + r.host + ",true,false,\n" + // already followed
		"carl@" + r.host + ",true,false,\n" + // blocked
		"me@" + r.host + ",true,false,\n" + // the member's own account
		"someone@agora467.example,true,false,\n" + // this instance
		"not an address\n" +
		"alice@" + r.host + ",true,true,\n" // a repeat
	w := upload(t, s, member, csvText)
	if w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	rep := waitUntilDone(t, s, member)

	want := map[string]int{importFollowed: 1, importRequested: 1, importNotFound: 2, importAlready: 1, importSkipped: 3, importInvalid: 1}
	for k, v := range want {
		if rep.Import.Counts[k] != v {
			t.Errorf("counts[%s] = %d, want %d (all: %v)", k, rep.Import.Counts[k], v, rep.Import.Counts)
		}
	}
	if rep.Import.Total != 9 {
		t.Errorf("total = %d, want 9 (the repeat is dropped)", rep.Import.Total)
	}
	if len(rep.Import.Requests) != 1 || !strings.HasPrefix(rep.Import.Requests[0].Acct, "locked@") {
		t.Errorf("requested = %+v", rep.Import.Requests)
	}

	var accepted, notify bool
	if err := db.QueryRow(`SELECT accepted, notify FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, member, r.srv.URL+"/users/alice").Scan(&accepted, &notify); err != nil || !accepted || !notify {
		t.Errorf("alice: accepted=%v notify=%v err=%v, want followed with notifications on", accepted, notify, err)
	}
	if err := db.QueryRow(`SELECT accepted FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, member, r.srv.URL+"/users/locked").Scan(&accepted); err != nil || accepted {
		t.Errorf("locked: accepted=%v err=%v, want a pending request", accepted, err)
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url IN ($2, $3)`, member, carlURL, r.srv.URL+"/users/gone").Scan(&n)
	if n != 0 {
		t.Errorf("%d follows made of a blocked or missing account", n)
	}
	var queued int
	db.QueryRow(`SELECT COUNT(*) FROM ap_delivery_queue WHERE actor_user_id = $1 AND activity->>'type' = 'Follow'`, member).Scan(&queued)
	if queued != 2 {
		t.Errorf("%d Follow activities queued, want 2 (alice and locked)", queued)
	}
	if len(rep.Import.Problems) != 6 {
		t.Errorf("%d problems reported, want 6: %+v", len(rep.Import.Problems), rep.Import.Problems)
	}
}

func TestImportRefusesASecondWhileOneIsRunning(t *testing.T) {
	s, db := importTestService(t)
	member, _ := seedAgora366User(t, db, "agora467_busy", false)
	db.Exec(`INSERT INTO follow_imports (user_id) VALUES ($1)`, member)
	if w := upload(t, s, member, "Account address\nalice@one.example\n"); w.Code != 409 {
		t.Errorf("a second upload: %d, want 409", w.Code)
	}
}

func TestImportRejectsAnUnusableFile(t *testing.T) {
	s, db := importTestService(t)
	member, _ := seedAgora366User(t, db, "agora467_bad", false)
	for name, in := range map[string]string{"another export": "#domain\nbad.example\n", "empty": ""} {
		if w := upload(t, s, member, in); w.Code != 400 {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if rep := report(t, s, member); rep.Import != nil {
		t.Error("a refused file left an import behind")
	}
}

// A restart in the middle of an import must not lose the rest of it.
func TestInterruptedImportResumes(t *testing.T) {
	s, db := importTestService(t)
	member, _ := seedAgora366User(t, db, "agora467_resume", false)
	r := newImportRemote(t, "")
	t.Cleanup(func() {
		db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1`, member)
		db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, member)
		db.Exec(`DELETE FROM users WHERE ap_actor_url LIKE $1`, r.srv.URL+"%")
	})
	var id string
	db.QueryRow(`INSERT INTO follow_imports (user_id) VALUES ($1) RETURNING id`, member).Scan(&id)
	db.Exec(`INSERT INTO follow_import_rows (import_id, position, acct, result) VALUES ($1,0,$2,'followed'), ($1,1,$3,'queued'), ($1,2,$4,'queued')`,
		id, "done@"+r.host, "alice@"+r.host, "gone@"+r.host)

	s.resumeFollowImports()
	rep := waitUntilDone(t, s, member)

	if rep.Import.Counts[importFollowed] != 2 || rep.Import.Counts[importNotFound] != 1 || rep.Import.Counts[importQueued] != 0 {
		t.Errorf("counts = %v, want the earlier result kept and the two queued rows worked", rep.Import.Counts)
	}
}

func TestImportReportsAreOwnedByTheMember(t *testing.T) {
	s, db := importTestService(t)
	a, _ := seedAgora366User(t, db, "agora467_oa", false)
	b, _ := seedAgora366User(t, db, "agora467_ob", false)
	db.Exec(`INSERT INTO follow_imports (user_id, finished_at) VALUES ($1, NOW())`, a)
	if rep := report(t, s, b); rep.Import != nil {
		t.Errorf("another member's import is visible: %+v", rep.Import)
	}
	if rep := report(t, s, a); rep.Import == nil {
		t.Error("the owner cannot see their own import")
	}
}

// ── Following one account still works after the shared helper was extracted ──

func TestFollowFediverseAccountStillAnswersAsBefore(t *testing.T) {
	s, db := importTestService(t)
	member, _ := seedAgora366User(t, db, "agora467_f", false)
	r := newImportRemote(t, "")
	t.Cleanup(func() {
		db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1`, member)
		db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, member)
		db.Exec(`DELETE FROM users WHERE ap_actor_url LIKE $1`, r.srv.URL+"%")
	})
	post := func(actor string) (int, map[string]any) {
		b, _ := json.Marshal(map[string]string{"actor_url": actor})
		w := httptest.NewRecorder()
		s.FollowFediverseAccount(w, asMember(member, httptest.NewRequest("POST", "/federation/follow", bytes.NewReader(b))))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, out := post(r.srv.URL + "/users/alice"); code != 201 || out["accepted"] != true {
		t.Errorf("open account: %d %v, want 201 accepted", code, out)
	}
	if code, out := post(r.srv.URL + "/users/locked"); code != 201 || out["accepted"] != false {
		t.Errorf("locked account: %d %v, want 201 not accepted", code, out)
	}
	if code, _ := post("http://insecure.example/users/x"); code != 400 {
		t.Errorf("non-https: %d, want 400", code)
	}
	if code, _ := post(""); code != 400 {
		t.Errorf("no actor_url: %d, want 400", code)
	}
	if code, _ := post(r.srv.URL + "/users/broken"); code != 404 {
		t.Errorf("unreadable account: %d, want 404", code)
	}
	db.Exec(`INSERT INTO instance_bans (instance) VALUES ($1) ON CONFLICT DO NOTHING`, r.host)
	t.Cleanup(func() { db.Exec(`DELETE FROM instance_bans WHERE instance = $1`, r.host) })
	if code, _ := post(r.srv.URL + "/users/carl"); code != 403 {
		t.Errorf("blocked instance: %d, want 403", code)
	}
}
