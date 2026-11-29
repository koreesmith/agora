package users

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agora-social/agora/internal/ctxkeys"
	"github.com/agora-social/agora/internal/federation"
)

// AGORA-468.

type moveFakeFed struct {
	aliasFakeFed
	start  func(userID, handle string) (string, string, error)
	called []string
}

func (f *moveFakeFed) StartMove(userID, handle string) (string, string, error) {
	f.called = append(f.called, handle)
	return f.start(userID, handle)
}
func (f *moveFakeFed) MoveStatus(string) (*federation.MoveStatus, error) {
	return &federation.MoveStatus{Moved: len(f.called) > 0, CanMove: true, Warnings: []federation.MoveWarning{{ID: "posts", Text: "x"}}}, nil
}

func TestStartMoveEndpoint(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("mv")
	var name string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, u).Scan(&name)
	fed := &moveFakeFed{start: func(string, string) (string, string, error) {
		return "https://new.example/users/me", "me@new.example", nil
	}}
	s.fed = fed

	post := func(body string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/users/me/move", bytes.NewBufferString(body)).
			WithContext(context.WithValue(context.Background(), ctxkeys.UserID, u))
		w := httptest.NewRecorder()
		s.StartMove(w, req)
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	enc := func(handle, confirm string) string {
		b, _ := json.Marshal(map[string]string{"handle": handle, "confirm_username": confirm})
		return string(b)
	}

	// Without the member typing their own username nothing is started.
	for name2, body := range map[string]string{
		"no confirmation":    enc("me@new.example", ""),
		"wrong confirmation": enc("me@new.example", "someoneelse"),
		"no handle":          enc("", name),
		"not json":           "nope",
	} {
		if code, _ := post(body); code != 400 {
			t.Errorf("%s: %d, want 400", name2, code)
		}
	}
	if len(fed.called) != 0 {
		t.Fatalf("a move was started without a proper confirmation: %v", fed.called)
	}

	code, out := post(enc(" me@new.example ", strings.ToUpper(name)))
	if code != 200 || out["moved"] != true || len(fed.called) != 1 {
		t.Fatalf("confirmed move: %d %v, calls %v", code, out, fed.called)
	}
}

func TestStartMoveEndpointErrors(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("mverr")
	var name string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, u).Scan(&name)
	b, _ := json.Marshal(map[string]string{"handle": "me@new.example", "confirm_username": name})
	do := func() (int, string) {
		req := httptest.NewRequest("POST", "/users/me/move", bytes.NewReader(b)).
			WithContext(context.WithValue(context.Background(), ctxkeys.UserID, u))
		w := httptest.NewRecorder()
		s.StartMove(w, req)
		var out struct{ Error string }
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Error
	}

	s.fed = &moveFakeFed{start: func(string, string) (string, string, error) {
		return "", "", &federation.MoveError{Msg: "You can move again on 1 January 2027."}
	}}
	if code, msg := do(); code != 400 || msg != "You can move again on 1 January 2027." {
		t.Errorf("a refusal: %d %q, want 400 with its reason", code, msg)
	}

	s.fed = &moveFakeFed{start: func(string, string) (string, string, error) {
		return "", "", errors.New("dial tcp 10.1.2.3:443: refused")
	}}
	if code, msg := do(); code != 502 || strings.Contains(msg, "10.1.2.3") {
		t.Errorf("an internal failure: %d %q, want 502 without the detail", code, msg)
	}

	s.fed = nil
	if code, _ := do(); code != 503 {
		t.Errorf("no federation: %d, want 503", code)
	}
}

func TestGetMoveEndpoint(t *testing.T) {
	s, _, mkUser := aliasTestSetup(t, echoLookup)
	u := mkUser("mvget")
	s.fed = &moveFakeFed{start: nil}
	w := httptest.NewRecorder()
	s.GetMove(w, httptest.NewRequest("GET", "/users/me/move", nil).
		WithContext(context.WithValue(context.Background(), ctxkeys.UserID, u)))
	var out struct {
		CanMove  bool `json:"can_move"`
		Warnings []struct{ ID string }
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || !out.CanMove || len(out.Warnings) != 1 {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}
