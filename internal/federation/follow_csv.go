package federation

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/httprate"
	"github.com/lib/pq"

	"github.com/agora-social/agora/internal/auth"
)

// AGORA-467: export and import the Fediverse accounts a member follows.
//
// A move carries a member's followers but not who they follow, so people bring
// that list across as a CSV. The format is Mastodon's, which other servers
// read and write too:
//
//	Account address,Show boosts,Notify on new posts,Languages
//	someone@example.social,true,false,
//
// Older exports have no header row and only the address column, so a file
// whose first cell is an address is read that way, as Mastodon does.

const (
	// maxFollowImportRows is Mastodon's own limit for one file.
	maxFollowImportRows  = 20000
	maxFollowImportBytes = 5 << 20
	// maxImportReportRows bounds how much of the report one response carries.
	maxImportReportRows = 500
)

// followImportPace is the wait between accounts, so a big list does not
// hammer other servers. A variable so tests can run without it.
var followImportPace = 300 * time.Millisecond

// Results a row of an import can end in.
const (
	importQueued    = "queued"
	importFollowed  = "followed"  // following now
	importRequested = "requested" // a locked account, waiting for its approval
	importAlready   = "already"   // already followed, or already asked
	importSkipped   = "skipped"   // on purpose: blocked, this instance, yourself
	importNotFound  = "not_found" // the account or its server could not be reached
	importFailed    = "failed"
	importInvalid   = "invalid" // not an address
)

type followImportEntry struct {
	acct   string
	notify bool
	result string // importQueued, or importInvalid for a line that is not an address
	detail string
}

var errNotAFollowList = errors.New("That file is not a list of followed accounts. Use the \"Following\" export from Mastodon.")

