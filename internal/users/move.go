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

// AGORA-468: moving this account to another Fediverse account.

// limitMoves is per account. A move is one-off and rate-limited again by the
// 30 day rule, so this only stops hammering the lookup it makes.
func limitMoves() func(http.Handler) http.Handler {
	return httprate.Limit(10, time.Hour, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
		return auth.UserIDFromCtx(r.Context()), nil
	}))
}

// GetMove says where the member stands: whether they have moved, whether they
// can, the handle to add as an alias on the new account, and the warnings to
// show before they confirm.
func (s *Service) GetMove(w http.ResponseWriter, r *http.Request) {
	if s.fed == nil {
		writeError(w, 503, "federation is not available")
		return
	}
	st, err := s.fed.MoveStatus(auth.UserIDFromCtx(r.Context()))
	if err != nil {
		log.Printf("users: move status: %v", err)
		writeError(w, 500, "could not load the account")
		return
	}
	writeJSON(w, 200, st)
}

// StartMove moves the account. The member has to type their own username, so a
// stray request cannot start something that cannot be undone for 30 days.
func (s *Service) StartMove(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	if s.fed == nil {
		writeError(w, 503, "federation is not available")
		return
	}
	var req struct {
		Handle          string `json:"handle"`
		ConfirmUsername string `json:"confirm_username"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.Handle) == "" {
		writeError(w, 400, "enter the new account as name@server")
		return
	}
	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		writeError(w, 404, "account not found")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(req.ConfirmUsername), username) {
		writeError(w, 400, "type your username to confirm the move")
		return
	}

	if _, _, err := s.fed.StartMove(userID, req.Handle); err != nil {
		var me *federation.MoveError
		if errors.As(err, &me) {
			writeError(w, 400, me.Msg)
			return
		}
		log.Printf("users: move for %s: %v", userID, err)
		writeError(w, 502, "could not complete the move right now, try again in a minute")
		return
	}
	st, err := s.fed.MoveStatus(userID)
	if err != nil {
		writeJSON(w, 200, map[string]any{"moved": true})
		return
	}
	writeJSON(w, 200, st)
}
