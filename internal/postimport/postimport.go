package postimport

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/httprate"
	"github.com/lib/pq"

	"github.com/agora-social/agora/internal/auth"
	"github.com/agora-social/agora/internal/federation"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-470: bring a member's old posts in from a Mastodon archive.
//
// The import creates ordinary public posts on the member's account, with their
// original dates, from the statuses that are the member's own, public and not
// replies. It deliberately goes around the code that creates a post, which is
// what announces it: an imported post is never delivered to followers, never
// sent to Bluesky, never notifies anyone, and with a date from years ago does
// not appear in anybody's feed as new. It keeps no old URLs, replies or likes,
// since those belong to the old server.
//
// The archive can be large, so it is stored on disk, unpacked in the
// background, and its posts are queued in the database and worked through one
// at a time. The unpacked files live outside the uploads folder, which is
// served publicly.

// Results a post can end in.
const (
	resQueued   = "queued"
	resImported = "imported"
	resAlready  = "already" // imported before
	resSkipped  = "skipped"
	resFailed   = "failed"
)

const (
	maxImagesPerPost = 10 // as for a post made in the app
	maxImageBytes    = 50 << 20
	maxReportRows    = 500
)

// rowPace is the wait between posts, so a long import leaves the server free.
// A variable so tests can run without it.
var rowPace = 20 * time.Millisecond

// imageSaver is the media service, as far as this needs it.
type imageSaver interface {
	SaveImageBytes(data []byte, origName, category string) (string, error)
}

// hashtagIndexer stores the tags in a post's text, as posting does.
type hashtagIndexer interface {
	IndexHashtags(postID, content string)
}

type Service struct {
	db   *store.DB
	img  imageSaver
	tags hashtagIndexer
	dir  string // where archives and what is unpacked from them are kept
	slot chan struct{}
}

// NewService keeps working files under dir (os.TempDir()/agora-post-imports if
// empty). Only one import is worked on at a time across the instance: it is
// the heaviest thing members can ask for, and the others wait their turn.
func NewService(db *store.DB, img imageSaver, tags hashtagIndexer, dir string) *Service {
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "agora-post-imports")
	}
	return &Service{db: db, img: img, tags: tags, dir: dir, slot: make(chan struct{}, 1)}
}

func RegisterRoutes(r chi.Router, s *Service) {
	r.With(limitImports()).Post("/users/me/post-import", s.Upload)
	r.Get("/users/me/post-import", s.Status)
}

// limitImports is per account: an archive is large and its import heavy.
func limitImports() func(http.Handler) http.Handler {
	return httprate.Limit(3, time.Hour, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		return auth.UserIDFromCtx(r.Context()), nil
	}))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Upload takes the archive (multipart field "file"), stores it and starts the
// import in the background. The body is read as a stream, never held in memory.
func (s *Service) Upload(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, maxArchiveBytes+(1<<20))

	// One unfinished import at a time, decided by the database.
	var id string
	if err := s.db.QueryRow(`INSERT INTO post_imports (user_id) VALUES ($1) RETURNING id`, userID).Scan(&id); err != nil {
		var pe *pq.Error
		if errors.As(err, &pe) && pe.Code == "23505" {
			writeError(w, 409, "An import is still running. Wait for it to finish.")
			return
		}
		log.Printf("postimport: starting for %s: %v", userID, err)
		writeError(w, 500, "could not start the import")
		return
	}
	dir := filepath.Join(s.dir, id)
	fail := func(status int, msg string) {
		s.db.Exec(`DELETE FROM post_imports WHERE id = $1`, id)
		os.RemoveAll(dir)
		writeError(w, status, msg)
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(400, "Choose the archive file to import.")
		return
	}
	var part *multipart.Part
	for {
		p, err := mr.NextPart()
		if err != nil {
			fail(400, "Choose the archive file to import.")
			return
		}
		if p.FormName() == "file" {
			part = p
			break
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(500, "could not start the import")
		return
	}
	out, err := os.Create(filepath.Join(dir, "archive.upload"))
	if err != nil {
		fail(500, "could not start the import")
		return
	}
	n, err := io.Copy(out, io.LimitReader(part, maxArchiveBytes+1))
	out.Close()
	if err != nil {
		fail(400, "The upload did not finish. Try again.")
		return
	}
	if n > maxArchiveBytes {
		fail(413, "That archive is too large to import.")
		return
	}
	if n == 0 {
		fail(400, "That file is empty.")
		return
	}

	go s.run(id, userID)
	writeJSON(w, 202, map[string]any{"id": id})
}

