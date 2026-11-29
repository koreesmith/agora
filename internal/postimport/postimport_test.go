package postimport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agora-social/agora/internal/ctxkeys"
	"github.com/agora-social/agora/internal/media"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-470.

// ── Fixtures ────────────────────────────────────────────────────────────────

func testDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open("postgres://agora:agora@localhost:15433/agora_test?sslmode=disable")
	if err != nil {
		t.Skipf("skipping: agora-postgres-test not reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// fakeImages stores nothing and hands back a numbered address, so a test can
// see which pictures were kept without running the real processing.
type fakeImages struct{ n atomic.Int32 }

func (f *fakeImages) SaveImageBytes(data []byte, name, category string) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty")
	}
	return fmt.Sprintf("/uploads/%s/fake-%d.jpg", category, f.n.Add(1)), nil
}

type fakeTags struct {
	mu   sync.Mutex
	seen map[string]string
}

func (f *fakeTags) IndexHashtags(postID, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen[postID] = content
}

func newTestService(t *testing.T) (*Service, *store.DB, *fakeTags, string) {
	t.Helper()
	db := testDB(t)
	rowPace = 0
	t.Cleanup(func() { rowPace = 20 * time.Millisecond })
	tags := &fakeTags{seen: map[string]string{}}
	dir := t.TempDir()
	return NewService(db, &fakeImages{}, tags, dir), db, tags, dir
}

