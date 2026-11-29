package federation

import "log"

// AGORA-469: telling people an account they care about has moved.
//
// A friendship does not move with an account. It is mutual and private to the
// two instances holding it, so the new account's instance cannot tell a real
// continuation from someone asking to be added, and accepting on trust would
// hand out access to friends-only posts. So friends re-friend: they are told
// where the account went and send the new account a friend request, which its
// owner accepts like any other. A follow can move on its own (AGORA-466), but
// the person is told then too.

// notifyMoved tells each recipient that actorID moved to newHandle. It is
// safe to call again for the same move: a recipient already told is skipped.
func (s *Service) notifyMoved(actorID string, recipients []string, newHandle string) {
	if s.notif == nil || actorID == "" || newHandle == "" {
		return
	}
	seen := map[string]bool{}
	for _, userID := range recipients {
		if userID == "" || userID == actorID || seen[userID] {
			continue
		}
		seen[userID] = true
		var told bool
		s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM notifications WHERE user_id = $1 AND actor_id = $2 AND type = 'account_moved' AND data = $3)`,
			userID, actorID, newHandle).Scan(&told)
		if told {
			continue
		}
		s.notif.Create(userID, actorID, "account_moved", "", newHandle)
	}
}

// localFriendsOf returns the local members who have an accepted friendship
// with userID, whichever of them asked.
func (s *Service) localFriendsOf(userID string) []string {
	if userID == "" {
		return nil
	}
	rows, err := s.db.Query(`
		SELECT u.id
		FROM friendships f
		JOIN users u ON u.id = CASE WHEN f.requester_id = $1 THEN f.addressee_id ELSE f.requester_id END
		WHERE f.status = 'accepted' AND (f.requester_id = $1 OR f.addressee_id = $1) AND u.is_remote = false`, userID)
	if err != nil {
		log.Printf("federation: reading friends of %s: %v", userID, err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}
