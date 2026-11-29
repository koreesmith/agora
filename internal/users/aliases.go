package users

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/httprate"

	"github.com/agora-social/agora/internal/auth"
	"github.com/agora-social/agora/internal/federation"
)

// AGORA-465: the other accounts a member says are also theirs. They are
// published as alsoKnownAs on the member's actor (see internal/federation),
// which is what lets another server move its followers here.

// maxAliases matches Mastodon's own limit.
const maxAliases = 4

type aliasJSON struct {
	ActorURL string `json:"actor_url"`
	Handle   string `json:"handle"`
}

// limitAliasLookups keys on the account, not the address: each add makes
// outbound requests to a server the member names.
func limitAliasLookups() func(http.Handler) http.Handler {
	return httprate.Limit(20, time.Hour, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		return auth.UserIDFromCtx(r.Context()), nil
	}))
}

func (s *Service) listAliases(userID string) ([]aliasJSON, error) {
	rows, err := s.db.Query(`SELECT actor_url, handle FROM user_aliases WHERE user_id = $1 ORDER BY created_at, actor_url`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []aliasJSON{}
	for rows.Next() {
		var a aliasJSON
		if err := rows.Scan(&a.ActorURL, &a.Handle); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Service) writeAliases(w http.ResponseWriter, userID string) {
	aliases, err := s.listAliases(userID)
	if err != nil {
		log.Printf("users: listing aliases for %s: %v", userID, err)
		writeError(w, 500, "could not load aliases")
		return
	}
	writeJSON(w, 200, map[string]any{"aliases": aliases, "max": maxAliases})
}

func (s *Service) ListAliases(w http.ResponseWriter, r *http.Request) {
	s.writeAliases(w, auth.UserIDFromCtx(r.Context()))
}

func (s *Service) AddAlias(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	if s.fed == nil {
		writeError(w, 503, "federation is not available")
		return
	}
	var req struct {
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.Handle) == "" {
		writeError(w, 400, "enter the account as name@server")
		return
	}

	actorURL, handle, err := s.fed.LookupAliasTarget(userID, req.Handle)
	if err != nil {
		var ae *federation.AliasError
		if errors.As(err, &ae) {
			writeError(w, 400, ae.Msg)
			return
		}
		log.Printf("users: alias lookup for %s: %v", userID, err)
		writeError(w, 502, "could not reach that server right now, try again in a minute")
		return
	}

	// The cap is checked and the row written under a lock on the member's own
	// row, so two adds at once cannot both slip under it.
	tx, err := s.db.Begin()
	if err != nil {
		writeError(w, 500, "could not save the alias")
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		writeError(w, 500, "could not save the alias")
		return
	}
	var already bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM user_aliases WHERE user_id = $1 AND actor_url = $2)`, userID, actorURL).Scan(&already); err != nil {
		writeError(w, 500, "could not save the alias")
		return
	}
	if already {
		s.writeAliases(w, userID)
		return
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM user_aliases WHERE user_id = $1`, userID).Scan(&count); err != nil {
		writeError(w, 500, "could not save the alias")
		return
	}
	if count >= maxAliases {
		writeError(w, 400, "you can list up to 4 other accounts, remove one first")
		return
	}
	if _, err := tx.Exec(`INSERT INTO user_aliases (user_id, actor_url, handle) VALUES ($1, $2, $3)`, userID, actorURL, handle); err != nil {
		log.Printf("users: saving alias for %s: %v", userID, err)
		writeError(w, 500, "could not save the alias")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, 500, "could not save the alias")
		return
	}

	// Remote servers cache the actor, so tell them it changed.
	go s.fed.BroadcastActorUpdate(userID)
	s.writeAliases(w, userID)
}

// RemoveAlias takes the alias to remove as ?actor_url=, since a body on DELETE
// is dropped by some clients and proxies.
func (s *Service) RemoveAlias(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	actorURL := r.URL.Query().Get("actor_url")
	if actorURL == "" {
		writeError(w, 400, "actor_url is required")
		return
	}
	res, err := s.db.Exec(`DELETE FROM user_aliases WHERE user_id = $1 AND actor_url = $2`, userID, actorURL)
	if err != nil {
		log.Printf("users: removing alias for %s: %v", userID, err)
		writeError(w, 500, "could not remove the alias")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "alias not found")
		return
	}
	if s.fed != nil {
		go s.fed.BroadcastActorUpdate(userID)
	}
	s.writeAliases(w, userID)
}
