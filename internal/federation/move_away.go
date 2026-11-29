package federation

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// AGORA-468: moving an Agora account to another account on the Fediverse.
//
// The member names the new account, which must already list this one as an
// alias (that is the new account's half of the handshake). Agora then
// publishes movedTo on the actor and sends a Move to every follower, whose
// servers follow the new account in this one's place. Afterwards the account is
// a redirect: it still answers with movedTo so servers that are slow to act
// can find the new account, but it sends nothing new and takes no new
// followers.

// MoveWindow is how long a member must wait between moves, as on Mastodon.
const MoveWindow = 30 * 24 * time.Hour

// MoveError is a reason a move was refused that is safe to show the member.
type MoveError struct{ Msg string }

func (e *MoveError) Error() string { return e.Msg }

// MoveWarning is one thing a member should know before confirming. The text
// lives here so the web and the app say the same thing.
type MoveWarning struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// MoveStatus is where a member stands: whether they have moved, whether they
// can, and what moving costs.
type MoveStatus struct {
	Moved           bool          `json:"moved"`
	MovedToActorURL string        `json:"moved_to_actor_url,omitempty"`
	MovedToHandle   string        `json:"moved_to_handle,omitempty"`
	MovedAt         *time.Time    `json:"moved_at,omitempty"`
	CanMove         bool          `json:"can_move"`
	NextMoveAllowed *time.Time    `json:"next_move_allowed_at,omitempty"`
	YourHandle      string        `json:"your_handle"`
	Username        string        `json:"username"`
	Warnings        []MoveWarning `json:"warnings"`
}

// movedTo is the account a local user moved to, or "" if they have not.
func (s *Service) movedTo(userID string) string {
	var u string
	s.db.QueryRow(`SELECT moved_to_actor_url FROM users WHERE id = $1 AND is_remote = false`, userID).Scan(&u)
	return u
}

// afterMoveAllowed lists the kinds of activity a moved account still sends.
// Everything else (new posts, boosts, likes, follows, replies) is dropped:
// the account is a redirect now. Withdrawals and the move itself must still
// go out, and an Update refreshes how other servers see the account.
var afterMoveAllowed = map[string]bool{"Move": true, "Update": true, "Delete": true, "Undo": true, "Reject": true}

// movedAndNotAllowed reports whether payload should be dropped because the
// account behind userID has moved.
func (s *Service) movedAndNotAllowed(userID string, payload []byte) bool {
	if s.movedTo(userID) == "" {
		return false
	}
	var a struct {
		Type string `json:"type"`
	}
	json.Unmarshal(payload, &a)
	return !afterMoveAllowed[a.Type]
}