// run unpacks the archive, queues its posts, and works through them.
func (s *Service) run(importID, userID string) {
	s.slot <- struct{}{}
	defer func() { <-s.slot }()
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("postimport: %s stopped by a panic: %v", importID, rec)
			s.fail(importID, "The import stopped unexpectedly.")
		}
	}()
	dir := filepath.Join(s.dir, importID)

	var status string
	s.db.QueryRow(`SELECT status FROM post_imports WHERE id = $1`, importID).Scan(&status)
	if status == "extracting" {
		if err := s.unpack(importID, dir); err != nil {
			msg := "The archive could not be read."
			var ue *userError
			if errors.Is(err, errNotAnArchive) || errors.Is(err, errTooLarge) || errors.As(err, &ue) {
				msg = err.Error()
			} else {
				log.Printf("postimport: unpacking %s: %v", importID, err)
			}
			s.fail(importID, msg)
			return
		}
	} else if status != "running" {
		return
	}

	s.work(importID, userID, dir)
	s.db.Exec(`UPDATE post_imports SET status = 'done', finished_at = NOW() WHERE id = $1 AND status = 'running'`, importID)
	os.RemoveAll(dir)
}

func (s *Service) fail(importID, msg string) {
	s.db.Exec(`UPDATE post_imports SET status = 'failed', message = $2, finished_at = NOW() WHERE id = $1`, importID, msg)
	os.RemoveAll(filepath.Join(s.dir, importID))
}

// unpack extracts the archive and stores each post worth importing as a queued
// row, then marks the import as running. The upload is deleted once read.
func (s *Service) unpack(importID, dir string) error {
	if err := extractArchive(filepath.Join(dir, "archive.upload"), dir); err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, "archive.upload"))

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO post_import_rows (import_id, position, source_id, published, content_html, summary, attachments)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	pos := 0
	skipped := map[string]int{}
	err = parseOutbox(filepath.Join(dir, "outbox.json"), func(p post) error {
		if pos >= maxPosts {
			return &userError{"That archive has more than " + itoa(maxPosts) + " posts, which is more than can be imported at once."}
		}
		att, _ := json.Marshal(p.Attachments)
		_, err := stmt.Exec(importID, pos, p.SourceID, p.Published, p.ContentHTML, p.Summary, string(att))
		pos++
		return err
	}, func(reason string) { skipped[reason]++ })
	if err != nil {
		return err
	}
	if pos == 0 && len(skipped) == 0 {
		return &userError{"No posts were found in that archive."}
	}
	sk, _ := json.Marshal(skipped)
	if _, err := tx.Exec(`UPDATE post_imports SET status = 'running', skipped = $2 WHERE id = $1`, importID, string(sk)); err != nil {
		return err
	}
	return tx.Commit()
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// work imports the queued posts one at a time, in the order they were written.
func (s *Service) work(importID, userID, dir string) {
	for {
		var pos int
		var sourceID, published, html, summary string
		var attJSON []byte
		err := s.db.QueryRow(`SELECT position, source_id, published, content_html, summary, attachments
			FROM post_import_rows WHERE import_id = $1 AND result = 'queued' ORDER BY position LIMIT 1`, importID).
			Scan(&pos, &sourceID, &published, &html, &summary, &attJSON)
		if err != nil {
			return
		}
		var atts []attachment
		json.Unmarshal(attJSON, &atts)
		result, detail := s.importOne(userID, dir, post{SourceID: sourceID, Published: published, ContentHTML: html, Summary: summary, Attachments: atts})
		s.db.Exec(`UPDATE post_import_rows SET result = $3, detail = $4 WHERE import_id = $1 AND position = $2`, importID, pos, result, detail)
		time.Sleep(rowPace)
	}
}

