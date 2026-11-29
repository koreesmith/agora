package federation

import (
	"testing"

	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/notifications"
	"github.com/agora-social/agora/internal/store"
)

// AGORA-469: people who follow or are friends with an account that moves are
// told where it went. Friendships do not move with it, so a friend has to ask
// the new account again.

func withNotifications(s *Service, db *store.DB) {
	s.notif = notifications.NewService(db, notifications.NewEmailService(db, &config.Config{}))
}

// movedNotifications returns who was notified, and with what, about actorID.
func movedNotifications(t *testing.T, db *store.DB, actorID string) map[string][]string {
	t.Helper()
	rows, err := db.Query(`SELECT user_id, data FROM notifications WHERE actor_id = $1 AND type = 'account_moved'`, actorID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var u, d string
		rows.Scan(&u, &d)
		out[u] = append(out[u], d)
	}
	return out
}

func makeFriends(t *testing.T, db *store.DB, a, b, status string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO friendships (requester_id, addressee_id, status) VALUES ($1, $2, $3)`, a, b, status); err != nil {
		t.Fatalf("friendship: %v", err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM friendships WHERE requester_id = $1 AND addressee_id = $2`, a, b) })
}

func TestMoveNotifiesFollowersAndFriendsOnce(t *testing.T) {
	s, db := moveTestService(t)
	withNotifications(s, db)
	follower, _ := seedAgora366User(t, db, "agora469_fol", false)
	friend, _ := seedAgora366User(t, db, "agora469_fri", false)
	both, _ := seedAgora366User(t, db, "agora469_both", false)
	pending, _ := seedAgora366User(t, db, "agora469_pen", false)
	stranger, _ := seedAgora366User(t, db, "agora469_str", false)
	r := newMoveRemote(t)
	r.oldMovedTo, r.newAka = r.newURL(), []string{r.oldURL()}

	profile, err := s.fetchActorProfileSignedAsInstance(r.oldURL())
	if err != nil {
		t.Fatal(err)
	}
	oldStub, err := s.upsertRemoteAPUser(r.oldURL(), profile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE ap_actor_url IN ($1, $2)`, r.oldURL(), r.newURL()) })
	t.Cleanup(func() {
		for _, u := range []string{follower, friend, both, pending, stranger} {
			db.Exec(`DELETE FROM notifications WHERE user_id = $1`, u)
		}
	})

	seedFollow(t, db, follower, r.oldURL())
	seedFollow(t, db, both, r.oldURL())
	makeFriends(t, db, friend, oldStub, "accepted")
	makeFriends(t, db, oldStub, both, "accepted") // the other way round, and also a follower
	makeFriends(t, db, pending, oldStub, "pending")

	r.move(s, r.oldURL())
	r.move(s, r.oldURL()) // delivered again

	got := movedNotifications(t, db, oldStub)
	want := "new@" + domainFromURL(r.newURL())
	for name, u := range map[string]string{"a follower": follower, "a friend": friend, "someone who is both": both} {
		if len(got[u]) != 1 || got[u][0] != want {
			t.Errorf("%s was told %v, want exactly one notification naming %s", name, got[u], want)
		}
	}
	for name, u := range map[string]string{"a pending friend": pending, "a stranger": stranger} {
		if len(got[u]) != 0 {
			t.Errorf("%s was told %v, want nothing", name, got[u])
		}
	}
}

func TestMoveAwayNotifiesLocalFriends(t *testing.T) {
	s, db := moveAwayService(t)
	withNotifications(s, db)
	mover, moverName := seedAgora366User(t, db, "agora469_mv", false)
	friend, _ := seedAgora366User(t, db, "agora469_f1", false)
	asked, _ := seedAgora366User(t, db, "agora469_f2", false) // the mover sent the request
	pending, _ := seedAgora366User(t, db, "agora469_f3", false)
	stranger, _ := seedAgora366User(t, db, "agora469_f4", false)
	makeFriends(t, db, friend, mover, "accepted")
	makeFriends(t, db, mover, asked, "accepted")
	makeFriends(t, db, pending, mover, "pending")
	t.Cleanup(func() {
		for _, u := range []string{friend, asked, pending, stranger} {
			db.Exec(`DELETE FROM notifications WHERE user_id = $1`, u)
		}
		db.Exec(`DELETE FROM ap_delivery_queue WHERE actor_user_id = $1`, mover)
	})
	r := newMoveAwayRemote(t)
	r.newAka = []string{s.actorURL(moverName)}

	_, handle, err := s.StartMove(mover, "new@"+r.host)
	if err != nil {
		t.Fatalf("StartMove: %v", err)
	}

	got := movedNotifications(t, db, mover)
	for name, u := range map[string]string{"a friend": friend, "a friend the mover asked": asked} {
		if len(got[u]) != 1 || got[u][0] != handle {
			t.Errorf("%s was told %v, want one notification naming %s", name, got[u], handle)
		}
	}
	for name, u := range map[string]string{"a pending friend": pending, "a stranger": stranger} {
		if len(got[u]) != 0 {
			t.Errorf("%s was told %v, want nothing", name, got[u])
		}
	}
}

// A refused move tells nobody.
func TestRefusedMoveNotifiesNobody(t *testing.T) {
	s, db := moveAwayService(t)
	withNotifications(s, db)
	mover, _ := seedAgora366User(t, db, "agora469_rf", false)
	friend, _ := seedAgora366User(t, db, "agora469_rff", false)
	makeFriends(t, db, friend, mover, "accepted")
	t.Cleanup(func() { db.Exec(`DELETE FROM notifications WHERE user_id = $1`, friend) })
	r := newMoveAwayRemote(t) // the new account does not list this one

	if _, _, err := s.StartMove(mover, "new@"+r.host); err == nil {
		t.Fatal("the move was not refused")
	}
	if n := len(movedNotifications(t, db, mover)[friend]); n != 0 {
		t.Errorf("a friend was told about a move that did not happen (%d)", n)
	}
}