func seedUser(t *testing.T, db *store.DB, tag string) string {
	t.Helper()
	var id string
	name := fmt.Sprintf("pi470_%s_%d", tag, time.Now().UnixNano())
	if err := db.QueryRow(`INSERT INTO users (username, email, password_hash) VALUES ($1, $1, 'x') RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = $1`, id) })
	return id
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	for x := 0; x < 12; x++ {
		for y := 0; y < 12; y++ {
			img.Set(x, y, color.RGBA{uint8(x * 20), uint8(y * 20), 128, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// note builds one Create activity. to is who it is addressed to.
func note(id, published, html string, opts ...func(map[string]any)) map[string]any {
	obj := map[string]any{
		"id": id, "type": "Note", "published": published, "content": html,
		"inReplyTo": nil, "summary": nil, "to": []string{activityPublic},
	}
	for _, o := range opts {
		o(obj)
	}
	return map[string]any{
		"id": id + "/activity", "type": "Create", "to": obj["to"], "object": obj,
	}
}

func withSummary(s string) func(map[string]any) { return func(o map[string]any) { o["summary"] = s } }
func withReply(o map[string]any)                { o["inReplyTo"] = "https://other.example/statuses/1" }
func withType(tp string) func(map[string]any)   { return func(o map[string]any) { o["type"] = tp } }
func unlisted(o map[string]any) {
	o["to"] = []string{"https://x.example/users/me/followers"}
	o["cc"] = []string{activityPublic}
}
func withAttach(files ...[3]string) func(map[string]any) { // path, mediaType, alt
	return func(o map[string]any) {
		var a []map[string]any
		for _, f := range files {
			a = append(a, map[string]any{"type": "Document", "mediaType": f[1], "url": "/media_attachments/" + f[0], "name": f[2]})
		}
		o["attachment"] = a
	}
}

func outbox(items ...any) []byte {
	b, _ := json.Marshal(map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams", "id": "outbox.json", "type": "OrderedCollection",
		"totalItems": len(items), "orderedItems": items,
	})
	return b
}

type tarFile struct {
	name string
	data []byte
	link string // for a symlink
}

func tarGz(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data))}
		if f.link != "" {
			h = &tar.Header{Name: f.name, Typeflag: tar.TypeSymlink, Linkname: f.link}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if f.link == "" {
			tw.Write(f.data)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func upload(t *testing.T, s *Service, userID string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "archive.tar.gz")
	fw.Write(data)
	mw.Close()
	req := httptest.NewRequest("POST", "/users/me/post-import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req = req.WithContext(context.WithValue(req.Context(), ctxkeys.UserID, userID))
	w := httptest.NewRecorder()
	s.Upload(w, req)
	return w
}

type report struct {
	Import *struct {
		Status   string         `json:"status"`
		Running  bool           `json:"running"`
		Message  string         `json:"message"`
		Total    int            `json:"total"`
		Counts   map[string]int `json:"counts"`
		LeftOut  map[string]int `json:"left_out"`
		Problems []struct {
			Source string `json:"source"`
			Result string `json:"result"`
			Detail string `json:"detail"`
		} `json:"problems"`
	} `json:"import"`
}

func status(t *testing.T, s *Service, userID string) report {
	t.Helper()
	req := httptest.NewRequest("GET", "/users/me/post-import", nil).
		WithContext(context.WithValue(context.Background(), ctxkeys.UserID, userID))
	w := httptest.NewRecorder()
	s.Status(w, req)
	var r report
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("report: %v: %s", err, w.Body.String())
	}
	return r
}

func waitDone(t *testing.T, s *Service, userID string) report {
	t.Helper()
	for i := 0; i < 600; i++ {
		if r := status(t, s, userID); r.Import != nil && !r.Import.Running {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the import did not finish")
	return report{}
}

func postCount(t *testing.T, db *store.DB, userID string) int {
	t.Helper()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM posts WHERE author_id = $1`, userID).Scan(&n)
	return n
}

// ── Reading an archive ──────────────────────────────────────────────────────

func TestParseOutboxKeepsOwnPublicPostsAndCountsTheRest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "outbox.json")
	os.WriteFile(path, outbox(
		note("https://o.example/statuses/1", "2022-01-02T03:04:05Z", "<p>kept</p>"),
		note("https://o.example/statuses/2", "2022-01-02T03:04:05Z", "<p>a reply</p>", withReply),
		note("https://o.example/statuses/3", "2022-01-02T03:04:05Z", "<p>unlisted</p>", unlisted),
		note("https://o.example/statuses/4", "2022-01-02T03:04:05Z", "<p>poll</p>", withType("Question")),
		map[string]any{"id": "b", "type": "Announce", "object": "https://o.example/statuses/9"},
		map[string]any{"id": "x", "type": "Like"},
	), 0o644)

	var kept []post
	left := map[string]int{}
	if err := parseOutbox(path, func(p post) error { kept = append(kept, p); return nil }, func(r string) { left[r]++ }); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].SourceID != "https://o.example/statuses/1" || kept[0].ContentHTML != "<p>kept</p>" {
		t.Errorf("kept %+v, want only the first", kept)
	}
	for reason, n := range map[string]int{"reply": 1, "not public": 1, "poll": 1, "boost": 1} {
		if left[reason] != n {
			t.Errorf("left out %q = %d, want %d (all: %v)", reason, left[reason], n, left)
		}
	}
}

func TestMediaPathAndTheAddressesServersUse(t *testing.T) {
	for in, want := range map[string]string{
		"/media_attachments/files/109/abc/original/x.jpg":              "files/109/abc/original/x.jpg",
		"media_attachments/files/109/x.jpg":                            "files/109/x.jpg",
		"https://o.example/system/media_attachments/files/1/x.png?x=1": "files/1/x.png",
		"/media_attachments/files/1/a%20b.png":                         "files/1/a b.png",
		"https://o.example/somewhere/else.png":                         "",
		"":                                                             "",
	} {
		if got := mediaPath(in); got != want {
			t.Errorf("mediaPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSafeJoinRefusesAnythingOutsideTheFolder(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"", "..", "../x", "a/../../x", "/etc/passwd/../../..", "a/../.."} {
		if dest, ok := safeJoin(root, bad); ok && !strings.HasPrefix(dest, root) {
			t.Errorf("safeJoin(%q) = %q, outside the folder", bad, dest)
		}
	}
	if dest, ok := safeJoin(root, "files/1/x.png"); !ok || dest != filepath.Join(root, "files", "1", "x.png") {
		t.Errorf("a normal path: %q %v", dest, ok)
	}
}

func TestExtractNeverWritesOutsideItsFolderOrFollowsLinks(t *testing.T) {
	work := t.TempDir()
	dir := filepath.Join(work, "stage")
	os.MkdirAll(dir, 0o755)
	archive := filepath.Join(work, "a.tar.gz")
	os.WriteFile(archive, tarGz(t,
		tarFile{name: "outbox.json", data: outbox()},
		tarFile{name: "media_attachments/../../escape.txt", data: []byte("x")},
		tarFile{name: "media_attachments/files/../../../escape2.txt", data: []byte("x")},
		tarFile{name: "media_attachments/files/link", link: "/etc/passwd"},
		tarFile{name: "media_attachments/files/ok.png", data: []byte("png")},
		tarFile{name: "likes.json", data: []byte("[]")},
	), 0o644)

	if err := extractArchive(archive, dir); err != nil {
		t.Fatalf("extract: %v", err)
	}
	for _, escaped := range []string{filepath.Join(work, "escape.txt"), filepath.Join(work, "escape2.txt"), filepath.Join(dir, "escape.txt")} {
		if _, err := os.Stat(escaped); err == nil {
			t.Errorf("%s was written outside the media folder", escaped)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "media", "files", "link")); err == nil {
		t.Error("a symlink in the archive was extracted")
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "files", "ok.png")); err != nil {
		t.Errorf("a normal media file was not extracted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "likes.json")); err == nil {
		t.Error("a file the import does not need was kept")
	}
}

func TestExtractRejectsWhatIsNotAnArchive(t *testing.T) {
	work := t.TempDir()
	for name, data := range map[string][]byte{
		"random bytes": []byte("this is not an archive at all"),
		"empty":        {},
		"gzip but no tar": func() []byte {
			var b bytes.Buffer
			g := gzip.NewWriter(&b)
			g.Write([]byte("hello"))
			g.Close()
			return b.Bytes()
		}(),
		"tar without an outbox": tarGz(t, tarFile{name: "actor.json", data: []byte("{}")}),
	} {
		dir := filepath.Join(work, strings.ReplaceAll(name, " ", "_"))
		os.MkdirAll(dir, 0o755)
		p := filepath.Join(dir, "a")
		os.WriteFile(p, data, 0o644)
		if err := extractArchive(p, dir); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// ── The import ──────────────────────────────────────────────────────────────

func TestImportCreatesQuietPublicPostsWithTheirOldDates(t *testing.T) {
	s, db, tags, _ := newTestService(t)
	userID := seedUser(t, db, "full")
	// Somebody who would be told about a new post if this were one.
	friend := seedUser(t, db, "friend")
	db.Exec(`INSERT INTO friendships (requester_id, addressee_id, status) VALUES ($1, $2, 'accepted')`, friend, userID)
	db.Exec(`INSERT INTO ap_followers (followed_user_id, follower_actor_url, follower_inbox_url) VALUES ($1, 'https://f.example/u/f', 'https://f.example/inbox')`, userID)
	t.Cleanup(func() {
		db.Exec(`DELETE FROM ap_followers WHERE followed_user_id = $1`, userID)
		db.Exec(`DELETE FROM friendships WHERE requester_id = $1`, friend)
	})

	img := pngBytes(t)
	data := tarGz(t,
		tarFile{name: "outbox.json", data: outbox(
			note("https://o.example/statuses/1", "2019-03-04T05:06:07Z", `<p>Hello <a href="https://x.example/t/go">#go</a> world</p>`),
			note("https://o.example/statuses/2", "2020-05-06T07:08:09Z", "<p>two pictures</p>", withSummary("a warning"),
				withAttach([3]string{"files/1/a.png", "image/png", "first alt"}, [3]string{"files/1/b.png", "image/png", "second alt"})),
			note("https://o.example/statuses/3", "2021-01-01T00:00:00Z", "", withAttach([3]string{"files/2/v.mp4", "video/mp4", ""})),
			note("https://o.example/statuses/4", "2021-02-01T00:00:00Z", "<p>text and a video</p>", withAttach([3]string{"files/2/v.mp4", "video/mp4", ""})),
			note("https://o.example/statuses/5", "2021-03-01T00:00:00Z", "<p>a missing picture</p>", withAttach([3]string{"files/9/gone.png", "image/png", ""})),
			note("https://o.example/statuses/6", "not a date", "<p>bad date</p>"),
			note("https://o.example/statuses/7", "2021-04-01T00:00:00Z", "<p>a reply</p>", withReply),
			map[string]any{"id": "b1", "type": "Announce", "object": "https://o.example/statuses/99"},
		)},
		tarFile{name: "media_attachments/files/1/a.png", data: img},
		tarFile{name: "media_attachments/files/1/b.png", data: img},
	)

	w := upload(t, s, userID, data)
	if w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	rep := waitDone(t, s, userID)
	if rep.Import.Status != "done" {
		t.Fatalf("status %q: %s", rep.Import.Status, rep.Import.Message)
	}
	c := rep.Import.Counts
	if c[resImported] != 4 || c[resSkipped] != 1 || c[resFailed] != 1 {
		t.Errorf("counts %v, want 4 imported (1, 2, 4 and 5), 1 skipped (the video only) and 1 failed (the bad date)", c)
	}
	if rep.Import.LeftOut["reply"] != 1 || rep.Import.LeftOut["boost"] != 1 {
		t.Errorf("left out %v, want the reply and the boost", rep.Import.LeftOut)
	}
	if n := postCount(t, db, userID); n != 4 {
		t.Fatalf("%d posts created, want 4", n)
	}

	var content, cw, imageURL, imageAlt, visibility string
	var created time.Time
	var fedAP, fedAT bool
	var id string
	if err := db.QueryRow(`SELECT id, content, content_warning, image_url, image_alt, visibility, created_at, federate_ap, federate_atproto
		FROM posts WHERE author_id = $1 AND import_source_id = 'https://o.example/statuses/2'`, userID).
		Scan(&id, &content, &cw, &imageURL, &imageAlt, &visibility, &created, &fedAP, &fedAT); err != nil {
		t.Fatal(err)
	}
	if content != "two pictures" || cw != "a warning" || visibility != "public" || imageAlt != "first alt" || imageURL == "" {
		t.Errorf("post 2 = %q cw=%q vis=%q alt=%q image=%q", content, cw, visibility, imageAlt, imageURL)
	}
	if !created.Equal(time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)) {
		t.Errorf("created_at = %v, want the original date", created)
	}
	if fedAP || fedAT {
		t.Error("an imported post is marked to federate")
	}
	var photos int
	db.QueryRow(`SELECT COUNT(*) FROM post_photos WHERE post_id = $1`, id).Scan(&photos)
	if photos != 2 {
		t.Errorf("%d photos on the two-picture post, want 2", photos)
	}

	var first string
	db.QueryRow(`SELECT content FROM posts WHERE author_id = $1 AND import_source_id = 'https://o.example/statuses/1'`, userID).Scan(&first)
	if !strings.Contains(first, "Hello") || strings.Contains(first, "<p>") {
		t.Errorf("post 1 content = %q, want plain text", first)
	}
	if len(tags.seen) != 4 {
		t.Errorf("%d posts had their hashtags indexed, want 4", len(tags.seen))
	}

	// The notes: a video is not imported, a missing picture is said so.
	var d4, d5 string
	db.QueryRow(`SELECT detail FROM post_import_rows pr JOIN post_imports pi ON pi.id = pr.import_id WHERE pi.user_id = $1 AND pr.source_id = 'https://o.example/statuses/4'`, userID).Scan(&d4)
	db.QueryRow(`SELECT detail FROM post_import_rows pr JOIN post_imports pi ON pi.id = pr.import_id WHERE pi.user_id = $1 AND pr.source_id = 'https://o.example/statuses/5'`, userID).Scan(&d5)
	if !strings.Contains(d4, "not imported") || !strings.Contains(d5, "missing") {
		t.Errorf("notes = %q, %q", d4, d5)
	}

	// Nothing was announced: no delivery to followers, nobody notified.
	var queued, notified int
	db.QueryRow(`SELECT COUNT(*) FROM ap_delivery_queue WHERE actor_user_id = $1`, userID).Scan(&queued)
	db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = $1 OR actor_id = $2`, friend, userID).Scan(&notified)
	if queued != 0 || notified != 0 {
		t.Errorf("%d deliveries queued and %d notifications made by an import, want none", queued, notified)
	}
}

func TestImportingTheSameArchiveTwiceCreatesNothingTheSecondTime(t *testing.T) {
	s, db, _, _ := newTestService(t)
	userID := seedUser(t, db, "twice")
	data := tarGz(t, tarFile{name: "outbox.json", data: outbox(
		note("https://o.example/statuses/1", "2020-01-01T00:00:00Z", "<p>one</p>"),
		note("https://o.example/statuses/2", "2020-01-02T00:00:00Z", "<p>two</p>"),
	)})

	if w := upload(t, s, userID, data); w.Code != 202 {
		t.Fatalf("first upload: %d %s", w.Code, w.Body.String())
	}
	waitDone(t, s, userID)
	if w := upload(t, s, userID, data); w.Code != 202 {
		t.Fatalf("second upload: %d %s", w.Code, w.Body.String())
	}
	rep := waitDone(t, s, userID)

	if postCount(t, db, userID) != 2 {
		t.Errorf("%d posts after two imports of the same archive, want 2", postCount(t, db, userID))
	}
	if rep.Import.Counts[resAlready] != 2 || rep.Import.Counts[resImported] != 0 {
		t.Errorf("second report %v, want both already imported", rep.Import.Counts)
	}
}

func TestOnlyOneImportAtATime(t *testing.T) {
	s, db, _, dir := newTestService(t)
	userID := seedUser(t, db, "busy")
	db.Exec(`INSERT INTO post_imports (user_id, status) VALUES ($1, 'running')`, userID)

	w := upload(t, s, userID, tarGz(t, tarFile{name: "outbox.json", data: outbox()}))
	if w.Code != 409 {
		t.Errorf("a second upload: %d, want 409", w.Code)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d files left behind by a refused upload", len(entries))
	}
}

// Two uploads at the same moment must not both start.
func TestSimultaneousUploadsStartOnce(t *testing.T) {
	s, db, _, _ := newTestService(t)
	userID := seedUser(t, db, "race")
	data := tarGz(t, tarFile{name: "outbox.json", data: outbox(note("https://o.example/statuses/1", "2020-01-01T00:00:00Z", "<p>x</p>"))})

	// Hold the worker so the first import stays unfinished while the others
	// try: a one-post import would otherwise be over before they arrive.
	s.slot <- struct{}{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	var started atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if upload(t, s, userID, data).Code == 202 {
				started.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	<-s.slot // let it run
	waitDone(t, s, userID)
	if started.Load() != 1 {
		t.Errorf("%d of 6 simultaneous uploads started, want 1", started.Load())
	}
}

func TestAnUnusableFileFailsCleanlyAndLeavesNothing(t *testing.T) {
	s, db, _, dir := newTestService(t)
	userID := seedUser(t, db, "bad")

	if w := upload(t, s, userID, []byte("definitely not an archive")); w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	rep := waitDone(t, s, userID)
	if rep.Import.Status != "failed" || !strings.Contains(rep.Import.Message, "not a Mastodon archive") {
		t.Errorf("status %q message %q", rep.Import.Status, rep.Import.Message)
	}
	if postCount(t, db, userID) != 0 {
		t.Error("posts were created from a file that is not an archive")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d working files left behind", len(entries))
	}
	// A failed import does not block the next try.
	good := tarGz(t, tarFile{name: "outbox.json", data: outbox(note("https://o.example/statuses/1", "2020-01-01T00:00:00Z", "<p>x</p>"))})
	if w := upload(t, s, userID, good); w.Code != 202 {
		t.Errorf("an upload after a failure: %d, want 202", w.Code)
	}
	waitDone(t, s, userID)
}

func TestABareOutboxIsAcceptedAndImportsTheText(t *testing.T) {
	s, db, _, _ := newTestService(t)
	userID := seedUser(t, db, "bare")
	data := outbox(
		note("https://o.example/statuses/1", "2020-01-01T00:00:00Z", "<p>text only</p>"),
		note("https://o.example/statuses/2", "2020-01-02T00:00:00Z", "<p>with a picture</p>", withAttach([3]string{"files/1/a.png", "image/png", ""})),
	)
	if w := upload(t, s, userID, data); w.Code != 202 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	rep := waitDone(t, s, userID)
	if rep.Import.Counts[resImported] != 2 {
		t.Errorf("counts %v, want both imported (the picture is missing, the text is not)", rep.Import.Counts)
	}
}

func TestTooManyPostsIsRefused(t *testing.T) {
	s, db, _, _ := newTestService(t)
	userID := seedUser(t, db, "many")
	old := maxPosts
	maxPosts = 3
	t.Cleanup(func() { maxPosts = old })
	var items []any
	for i := 0; i < 5; i++ {
		items = append(items, note(fmt.Sprintf("https://o.example/statuses/%d", i), "2020-01-01T00:00:00Z", "<p>x</p>"))
	}
	upload(t, s, userID, tarGz(t, tarFile{name: "outbox.json", data: outbox(items...)}))
	rep := waitDone(t, s, userID)
	if rep.Import.Status != "failed" || !strings.Contains(rep.Import.Message, "more than 3") {
		t.Errorf("status %q message %q", rep.Import.Status, rep.Import.Message)
	}
	if postCount(t, db, userID) != 0 || rep.Import.Total != 0 {
		t.Error("a refused archive left posts or queued rows behind")
	}
}

func TestAnImportInterruptedByARestartResumes(t *testing.T) {
	s, db, _, dir := newTestService(t)
	userID := seedUser(t, db, "resume")

	var id string
	db.QueryRow(`INSERT INTO post_imports (user_id, status) VALUES ($1, 'running') RETURNING id`, userID).Scan(&id)
	os.MkdirAll(filepath.Join(dir, id, "media"), 0o755)
	db.Exec(`INSERT INTO post_import_rows (import_id, position, source_id, published, content_html, result) VALUES
		($1, 0, 's0', '2020-01-01T00:00:00Z', '<p>already done</p>', 'imported'),
		($1, 1, 's1', '2020-01-02T00:00:00Z', '<p>left to do</p>', 'queued')`, id)

	s.Resume()
	rep := waitDone(t, s, userID)

	if rep.Import.Counts[resImported] != 2 || rep.Import.Counts[resQueued] != 0 {
		t.Errorf("counts %v, want the earlier result kept and the queued post imported", rep.Import.Counts)
	}
	if postCount(t, db, userID) != 1 {
		t.Errorf("%d posts, want 1 (the one that was still queued)", postCount(t, db, userID))
	}
}

func TestAnInterruptedImportWithoutItsFilesIsMarkedFailed(t *testing.T) {
	s, db, _, _ := newTestService(t)
	gone := seedUser(t, db, "gone")
	db.Exec(`INSERT INTO post_imports (user_id, status) VALUES ($1, 'running')`, gone)
	mid := seedUser(t, db, "mid")
	db.Exec(`INSERT INTO post_imports (user_id, status) VALUES ($1, 'extracting')`, mid)

	s.Resume()

	for name, u := range map[string]string{"running without files": gone, "still unpacking": mid} {
		rep := status(t, s, u)
		if rep.Import == nil || rep.Import.Status != "failed" || !strings.Contains(rep.Import.Message, "Upload the archive again") {
			t.Errorf("%s: %+v", name, rep.Import)
		}
	}
}

func TestReportsBelongToOneMember(t *testing.T) {
	s, db, _, _ := newTestService(t)
	a, b := seedUser(t, db, "ra"), seedUser(t, db, "rb")
	db.Exec(`INSERT INTO post_imports (user_id, status, finished_at) VALUES ($1, 'done', NOW())`, a)
	if r := status(t, s, b); r.Import != nil {
		t.Errorf("another member's import is visible: %+v", r.Import)
	}
	if r := status(t, s, a); r.Import == nil {
		t.Error("the owner cannot see their own import")
	}
}

// The real image pipeline, not the fake: a picture from an archive is treated
// exactly like one that was posted.
func TestImportedPicturesGoThroughTheRealImagePipeline(t *testing.T) {
	db := testDB(t)
	rowPace = 0
	t.Cleanup(func() { rowPace = 20 * time.Millisecond })
	uploads := t.TempDir()
	s := NewService(db, media.NewService(nil, uploads), &fakeTags{seen: map[string]string{}}, t.TempDir())
	userID := seedUser(t, db, "real")

	data := tarGz(t,
		tarFile{name: "outbox.json", data: outbox(note("https://o.example/statuses/1", "2020-01-01T00:00:00Z", "<p>pic</p>",
			withAttach([3]string{"files/1/a.png", "image/png", "alt"}, [3]string{"files/1/bad.png", "image/png", ""})))},
		tarFile{name: "media_attachments/files/1/a.png", data: pngBytes(t)},
		tarFile{name: "media_attachments/files/1/bad.png", data: []byte("this is not an image")},
	)
	upload(t, s, userID, data)
	waitDone(t, s, userID)

	var imageURL string
	if err := db.QueryRow(`SELECT image_url FROM posts WHERE author_id = $1`, userID).Scan(&imageURL); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(imageURL, "/uploads/posts/") || !strings.HasSuffix(imageURL, ".jpg") {
		t.Fatalf("image_url = %q, want a processed JPEG under /uploads/posts/", imageURL)
	}
	if _, err := os.Stat(filepath.Join(uploads, "posts", filepath.Base(imageURL))); err != nil {
		t.Errorf("the processed picture was not stored: %v", err)
	}
	_ = http.StatusOK
}