// importOne creates one post and says how it went.
func (s *Service) importOne(userID, dir string, p post) (result, detail string) {
	created, err := time.Parse(time.RFC3339, p.Published)
	if err != nil {
		return resFailed, "The post has no usable date."
	}
	if created.After(time.Now()) {
		created = time.Now()
	}

	var exists bool
	s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM posts WHERE author_id = $1 AND import_source_id = $2)`, userID, p.SourceID).Scan(&exists)
	if exists {
		return resAlready, "Imported before."
	}

	content := strings.TrimSpace(federation.HTMLToPlainText(p.ContentHTML))

	var urls, alts []string
	var notes []string
	missing, skippedMedia := 0, 0
	for _, a := range p.Attachments {
		if !strings.HasPrefix(a.MediaType, "image/") {
			skippedMedia++
			continue
		}
		if len(urls) >= maxImagesPerPost {
			continue
		}
		src, ok := safeJoin(filepath.Join(dir, "media"), a.Path)
		if !ok || a.Path == "" {
			missing++
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil || len(data) > maxImageBytes {
			missing++
			continue
		}
		u, err := s.img.SaveImageBytes(data, filepath.Base(src), "posts")
		if err != nil {
			missing++
			continue
		}
		urls = append(urls, u)
		alts = append(alts, strings.TrimSpace(a.Name))
	}
	if skippedMedia > 0 {
		notes = append(notes, plural(skippedMedia, "video or audio file")+" not imported")
	}
	if missing > 0 {
		notes = append(notes, plural(missing, "picture")+" missing from the archive")
	}

	if content == "" && len(urls) == 0 {
		return resSkipped, "Nothing to import. " + strings.Join(notes, "; ")
	}

	image, imageAlt := "", ""
	if len(urls) > 0 {
		image, imageAlt = urls[0], alts[0]
	}
	var id string
	err = s.db.QueryRow(`
		INSERT INTO posts (author_id, content, image_url, image_alt, visibility, content_warning,
		                   created_at, federate_ap, federate_atproto, import_source_id)
		VALUES ($1, $2, $3, $4, 'public', $5, $6, false, false, $7)
		ON CONFLICT (author_id, import_source_id) WHERE import_source_id <> '' DO NOTHING
		RETURNING id`,
		userID, content, image, imageAlt, p.Summary, created, p.SourceID).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return resAlready, "Imported before."
		}
		log.Printf("postimport: saving %s: %v", p.SourceID, err)
		return resFailed, "The post could not be saved."
	}
	if len(urls) > 1 {
		for i, u := range urls {
			s.db.Exec(`INSERT INTO post_photos (post_id, url, position, alt) VALUES ($1, $2, $3, $4)`, id, u, i, alts[i])
		}
	}
	if s.tags != nil {
		s.tags.IndexHashtags(id, content)
	}
	return resImported, strings.Join(notes, "; ")
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return itoa(n) + " " + what + "s"
}

// ── Report ──────────────────────────────────────────────────────────────────

// Status is the report of the caller's latest import.
func (s *Service) Status(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	var id, status, message string
	var skippedJSON []byte
	var createdAt time.Time
	var finishedAt *time.Time
	err := s.db.QueryRow(`SELECT id, status, message, skipped, created_at, finished_at
		FROM post_imports WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1`, userID).
		Scan(&id, &status, &message, &skippedJSON, &createdAt, &finishedAt)
	if err != nil {
		writeJSON(w, 200, map[string]any{"import": nil})
		return
	}

	counts := map[string]int{}
	total := 0
	if rows, err := s.db.Query(`SELECT result, COUNT(*) FROM post_import_rows WHERE import_id = $1 GROUP BY result`, id); err == nil {
		for rows.Next() {
			var res string
			var n int
			rows.Scan(&res, &n)
			counts[res] = n
			total += n
		}
		rows.Close()
	}
	skipped := map[string]int{}
	json.Unmarshal(skippedJSON, &skipped)

	type problem struct {
		Source string `json:"source"`
		Result string `json:"result"`
		Detail string `json:"detail,omitempty"`
	}
	problems := []problem{}
	if rows, err := s.db.Query(`SELECT source_id, result, detail FROM post_import_rows
		WHERE import_id = $1 AND result IN ('failed', 'skipped') ORDER BY position LIMIT $2`, id, maxReportRows); err == nil {
		for rows.Next() {
			var p problem
			rows.Scan(&p.Source, &p.Result, &p.Detail)
			problems = append(problems, p)
		}
		rows.Close()
	}

	imp := map[string]any{
		"id":         id,
		"status":     status,
		"running":    status == "extracting" || status == "running",
		"created_at": createdAt.UTC().Format(time.RFC3339),
		"total":      total,
		"counts":     counts,
		"left_out":   skipped,
		"problems":   problems,
	}
	if message != "" {
		imp["message"] = message
	}
	if finishedAt != nil {
		imp["finished_at"] = finishedAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, 200, map[string]any{"import": imp})
}

// Resume carries on any import a restart interrupted. One that was still being
// unpacked cannot be (the upload is not kept past it), and one whose working
// files are gone (a rebuilt container) cannot either: those are marked failed,
// and the member uploads again. The rest pick up where they stopped; posts
// already imported are skipped.
func (s *Service) Resume() {
	rows, err := s.db.Query(`SELECT id, user_id, status FROM post_imports WHERE status IN ('extracting', 'running')`)
	if err != nil {
		return
	}
	type pending struct{ id, userID, status string }
	var list []pending
	for rows.Next() {
		var p pending
		if rows.Scan(&p.id, &p.userID, &p.status) == nil {
			list = append(list, p)
		}
	}
	rows.Close()
	for _, p := range list {
		_, statErr := os.Stat(filepath.Join(s.dir, p.id))
		switch {
		case statErr != nil:
			s.fail(p.id, "The import was interrupted and its files are gone. Upload the archive again.")
		case p.status == "extracting":
			if _, err := os.Stat(filepath.Join(s.dir, p.id, "archive.upload")); err != nil {
				s.fail(p.id, "The import was interrupted. Upload the archive again.")
			} else {
				go s.run(p.id, p.userID)
			}
		default:
			go s.run(p.id, p.userID)
		}
	}
}
