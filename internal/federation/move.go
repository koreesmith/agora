package federation

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// AGORA-466: an account somebody here follows has moved. A Fediverse move is
// the old account sending a Move to its followers, naming the new account; the
// new account having listed the old one in alsoKnownAs is what makes it a move
// rather than an announcement anybody could make. Each follower's server then
// follows the new account in the old one's place. This is that step for the
// members of this instance.

// apURLList decodes a JSON value that is either one URL or a list of them,
// which is what the spec allows for alsoKnownAs.
type apURLList []string

func (l *apURLList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		if one != "" {
			*l = apURLList{one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		// A shape we do not understand is treated as no aliases, not as an
		// error that would discard the rest of an otherwise valid actor.
		return nil
	}
	*l = apURLList(many)
	return nil
}

// apIDFromRaw reads a reference that is either a URL or an object with an id.
func apIDFromRaw(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var o struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &o); err == nil {
		return o.ID
	}
	return ""
}

// movedFollow is one member's follow of the account that moved.
type movedFollow struct {
	userID     string
	inboxURL   string
	notify     bool
	showInFeed bool
}

func (s *Service) handleInboundMove(verifiedActor, activityActor string, objectRaw, targetRaw json.RawMessage) {
	oldURL, newURL := apIDFromRaw(objectRaw), apIDFromRaw(targetRaw)
	if oldURL == "" || newURL == "" || oldURL == newURL {
		return
	}
	// Only the account that is moving can say so. The signature names who sent
	// this, so a Move for somebody else's account is dropped here.
	if verifiedActor != oldURL || (activityActor != "" && activityActor != oldURL) {
		log.Printf("federation: ignoring a Move of %s sent by %s", oldURL, verifiedActor)
		return
	}
	if !strings.HasPrefix(newURL, "https://") ||
		s.isInstanceBlocked(domainFromURL(oldURL)) || s.isInstanceBlocked(domainFromURL(newURL)) {
		return
	}

	// Nothing to do, and nothing worth fetching, unless a member follows the
	// old account or a profile of it is cached here.
	follows := s.followsOf(oldURL)
	var cached bool
	s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE ap_actor_url = $1 AND is_remote = true)`, oldURL).Scan(&cached)
	if len(follows) == 0 && !cached {
		return
	}

	// Both ends are fetched fresh, never read from a cache or from the Move
	// itself, which only the old account vouches for.
	oldProfile, err := s.fetchActorProfileSignedAsInstance(oldURL)
	if err != nil || oldProfile.MovedTo != newURL {
		log.Printf("federation: Move of %s to %s is not confirmed by the old account (err=%v)", oldURL, newURL, err)
		return
	}
	newLocal := usernameFromActorURL(newURL, s.cfg.InstanceDomain) != ""
	var newProfile *remoteActorProfile
	if newLocal {
		if !s.localAccountHasAlias(newURL, oldURL) {
			log.Printf("federation: Move of %s to %s refused: the new account does not list the old one", oldURL, newURL)
			return
		}
	} else {
		newProfile, err = s.fetchActorProfileSignedAsInstance(newURL)
		if err != nil || !containsString(newProfile.AlsoKnownAs, oldURL) {
			log.Printf("federation: Move of %s to %s refused: the new account does not list the old one (err=%v)", oldURL, newURL, err)
			return
		}
	}

	// Cache the old account if it is not already, so there is a profile to mark
	// and to name in the notification.
	oldStubID, _ := s.upsertRemoteAPUser(oldURL, oldProfile)
	s.db.Exec(`UPDATE users SET moved_to_actor_url = $2 WHERE ap_actor_url = $1 AND is_remote = true`, oldURL, newURL)

	// AGORA-469: tell everyone who follows the old account or is its friend.
	// A friendship cannot move with it, so a friend needs to know to ask again.
	recipients := make([]string, 0, len(follows))
	for _, f := range follows {
		recipients = append(recipients, f.userID)
	}
	recipients = append(recipients, s.localFriendsOf(s.remoteUserIDForActor(oldURL))...)
	newHandle := ""
	if newLocal {
		newHandle = usernameFromActorURL(newURL, s.cfg.InstanceDomain) + "@" + domainFromURL(s.cfg.InstanceDomain)
	} else {
		name := newProfile.PreferredUsername
		if name == "" {
			name = "account"
		}
		newHandle = name + "@" + domainFromURL(newURL)
	}
	s.notifyMoved(oldStubID, recipients, newHandle)

	if newLocal {
		// Following a local account is a friendship here, which a Move cannot
		// create on anyone's behalf. The old account is marked as moved above.
		return
	}
	newStubID, err := s.upsertRemoteAPUser(newURL, newProfile)
	if err != nil {
		log.Printf("federation: caching the new account %s: %v", newURL, err)
		return
	}
	for _, f := range follows {
		s.repointFollow(f, oldURL, newURL, newStubID, newProfile)
	}
	go s.drainAPQueue()
}

// followsOf lists the members who follow actorURL and have not yet been moved
// to the new account.
func (s *Service) followsOf(actorURL string) []movedFollow {
	rows, err := s.db.Query(`
		SELECT follower_user_id, followed_inbox_url, notify, show_in_feed
		FROM ap_following WHERE followed_actor_url = $1`, actorURL)
	if err != nil {
		log.Printf("federation: reading follows of %s: %v", actorURL, err)
		return nil
	}
	defer rows.Close()
	var out []movedFollow
	for rows.Next() {
		var f movedFollow
		if err := rows.Scan(&f.userID, &f.inboxURL, &f.notify, &f.showInFeed); err != nil {
			return nil
		}
		out = append(out, f)
	}
	return out
}

// repointFollow follows the new account for one member in the old one's place,
// carrying over their per-account settings. The old follow is dropped at once
// if the new account takes follows without approval, and otherwise when its
// Accept arrives, so a locked account never leaves the member following
// nobody.
func (s *Service) repointFollow(f movedFollow, oldURL, newURL, newStubID string, newProfile *remoteActorProfile) {
	var blocked bool
	s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM blocks WHERE blocker_id = $1 AND blocked_id = $2)`, f.userID, newStubID).Scan(&blocked)
	if blocked {
		return
	}

	var accepted, inserted bool
	err := s.db.QueryRow(`
		INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted, notify, show_in_feed, moved_from_actor_url)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (follower_user_id, followed_actor_url) DO UPDATE
		  SET moved_from_actor_url = CASE WHEN ap_following.moved_from_actor_url = '' THEN EXCLUDED.moved_from_actor_url
		                                  ELSE ap_following.moved_from_actor_url END,
		      accepted = ap_following.accepted OR EXCLUDED.accepted
		RETURNING accepted, (xmax = 0)
	`, f.userID, newURL, newProfile.Inbox, !newProfile.ManuallyApprovesFollowers, f.notify, f.showInFeed, oldURL).Scan(&accepted, &inserted)
	if err != nil {
		log.Printf("federation: re-pointing %s from %s to %s: %v", f.userID, oldURL, newURL, err)
		return
	}

	// A follow that was already there needs no second request.
	if inserted {
		var username string
		s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, f.userID).Scan(&username)
		if username == "" {
			return
		}
		actor := s.actorURL(username)
		s.enqueueAPDelivery(f.userID, newProfile.Inbox, map[string]any{
			"@context": "https://www.w3.org/ns/activitystreams",
			"id":       actor + fmt.Sprintf("/follows/%d", time.Now().UnixNano()),
			"type":     "Follow",
			"actor":    actor,
			"object":   newURL,
		})
	}
	if accepted {
		s.dropMovedFollow(f.userID, oldURL, newURL)
	}
}