// StartMove moves a local account to another Fediverse account and returns
// the new account's actor URL and handle. A *MoveError says why not.
func (s *Service) StartMove(userID, typed string) (targetURL, handle string, err error) {
	if !s.activityPubEnabled() {
		return "", "", &MoveError{"Fediverse federation is turned off on this instance."}
	}
	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1 AND is_remote = false AND deletion_scheduled_at IS NULL`, userID).Scan(&username); err != nil {
		return "", "", &MoveError{"Account not found."}
	}
	if until, tooSoon := s.nextMoveAllowed(userID); tooSoon {
		return "", "", &MoveError{"This account moved recently. You can move again on " + until.UTC().Format("2 January 2006") + "."}
	}

	name, host, ok := splitAliasHandle(typed)
	if !ok {
		return "", "", &MoveError{"Enter the new account as name@server, for example you@mastodon.social."}
	}
	if strings.EqualFold(host, domainFromURL(s.cfg.InstanceDomain)) {
		return "", "", &MoveError{"That account is on this instance. Moving to another account here is not supported."}
	}
	if s.isInstanceBlocked(host) {
		return "", "", &MoveError{"That server is blocked on this instance."}
	}

	actorURL, err := resolveActorURLViaWebFinger(name, host)
	if err != nil {
		log.Printf("federation: move target lookup %s@%s: %v", name, host, err)
		return "", "", &MoveError{"Could not find " + name + "@" + host + ". Check the spelling and that the server is online."}
	}
	own := s.actorURL(username)
	if actorURL == own {
		return "", "", &MoveError{"That is this account."}
	}
	profile, err := s.fetchActorProfileSigned(userID, actorURL)
	if err != nil {
		log.Printf("federation: move target fetch %s: %v", actorURL, err)
		return "", "", &MoveError{"Found " + name + "@" + host + " but could not read its profile."}
	}
	if profile.Type != "Person" {
		return "", "", &MoveError{name + "@" + host + " is not a person's account."}
	}
	// The new account's half of the handshake. Without it no server will move
	// anyone, so say what to do rather than moving into a dead end.
	if !containsString(profile.AlsoKnownAs, own) {
		return "", "", &MoveError{name + "@" + host + " does not list this account as an alias yet. " +
			"On that account, add " + s.ownHandle(username) + " as an alias (in Mastodon: Preferences, Account, Moving from a different account), then try again."}
	}
	if profile.PreferredUsername != "" {
		name = profile.PreferredUsername
	}
	handle = name + "@" + host

	// One statement decides whether the member may move, so two requests at
	// once cannot both go through, and records the move before anything is
	// sent: the actor must already say movedTo when servers check it.
	res, err := s.db.Exec(`
		UPDATE users SET moved_to_actor_url = $2, moved_to_handle = $3, moved_at = NOW()
		WHERE id = $1 AND is_remote = false
		  AND (moved_at IS NULL OR moved_at < NOW() - $4::interval)`,
		userID, actorURL, handle, fmt.Sprintf("%d seconds", int(MoveWindow.Seconds())))
	if err != nil {
		return "", "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		until, _ := s.nextMoveAllowed(userID)
		return "", "", &MoveError{"This account moved recently. You can move again on " + until.UTC().Format("2 January 2006") + "."}
	}

	s.sendMove(userID, own, actorURL)
	// Friendships do not move, so the local friends of this account are told
	// where it went and can ask the new account to be friends again.
	s.notifyMoved(userID, s.localFriendsOf(userID), handle)
	// The actor changed, so tell the servers that cache it, then get the
	// queue moving rather than waiting for its next tick.
	go func() {
		s.BroadcastActorUpdate(userID)
		s.drainAPQueue()
	}()
	return actorURL, handle, nil
}

// sendMove queues a Move to every follower's inbox, once per inbox.
func (s *Service) sendMove(userID, actor, target string) {
	rows, err := s.db.Query(`SELECT DISTINCT follower_inbox_url FROM ap_followers WHERE followed_user_id = $1 AND follower_inbox_url <> ''`, userID)
	if err != nil {
		log.Printf("federation: reading followers of %s for a Move: %v", userID, err)
		return
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var inbox string
		if rows.Scan(&inbox) != nil {
			continue
		}
		n++
		s.enqueueAPDelivery(userID, inbox, map[string]any{
			"@context": "https://www.w3.org/ns/activitystreams",
			"id":       actor + fmt.Sprintf("/moves/%d-%d", time.Now().UnixNano(), n),
			"type":     "Move",
			"actor":    actor,
			"object":   actor,
			"target":   target,
			"to":       []string{actor + "/followers"},
		})
	}
}

// nextMoveAllowed reports when a member may move next, and whether that is
// still in the future.
func (s *Service) nextMoveAllowed(userID string) (time.Time, bool) {
	var movedAt *time.Time
	s.db.QueryRow(`SELECT moved_at FROM users WHERE id = $1`, userID).Scan(&movedAt)
	if movedAt == nil {
		return time.Time{}, false
	}
	next := movedAt.Add(MoveWindow)
	return next, time.Now().Before(next)
}

// ownHandle is how another server addresses this account: name@this-server.
func (s *Service) ownHandle(username string) string {
	return username + "@" + domainFromURL(s.cfg.InstanceDomain)
}

// MoveStatus describes where a member stands and what moving would cost them.
func (s *Service) MoveStatus(userID string) (*MoveStatus, error) {
	var username, movedTo, movedHandle string
	var movedAt *time.Time
	var userBluesky bool
	if err := s.db.QueryRow(`SELECT username, moved_to_actor_url, moved_to_handle, moved_at, atproto_enabled
		FROM users WHERE id = $1 AND is_remote = false`, userID).Scan(&username, &movedTo, &movedHandle, &movedAt, &userBluesky); err != nil {
		return nil, err
	}
	var instanceBluesky string
	s.db.QueryRow(`SELECT value FROM instance_settings WHERE key = 'atproto_enabled'`).Scan(&instanceBluesky)

	st := &MoveStatus{
		Moved:           movedTo != "",
		MovedToActorURL: movedTo,
		MovedToHandle:   movedHandle,
		MovedAt:         movedAt,
		CanMove:         true,
		YourHandle:      s.ownHandle(username),
		Username:        username,
	}
	if next, tooSoon := s.nextMoveAllowed(userID); movedAt != nil {
		st.NextMoveAllowed = &next
		st.CanMove = !tooSoon
	}

	st.Warnings = []MoveWarning{
		{"people", "Your followers move only if their server supports moving accounts. Followers on servers that do not stay on this account."},
		{"follows", "The accounts you follow do not move on their own. Export your follow list from here and import it on the new account."},
		{"posts", "Your posts do not move. They stay on this account."},
		{"friends", "Your friends, groups, albums and custom feeds stay on this account. They do not move."},
	}
	if instanceBluesky == "true" && userBluesky {
		st.Warnings = append(st.Warnings, MoveWarning{"bluesky",
			"Your Bluesky account stops receiving your posts from Agora. It stays online but goes quiet, and its Bluesky followers do not move."})
	}
	st.Warnings = append(st.Warnings,
		MoveWarning{"keep", "Do not delete this account afterwards. It is how other servers find out where you went."},
		MoveWarning{"limit", "You cannot move again for 30 days."},
	)
	return st, nil
}