// parseFollowCSV reads a Mastodon follow list. A line that is not an address
// is kept as invalid, so the member sees it in the report, but it never stops
// the rest of the file.
func parseFollowCSV(r io.Reader) ([]followImportEntry, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxFollowImportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFollowImportBytes {
		return nil, fmt.Errorf("That file is too large (the limit is %d MB).", maxFollowImportBytes>>20)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cr.TrimLeadingSpace = true
	records, err := cr.ReadAll()
	if err != nil {
		return nil, errors.New("That file could not be read as a CSV.")
	}
	if len(records) == 0 {
		return nil, errors.New("That file is empty.")
	}

	notifyCol := -1
	if first := strings.TrimSpace(records[0][0]); !strings.Contains(first, "@") || strings.EqualFold(first, "Account address") {
		// A header row. Another export's first header means a different file.
		switch strings.ToLower(first) {
		case "account address":
			for i, h := range records[0] {
				if strings.EqualFold(strings.TrimSpace(h), "Notify on new posts") {
					notifyCol = i
				}
			}
		case "list name", "#domain", "#uri":
			return nil, errNotAFollowList
		}
		// Anything else without an @ is treated as a header too: the lines
		// under it decide whether the file is usable.
		records = records[1:]
	}

	var out []followImportEntry
	seen := map[string]bool{}
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		raw := strings.TrimSpace(rec[0])
		if raw == "" {
			continue
		}
		acct := strings.TrimPrefix(raw, "@")
		name, host, ok := splitAliasHandle(acct)
		if !ok {
			out = append(out, followImportEntry{acct: raw, result: importInvalid, detail: "Not in the form name@server."})
		} else {
			key := strings.ToLower(name) + "@" + host
			if seen[key] {
				continue
			}
			seen[key] = true
			e := followImportEntry{acct: name + "@" + host, result: importQueued}
			if notifyCol >= 0 && notifyCol < len(rec) {
				e.notify = strings.EqualFold(strings.TrimSpace(rec[notifyCol]), "true")
			}
			out = append(out, e)
		}
		if len(out) > maxFollowImportRows {
			return nil, fmt.Errorf("That file has more than %d accounts, which is more than can be imported at once.", maxFollowImportRows)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("No accounts were found in that file.")
	}
	return out, nil
}

// acctFor is the name@server form of a followed account, from its cached
// profile when there is one and from its address otherwise.
func acctFor(actorURL, cachedUsername string) string {
	if strings.Contains(cachedUsername, "@") {
		return cachedUsername
	}
	u, err := url.Parse(actorURL)
	if err != nil || u.Host == "" {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	name := strings.TrimPrefix(segs[len(segs)-1], "@")
	if name == "" {
		return ""
	}
	return name + "@" + u.Host
}

// ExportFollowing downloads the Fediverse accounts the caller follows, in the
// format Mastodon exports and imports. Follows still waiting for approval are
// left out, as Mastodon leaves out its own pending requests.
func (s *Service) ExportFollowing(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	rows, err := s.db.Query(`
		SELECT af.followed_actor_url, COALESCE(u.username, ''), af.notify
		FROM ap_following af
		LEFT JOIN users u ON u.ap_actor_url = af.followed_actor_url AND u.is_remote = true
		WHERE af.follower_user_id = $1 AND af.accepted
		ORDER BY af.created_at, af.followed_actor_url
	`, userID)
	if err != nil {
		writeError(w, 500, "could not read your follows")
		return
	}
	defer rows.Close()

	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	cw.Write([]string{"Account address", "Show boosts", "Notify on new posts", "Languages"})
	for rows.Next() {
		var actorURL, username string
		var notify bool
		if err := rows.Scan(&actorURL, &username, &notify); err != nil {
			writeError(w, 500, "could not read your follows")
			return
		}
		acct := acctFor(actorURL, username)
		if acct == "" {
			continue
		}
		cw.Write([]string{acct, "true", fmt.Sprint(notify), ""})
	}
	cw.Flush()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="following_accounts.csv"`)
	w.Write(buf.Bytes())
}

// limitFollowImports is per account: an import makes a lot of outbound
// requests, so the member is the meaningful unit rather than an address.
func limitFollowImports() func(http.Handler) http.Handler {
	return httprate.Limit(5, time.Hour, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		return auth.UserIDFromCtx(r.Context()), nil
	}))
}

// ImportFollowing takes a follow-list CSV (multipart field "file") and queues
// it. The work is done in the background, since it is one lookup and one
// request per account.
func (s *Service) ImportFollowing(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	if !s.activityPubEnabled() {
		writeError(w, 503, "Fediverse federation is turned off on this instance.")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFollowImportBytes+(1<<20))
	file, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, 400, "Choose a CSV file to import.")
		return
	}
	defer file.Close()
	entries, err := parseFollowCSV(file)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}

	var running bool
	s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM follow_imports WHERE user_id = $1 AND finished_at IS NULL)`, userID).Scan(&running)
	if running {
		writeError(w, 409, "An import is still running. Wait for it to finish.")
		return
	}

	tx, err := s.db.Begin()
	if err != nil {
		writeError(w, 500, "could not start the import")
		return
	}
	defer tx.Rollback()
	var importID string
	if err := tx.QueryRow(`INSERT INTO follow_imports (user_id) VALUES ($1) RETURNING id`, userID).Scan(&importID); err != nil {
		writeError(w, 500, "could not start the import")
		return
	}
	for i, e := range entries {
		if _, err := tx.Exec(`INSERT INTO follow_import_rows (import_id, position, acct, notify, result, detail) VALUES ($1, $2, $3, $4, $5, $6)`,
			importID, i, e.acct, e.notify, e.result, e.detail); err != nil {
			writeError(w, 500, "could not start the import")
			return
		}
	}
	// Only the latest few reports are kept.
	tx.Exec(`DELETE FROM follow_imports WHERE user_id = $1 AND finished_at IS NOT NULL AND id NOT IN (
		SELECT id FROM follow_imports WHERE user_id = $1 ORDER BY created_at DESC LIMIT 3)`, userID)
	if err := tx.Commit(); err != nil {
		writeError(w, 500, "could not start the import")
		return
	}

	go s.runFollowImport(importID, userID)
	writeJSON(w, 202, map[string]any{"id": importID, "total": len(entries)})
}

// ImportFollowingStatus is the report of the caller's latest import: how it
// stands, and which accounts need attention.
func (s *Service) ImportFollowingStatus(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	var id string
	var createdAt time.Time
	var finishedAt *time.Time
	err := s.db.QueryRow(`SELECT id, created_at, finished_at FROM follow_imports WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1`, userID).
		Scan(&id, &createdAt, &finishedAt)
	if err != nil {
		writeJSON(w, 200, map[string]any{"import": nil})
		return
	}

	counts := map[string]int{}
	total := 0
	crows, err := s.db.Query(`SELECT result, COUNT(*) FROM follow_import_rows WHERE import_id = $1 GROUP BY result`, id)
	if err == nil {
		for crows.Next() {
			var res string
			var n int
			crows.Scan(&res, &n)
			counts[res] = n
			total += n
		}
		crows.Close()
	}

	type reportRow struct {
		Acct   string `json:"acct"`
		Result string `json:"result"`
		Detail string `json:"detail,omitempty"`
	}
	list := func(results ...string) []reportRow {
		out := []reportRow{}
		rows, err := s.db.Query(`SELECT acct, result, detail FROM follow_import_rows
			WHERE import_id = $1 AND result = ANY($2) ORDER BY position LIMIT $3`, id, pq.Array(results), maxImportReportRows)
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var rr reportRow
			rows.Scan(&rr.Acct, &rr.Result, &rr.Detail)
			out = append(out, rr)
		}
		return out
	}

	imp := map[string]any{
		"id":         id,
		"created_at": createdAt.UTC().Format(time.RFC3339),
		"running":    finishedAt == nil,
		"total":      total,
		"counts":     counts,
		"requested":  list(importRequested),
		"problems":   list(importSkipped, importNotFound, importFailed, importInvalid),
	}
	if finishedAt != nil {
		imp["finished_at"] = finishedAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, 200, map[string]any{"import": imp})
}