// finishMovedFollow runs when an account accepts a follow: if that follow
// replaces one on an account that moved, the old one is dropped now.
func (s *Service) finishMovedFollow(userID, newURL string) {
	var oldURL string
	s.db.QueryRow(`SELECT moved_from_actor_url FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`,
		userID, newURL).Scan(&oldURL)
	if oldURL != "" {
		s.dropMovedFollow(userID, oldURL, newURL)
	}
}

// dropMovedFollow removes a member's follow of the account that moved and tells
// it, as an unfollow would, then clears the marker on the replacement.
func (s *Service) dropMovedFollow(userID, oldURL, newURL string) {
	var inbox string
	s.db.QueryRow(`SELECT followed_inbox_url FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`,
		userID, oldURL).Scan(&inbox)
	res, _ := s.db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, oldURL)
	s.db.Exec(`UPDATE ap_following SET moved_from_actor_url = '' WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, newURL)

	if n, _ := res.RowsAffected(); n == 0 || inbox == "" {
		return
	}
	var username string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username)
	if username == "" {
		return
	}
	actor := s.actorURL(username)
	s.enqueueAPDelivery(userID, inbox, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + fmt.Sprintf("/undos/%d", time.Now().UnixNano()),
		"type":     "Undo",
		"actor":    actor,
		"object": map[string]any{
			"type":   "Follow",
			"actor":  actor,
			"object": oldURL,
		},
	})
}

// localAccountHasAlias reports whether the local account behind actorURL has
// listed aliasURL in its aliases.
func (s *Service) localAccountHasAlias(actorURL, aliasURL string) bool {
	username := usernameFromActorURL(actorURL, s.cfg.InstanceDomain)
	var ok bool
	s.db.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM user_aliases a JOIN users u ON u.id = a.user_id
			WHERE LOWER(u.username) = LOWER($1) AND u.is_remote = false AND a.actor_url = $2)`,
		username, aliasURL).Scan(&ok)
	return ok
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