// ── Worker ──────────────────────────────────────────────────────────────────

var runningFollowImports sync.Map

// runFollowImport works through an import's queued rows, one at a time. It is
// safe to start twice for the same import: the second call returns at once.
func (s *Service) runFollowImport(importID, userID string) {
	if _, busy := runningFollowImports.LoadOrStore(importID, struct{}{}); busy {
		return
	}
	defer runningFollowImports.Delete(importID)
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("federation: follow import %s stopped by a panic: %v", importID, rec)
		}
	}()

	done := 0
	for {
		var pos int
		var acct string
		var notify bool
		err := s.db.QueryRow(`SELECT position, acct, notify FROM follow_import_rows
			WHERE import_id = $1 AND result = 'queued' ORDER BY position LIMIT 1`, importID).Scan(&pos, &acct, &notify)
		if err != nil {
			break
		}
		result, detail := s.importOneFollow(userID, acct, notify)
		s.db.Exec(`UPDATE follow_import_rows SET result = $3, detail = $4 WHERE import_id = $1 AND position = $2`, importID, pos, result, detail)

		done++
		if done%25 == 0 {
			go s.drainAPQueue()
		}
		time.Sleep(followImportPace)
	}
	s.db.Exec(`UPDATE follow_imports SET finished_at = NOW() WHERE id = $1 AND finished_at IS NULL`, importID)
	go s.drainAPQueue()
}

// resumeFollowImports restarts any import a restart interrupted.
func (s *Service) resumeFollowImports() {
	rows, err := s.db.Query(`SELECT id, user_id FROM follow_imports WHERE finished_at IS NULL`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, userID string
		if rows.Scan(&id, &userID) == nil {
			go s.runFollowImport(id, userID)
		}
	}
}

// importOneFollow follows one account from a list and says how it went.
func (s *Service) importOneFollow(userID, acct string, notify bool) (result, detail string) {
	name, host, ok := splitAliasHandle(acct)
	if !ok {
		return importInvalid, "Not in the form name@server."
	}
	if strings.EqualFold(host, domainFromURL(s.cfg.InstanceDomain)) {
		return importSkipped, "That account is on this instance."
	}
	if s.isInstanceBlocked(host) {
		return importSkipped, "That server is blocked on this instance."
	}

	actorURL, err := resolveActorURLViaWebFinger(name, host)
	if err != nil {
		return importNotFound, "Could not find that account."
	}

	var self string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&self)
	if self != "" && actorURL == s.actorURL(self) {
		return importSkipped, "That is your own account."
	}

	var accepted bool
	if err := s.db.QueryRow(`SELECT accepted FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, actorURL).Scan(&accepted); err == nil {
		if accepted {
			return importAlready, "Already following."
		}
		return importAlready, "A follow request is already waiting."
	}

	var blocked bool
	s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM blocks b JOIN users u ON u.id = b.blocked_id
		WHERE b.blocker_id = $1 AND u.ap_actor_url = $2)`, userID, actorURL).Scan(&blocked)
	if blocked {
		return importSkipped, "You have blocked this account."
	}

	accepted, ferr := s.followActor(userID, actorURL, notify)
	if ferr != nil {
		switch ferr.status {
		case 403:
			return importSkipped, "That server is blocked on this instance."
		case 404:
			return importNotFound, "Could not read that account's profile."
		}
		return importFailed, "Could not follow that account."
	}
	if accepted {
		return importFollowed, ""
	}
	return importRequested, "Waiting for the account to approve."
}
