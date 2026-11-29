package federation

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/agora-social/agora/internal/alttext"
	"github.com/agora-social/agora/internal/auth"
	"github.com/agora-social/agora/internal/linkify"
	"github.com/agora-social/agora/internal/mediacache"
	"github.com/agora-social/agora/internal/store"
)

// Standard ActivityPub support — WebFinger, actor documents, HTTP-Signature
// verified Follow/Undo, an outbox, and signed outbound Create/Delete delivery
// to followers. This lives alongside the older custom Agora-to-Agora protocol
// in federation.go and inbox.go without altering it: real fediverse software
// (Mastodon, Pleroma, ...) only ever speaks the code in this file.

// ── Actor identity ───────────────────────────────────────────────────────────

type apUser struct {
	ID          string
	Username    string
	DisplayName string
	Bio         string
	AvatarURL   string
	CoverURL    string
	PubKeyPEM   string
	PrivKeyPEM  string
	// Private is only ever true when this row came back from
	// apEligibleUserIdentityOnly (AGORA-366). apEligibleUser itself never
	// returns a private profile at all, so callers using that one can ignore
	// this field entirely.
	Private bool
}

// apEligibleUser returns the given local username if it's eligible to be
// resolved as an ActivityPub actor: exists, local, not private, not
// scheduled for deletion. Also checks the instance-wide activityPubEnabled()
// setting (AGORA-156), not the same thing despite the similar name: that
// one is an admin-controlled instance_settings key, a full kill switch for
// the whole instance. Used by every AP discovery endpoint (WebFinger, actor
// doc, Outbox, Followers, inbound Follow) so this eligibility rule stays in
// exactly one place.
//
// AGORA-365: deliberately does NOT check the per-account activitypub_enabled
// opt-out. That flag's own Settings copy is framed entirely as "talk to
// Mastodon and the rest of the fediverse", but WebFinger and actor
// resolution are also the only mechanism Agora-to-Agora federation has for
// finding someone on a directly peered instance (there is no separate,
// signed "this GET came from a trusted Agora peer, not a random fediverse
// server" channel; both are the identical anonymous, unauthenticated
// request). Gating discovery on it meant a user who opted out of Mastodon
// specifically also became unfindable by an instance their own admin chose
// to peer with deliberately, which is a narrower, admin-curated trust
// relationship, not the same thing.
//
// activitypub_enabled keeps its effect everywhere else: DeliverLike,
// broadcasting posts/DMs/reposts, and every outbound path still check it, so
// turning it off still means "my content and activity are never pushed out
// over ActivityPub." It no longer also means "nobody can find or friend me,"
// which profile_private already covers and is the actual privacy control
// every other discovery surface in this codebase (search/users,
// federation/search) already keys on.
func (s *Service) apEligibleUser(handle string) (*apUser, bool) {
	if !s.activityPubEnabled() {
		return nil, false
	}
	var u apUser
	err := s.db.QueryRow(`
		SELECT id, username, display_name, bio, avatar_url, cover_url,
		       federation_public_key, federation_private_key
		FROM users
		WHERE LOWER(username) = LOWER($1) AND is_remote = false AND profile_private = false
		  AND deletion_scheduled_at IS NULL
	`, handle).Scan(&u.ID, &u.Username, &u.DisplayName, &u.Bio, &u.AvatarURL, &u.CoverURL, &u.PubKeyPEM, &u.PrivKeyPEM)
	if err != nil {
		return nil, false
	}
	return &u, true
}

// apEligibleUserIdentityOnly is apEligibleUser without the profile_private
// requirement (AGORA-366): a private profile is invisible to browsing or
// search either way (neither ever queried through here), but someone who
// already has the exact handle should be able to confirm the account exists
// and send a friend request, the same way a private account elsewhere still
// turns up for an exact-username lookup even though it never appears in
// search results.
//
// Deliberately narrow in what uses it. WebFinger and the actor document
// (redacting content for a private profile, see writeActorObject) are safe:
// neither ever handed out more than identity. A friend request is safe for
// the same reason apEligibleUser's own doc comment gives for dropping
// activitypub_enabled: it creates a pending request Agora's own model
// already requires the recipient to accept before anything is shared, not an
// automatic relationship. Outbox, Followers, Following, and a plain
// (non-friend-request) Follow all keep using apEligibleUser instead, on
// purpose: those hand out actual posts and social-graph data, or would let
// a private profile be auto-followed by any fediverse account, which is a
// real content exposure this function is not meant to allow.
func (s *Service) apEligibleUserIdentityOnly(handle string) (*apUser, bool) {
	if !s.activityPubEnabled() {
		return nil, false
	}
	var u apUser
	err := s.db.QueryRow(`
		SELECT id, username, display_name, bio, avatar_url, cover_url,
		       federation_public_key, federation_private_key, profile_private
		FROM users
		WHERE LOWER(username) = LOWER($1) AND is_remote = false AND deletion_scheduled_at IS NULL
	`, handle).Scan(&u.ID, &u.Username, &u.DisplayName, &u.Bio, &u.AvatarURL, &u.CoverURL, &u.PubKeyPEM, &u.PrivKeyPEM, &u.Private)
	if err != nil {
		return nil, false
	}
	return &u, true
}

// absoluteURL resolves a possibly-relative URL (e.g. an avatar path like
// "/uploads/avatars/xyz.jpg", stored relative because the SPA resolves it
// against its own origin) against the instance domain, so it's dereferenceable
// by remote fediverse servers. Already-absolute URLs pass through unchanged.
func (s *Service) absoluteURL(u string) string {
	if u == "" || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return strings.TrimRight(s.cfg.InstanceDomain, "/") + "/" + strings.TrimLeft(u, "/")
}

func (s *Service) actorURL(username string) string {
	return strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/users/" + username
}

func (s *Service) actorKeyID(username string) string {
	return s.actorURL(username) + "#main-key"
}

// ── Page actor identity (AGORA-115) ──────────────────────────────────────────
//
// A page gets its own ActivityPub actor, distinct from any of its members'
// personal user actors, at a separate /federation/pages/{slug} path so
// inbound object URLs are unambiguous about which kind of local actor they
// name.

type apPage struct {
	ID          string
	Slug        string
	DisplayName string
	Bio         string
	AvatarURL   string
	PubKeyPEM   string
	PrivKeyPEM  string
}

// apEligiblePage mirrors apEligibleUser (see AGORA-365 there for why it no
// longer checks the per-account/page activitypub_enabled opt-out): requires
// the instance-wide activityPubEnabled() toggle and the page to be public.
func (s *Service) apEligiblePage(slug string) (*apPage, bool) {
	if !s.activityPubEnabled() {
		return nil, false
	}
	var p apPage
	err := s.db.QueryRow(`
		SELECT id, slug, display_name, bio, avatar_url,
		       federation_public_key, federation_private_key
		FROM pages
		WHERE LOWER(slug) = LOWER($1) AND privacy = 'public'
	`, slug).Scan(&p.ID, &p.Slug, &p.DisplayName, &p.Bio, &p.AvatarURL, &p.PubKeyPEM, &p.PrivKeyPEM)
	if err != nil {
		return nil, false
	}
	return &p, true
}

func (s *Service) pageActorURL(slug string) string {
	return strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/pages/" + slug
}

func (s *Service) pageActorKeyID(slug string) string {
	return s.pageActorURL(slug) + "#main-key"
}

// ── Per-user RSA keys ─────────────────────────────────────────────────────────
//
// Standard HTTP Signatures (unlike the custom protocol's single instance-wide
// Ed25519 key) require each actor to have its own key, referenced by a keyId
// URL. We reuse the existing-but-previously-unused users.federation_public_key
// / federation_private_key TEXT columns to store the PEM-encoded pair.

func (s *Service) getOrCreateUserKeyPair(userID, pubPEM, privPEM string) (string, string, *rsa.PrivateKey, error) {
	if pubPEM != "" && privPEM != "" {
		if priv, err := parseRSAPrivateKeyPEM(privPEM); err == nil {
			return pubPEM, privPEM, priv, nil
		}
		// Fall through and regenerate if the stored PEM is somehow unparseable.
	}

	pubPEMOut, privPEMOut, priv, err := generateRSAKeyPairPEM()
	if err != nil {
		return "", "", nil, err
	}

	if _, err := s.db.Exec(`
		UPDATE users SET federation_public_key = $1, federation_private_key = $2 WHERE id = $3
	`, pubPEMOut, privPEMOut, userID); err != nil {
		return "", "", nil, err
	}

	log.Printf("federation: generated new RSA keypair for user %s", userID)
	return pubPEMOut, privPEMOut, priv, nil
}

// generateRSAKeyPairPEM generates a fresh RSA-2048 keypair, PEM-encoded —
// the pure-crypto part shared by getOrCreateUserKeyPair and
// getOrCreatePageKeyPair (AGORA-115), which differ only in which table they
// persist the result to.
func generateRSAKeyPairPEM() (pubPEM, privPEM string, priv *rsa.PrivateKey, err error) {
	priv, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", nil, err
	}

	privBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", nil, err
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privBytes}))

	pubBytes, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return "", "", nil, err
	}
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes}))

	return pubPEM, privPEM, priv, nil
}

// getOrCreatePageKeyPair mirrors getOrCreateUserKeyPair but for a Page actor
// (AGORA-115) — a page's federation identity is independent of any member's
// personal user key, so it gets its own RSA-2048 keypair stored on the
// pages row itself.
func (s *Service) getOrCreatePageKeyPair(pageID, pubPEM, privPEM string) (string, string, *rsa.PrivateKey, error) {
	if pubPEM != "" && privPEM != "" {
		if priv, err := parseRSAPrivateKeyPEM(privPEM); err == nil {
			return pubPEM, privPEM, priv, nil
		}
	}

	pubPEMOut, privPEMOut, priv, err := generateRSAKeyPairPEM()
	if err != nil {
		return "", "", nil, err
	}

	if _, err := s.db.Exec(`
		UPDATE pages SET federation_public_key = $1, federation_private_key = $2 WHERE id = $3
	`, pubPEMOut, privPEMOut, pageID); err != nil {
		return "", "", nil, err
	}

	log.Printf("federation: generated new RSA keypair for page %s", pageID)
	return pubPEMOut, privPEMOut, priv, nil
}

// ── WebFinger / host-meta ─────────────────────────────────────────────────────

func (s *Service) WebFinger(w http.ResponseWriter, r *http.Request) {
	resource := r.URL.Query().Get("resource")
	if !strings.HasPrefix(resource, "acct:") {
		writeError(w, 400, "invalid resource")
		return
	}
	acct := strings.TrimPrefix(resource, "acct:")
	parts := strings.SplitN(acct, "@", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeError(w, 400, "invalid resource")
		return
	}
	username, domain := parts[0], parts[1]

	localDomain := domainFromURL(s.cfg.InstanceDomain)
	if !strings.EqualFold(domain, localDomain) {
		writeError(w, 404, "not found")
		return
	}

	// AGORA-366: identity-only resolution, not apEligibleUser. This response
	// is already just a subject and an actor URL, nothing a private profile
	// would consider content, so a caller who already has the exact handle
	// gets the same "yes, this exists" answer a private account elsewhere
	// gives an exact-username lookup, without ever turning up in search.
	if u, ok := s.apEligibleUserIdentityOnly(username); ok {
		actor := s.actorURL(u.Username)
		profile := strings.TrimRight(s.cfg.InstanceDomain, "/") + "/profile/" + u.Username

		w.Header().Set("Content-Type", "application/jrd+json")
		json.NewEncoder(w).Encode(map[string]any{
			"subject": "acct:" + u.Username + "@" + localDomain,
			"aliases": []string{actor},
			"links": []map[string]string{
				{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": profile},
				{"rel": "self", "type": "application/activity+json", "href": actor},
			},
		})
		return
	}

	// AGORA-115: fall back to a page if no user matches this handle. WebFinger's
	// namespace doesn't distinguish "user" vs "page" — on a slug/username
	// collision the user wins (checked first above), a documented edge case
	// rather than one this endpoint tries to fully resolve.
	p, ok := s.apEligiblePage(username)
	if !ok {
		writeError(w, 404, "not found")
		return
	}
	actor := s.pageActorURL(p.Slug)
	profile := strings.TrimRight(s.cfg.InstanceDomain, "/") + "/pages/" + p.Slug

	w.Header().Set("Content-Type", "application/jrd+json")
	json.NewEncoder(w).Encode(map[string]any{
		"subject": "acct:" + p.Slug + "@" + localDomain,
		"aliases": []string{actor},
		"links": []map[string]string{
			{"rel": "http://webfinger.net/rel/profile-page", "type": "text/html", "href": profile},
			{"rel": "self", "type": "application/activity+json", "href": actor},
		},
	})
}

func (s *Service) HostMeta(w http.ResponseWriter, r *http.Request) {
	if !s.activityPubEnabled() {
		writeError(w, 404, "not found")
		return
	}
	domain := strings.TrimRight(s.cfg.InstanceDomain, "/")
	w.Header().Set("Content-Type", "application/xrd+xml; charset=utf-8")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<XRD xmlns="http://docs.oasis-open.org/ns/xri/xrd-1.0">
  <Link rel="lrdd" type="application/xrd+xml" template="%s/.well-known/webfinger?resource={uri}"/>
</XRD>`, domain)
}

// ── Actor document ────────────────────────────────────────────────────────────
//
// Called from GetUser (federation.go) when the request Accept header asks for
// ActivityPub JSON. The legacy flat-JSON response GetUser returns otherwise is
// untouched.

// AGORA-366: identity-only resolution, not apEligibleUser, so a private
// profile's actor document resolves too, rather than the friend-request flow
// having a WebFinger entry that then 404s on the very next step. A private
// profile's object below is stripped of everything but the protocol-required
// fields, no name, no bio, no avatar or cover, so the fact that this
// resolves at all costs it nothing beyond confirming the handle exists,
// which the caller already knew going in.
//
// AGORA-381: except to a friend. A signed fetch whose signer is an accepted
// friend of the profile gets the full object, which is how a friend's
// instance gets their avatar and cover at all. r may be nil (no requester),
// which always gets the redacted object.
func (s *Service) writeActorObject(w http.ResponseWriter, r *http.Request, handle string) {
	u, ok := s.apEligibleUserIdentityOnly(handle)
	if !ok {
		writeError(w, 404, "user not found")
		return
	}
	full := !u.Private || s.isFriendFetch(r, u.ID)

	pubPEM, _, _, err := s.getOrCreateUserKeyPair(u.ID, u.PubKeyPEM, u.PrivKeyPEM)
	if err != nil {
		writeError(w, 500, "key error")
		return
	}

	actor := s.actorURL(u.Username)
	obj := map[string]any{
		"@context": []string{
			"https://www.w3.org/ns/activitystreams",
			"https://w3id.org/security/v1",
		},
		"id":                 actor,
		"type":               "Person",
		"preferredUsername":  u.Username,
		"inbox":              strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/inbox",
		"outbox":             actor + "/outbox",
		"followers":          actor + "/followers",
		"following":          actor + "/following",
		"url":                strings.TrimRight(s.cfg.InstanceDomain, "/") + "/profile/" + u.Username,
		"publicKey": map[string]string{
			"id":           actor + "#main-key",
			"owner":        actor,
			"publicKeyPem": pubPEM,
		},
		// A plain Follow of a private profile is never honored (only a friend
		// request gets through), so say so the way Mastodon does for a locked
		// account. Without it a following server reads the omission as "no
		// gate" and treats the follow as done the moment it's sent.
		"manuallyApprovesFollowers": u.Private,
	}
	// AGORA-465: published on the identity-only document too, since a private
	// profile has to be movable to as well. It names accounts, not content.
	if aka := s.aliasURLs(u.ID); len(aka) > 0 {
		obj["alsoKnownAs"] = aka
	}
	// AGORA-468: a moved account stays up as a redirect, so servers slow to act
	// on the Move can still find where it went.
	if to := s.movedTo(u.ID); to != "" {
		obj["movedTo"] = to
	}
	if full {
		obj["name"] = u.DisplayName
		obj["summary"] = u.Bio
		if u.AvatarURL != "" {
			obj["icon"] = map[string]string{"type": "Image", "url": s.absoluteURL(u.AvatarURL)}
		}
		// "image" is the ActivityStreams Actor field Mastodon/Pleroma render as
		// the profile header/banner, the "icon" field's counterpart. It was never
		// set at all, so a remote follower's client never had a cover photo to
		// show for this user regardless of anything on the receiving end.
		if u.CoverURL != "" {
			obj["image"] = map[string]string{"type": "Image", "url": s.absoluteURL(u.CoverURL)}
		}
	}

	w.Header().Set("Content-Type", "application/activity+json")
	if u.Private {
		// The body depends on who signed the request, so nothing between here
		// and the requester may cache it and hand a friend's copy to anyone else.
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Vary", "Signature")
	}
	json.NewEncoder(w).Encode(obj)
}

// isFriendFetch (AGORA-381) reports whether r is a signed fetch by an
// accepted friend of localUserID. The signature is checked against cached
// keys only (verifySignedFetchCached explains why), and the signer must be
// the friend's own actor, not just someone on the same instance.
func (s *Service) isFriendFetch(r *http.Request, localUserID string) bool {
	if r == nil || r.Header.Get("Signature") == "" {
		return false
	}
	signer, err := s.verifySignedFetchCached(r)
	if err != nil {
		return false
	}
	// isAcceptedFriendByActor resolves through remoteUserIDForActor, so a
	// friend made over the legacy protocol, whose stub may have no
	// ap_actor_url, still counts.
	return s.isAcceptedFriendByActor(localUserID, signer)
}

// BroadcastActorUpdate delivers a signed Update(Person) activity to every
// ActivityPub follower (AGORA-242) — the actor-level counterpart to
// BroadcastUpdatePost. Without this, a remote server that fetched this
// user's actor doc once (typically on first Follow) never learns of any
// later change: unlike a Note, a Person's icon/name/summary aren't
// resurfaced by any other activity, so an avatar or display-name edit sat
// invisibly on this end forever from the follower's point of view. Rebuilds
// the exact same object writeActorObject serves, since that's the
// authoritative current shape a follower should end up caching.
func (s *Service) BroadcastActorUpdate(userID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1 AND is_remote = false`, userID).Scan(&username); err != nil {
		return
	}
	// AGORA-381: identity-only, so a private profile is no longer skipped
	// outright. It goes to its friends alone (below), the same audience
	// writeActorObject shows the full profile to.
	u, ok := s.apEligibleUserIdentityOnly(username)
	if !ok {
		return
	}
	pubPEM, _, _, err := s.getOrCreateUserKeyPair(u.ID, u.PubKeyPEM, u.PrivKeyPEM)
	if err != nil {
		return
	}

	actor := s.actorURL(u.Username)
	person := map[string]any{
		"id":                 actor,
		"type":               "Person",
		"preferredUsername":  u.Username,
		"name":               u.DisplayName,
		"summary":            u.Bio,
		"inbox":              strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/inbox",
		"outbox":             actor + "/outbox",
		"followers":          actor + "/followers",
		"following":          actor + "/following",
		"url":                strings.TrimRight(s.cfg.InstanceDomain, "/") + "/profile/" + u.Username,
		"publicKey": map[string]string{
			"id":           actor + "#main-key",
			"owner":        actor,
			"publicKeyPem": pubPEM,
		},
		"manuallyApprovesFollowers": u.Private,
	}
	if aka := s.aliasURLs(u.ID); len(aka) > 0 {
		person["alsoKnownAs"] = aka
	}
	if to := s.movedTo(u.ID); to != "" {
		person["movedTo"] = to
	}
	if u.AvatarURL != "" {
		person["icon"] = map[string]string{"type": "Image", "url": s.absoluteURL(u.AvatarURL)}
	}
	if u.CoverURL != "" {
		person["image"] = map[string]string{"type": "Image", "url": s.absoluteURL(u.CoverURL)}
	}

	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       fmt.Sprintf("%s/updates/%d", actor, time.Now().UnixNano()),
		"type":     "Update",
		"actor":    actor,
		"to":       []string{"https://www.w3.org/ns/activitystreams#Public"},
		"object":   person,
	}
	if !u.Private {
		s.deliverToFollowers(userID, activity)
		return
	}

	friends := s.remoteFriendInboxes(userID)
	if len(friends) == 0 {
		return
	}
	var to []string
	for actorURL := range friends {
		to = append(to, actorURL)
	}
	activity["to"] = to
	delivered := map[string]bool{}
	for _, inbox := range friends {
		// Agora advertises one shared inbox, so several friends on the same
		// instance would otherwise get the same activity once each.
		if !delivered[inbox] {
			delivered[inbox] = true
			s.enqueueAPDelivery(userID, inbox, activity)
		}
	}
}

// remoteFriendInboxes (AGORA-381) maps each accepted remote friend's actor URL
// to their inbox, for activities meant for friends and nobody else.
func (s *Service) remoteFriendInboxes(userID string) map[string]string {
	rows, err := s.db.Query(`
		SELECT r.ap_actor_url, r.ap_inbox_url
		  FROM friendships f
		  JOIN users r ON r.id = CASE WHEN f.requester_id = $1 THEN f.addressee_id ELSE f.requester_id END
		 WHERE f.status = 'accepted' AND (f.requester_id = $1 OR f.addressee_id = $1)
		   AND r.is_remote = true AND COALESCE(r.ap_actor_url, '') != '' AND COALESCE(r.ap_inbox_url, '') != ''
	`, userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var a, inbox string
		if rows.Scan(&a, &inbox) == nil {
			out[a] = inbox
		}
	}
	return out
}

// ── Instance actor (AGORA-219) ────────────────────────────────────────────────
//
// A relay subscription (AGORA-220) is a handshake between two *servers*, not
// a user and a server — neither of the two actor kinds above fits. This is a
// third and last kind of local actor: exactly one per instance, used only
// for relay Follow/Undo/Announce traffic, never surfaced to end users the
// way a profile or page is.

func (s *Service) instanceActorURL() string {
	return strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/instance"
}

func (s *Service) instanceActorKeyID() string {
	return s.instanceActorURL() + "#main-key"
}

// getOrCreateInstanceKeyPair mirrors getOrCreateUserKeyPair/
// getOrCreatePageKeyPair, but the instance actor has no owning row of its own
// to persist keys on. Stored under instance_settings instead, under key
// names distinct from the legacy Agora-to-Agora protocol's own instance-wide
// key (federation_public_key/federation_private_key — Ed25519, base64,
// federation.go's getOrCreateKeyPair) despite the similar name: this pair is
// RSA/PEM, matching the per-user/per-page convention standard ActivityPub
// HTTP Signatures require. Deliberately absent from admin.go's
// adminEditableSettings allowlist, so it's never serialized to the frontend.
func (s *Service) getOrCreateInstanceKeyPair() (string, string, *rsa.PrivateKey, error) {
	var pubPEM, privPEM string
	s.db.QueryRow(`SELECT value FROM instance_settings WHERE key = 'instance_actor_public_key'`).Scan(&pubPEM)
	s.db.QueryRow(`SELECT value FROM instance_settings WHERE key = 'instance_actor_private_key'`).Scan(&privPEM)

	if pubPEM != "" && privPEM != "" {
		if priv, err := parseRSAPrivateKeyPEM(privPEM); err == nil {
			return pubPEM, privPEM, priv, nil
		}
		// Fall through and regenerate if the stored PEM is somehow unparseable.
	}

	pubPEMOut, privPEMOut, priv, err := generateRSAKeyPairPEM()
	if err != nil {
		return "", "", nil, err
	}

	s.db.Exec(`INSERT INTO instance_settings (key, value) VALUES ('instance_actor_public_key', $1) ON CONFLICT (key) DO UPDATE SET value = $1`, pubPEMOut)
	s.db.Exec(`INSERT INTO instance_settings (key, value) VALUES ('instance_actor_private_key', $1) ON CONFLICT (key) DO UPDATE SET value = $1`, privPEMOut)

	log.Printf("federation: generated new RSA keypair for instance actor")
	return pubPEMOut, privPEMOut, priv, nil
}

// GetInstanceActor serves the instance-wide actor document at
// /federation/instance — an ActivityPub "Application" actor, the same type
// Mastodon's own instance actor uses. Unlike a Person/user actor there's no
// profile page to link to and no preferredUsername a WebFinger lookup needs
// to resolve — nothing outside this instance's own relay subscriptions ever
// looks this actor up by handle, only dereferences it directly by URL (the
// same way a relay's own actor is dereferenced back, in fetchActorProfileSignedAsInstance).
func (s *Service) GetInstanceActor(w http.ResponseWriter, r *http.Request) {
	if !s.activityPubEnabled() {
		writeError(w, 404, "not found")
		return
	}
	pubPEM, _, _, err := s.getOrCreateInstanceKeyPair()
	if err != nil {
		writeError(w, 500, "key error")
		return
	}
	actor := s.instanceActorURL()
	obj := map[string]any{
		"@context": []string{
			"https://www.w3.org/ns/activitystreams",
			"https://w3id.org/security/v1",
		},
		"id":     actor,
		"type":   "Application",
		"name":   "Relay",
		"inbox":  strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/inbox",
		"outbox": actor + "/outbox",
		"publicKey": map[string]string{
			"id":           actor + "#main-key",
			"owner":        actor,
			"publicKeyPem": pubPEM,
		},
	}
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(obj)
}

// InstanceActorOutbox serves an empty OrderedCollection — the instance actor
// never posts anything itself, it only sends Follow/Undo(Follow) to relays,
// but an outbox at the URL the actor document advertises is still expected
// to resolve to *something* by AP crawlers that check.
func (s *Service) InstanceActorOutbox(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":     "https://www.w3.org/ns/activitystreams",
		"id":           s.instanceActorURL() + "/outbox",
		"type":         "OrderedCollection",
		"totalItems":   0,
		"orderedItems": []any{},
	})
}

// ── Outbox ─────────────────────────────────────────────────────────────────────

func (s *Service) Outbox(w http.ResponseWriter, r *http.Request) {
	handle := chi.URLParam(r, "handle")
	u, ok := s.apEligibleUser(handle)
	if !ok {
		writeError(w, 404, "user not found")
		return
	}
	actor := s.actorURL(u.Username)

	// MVP: a single page of the most recent public posts, not a fully
	// paginated OrderedCollection — enough for AP crawlers/Mastodon's
	// initial fetch when someone follows this actor.
	rows, err := s.db.Query(`
		SELECT id, content, content_warning, created_at
		FROM posts
		WHERE author_id = $1 AND visibility = 'public' AND parent_id IS NULL
		  AND deleted_at IS NULL AND is_remote = false
		ORDER BY created_at DESC
		LIMIT 20
	`, u.ID)
	if err != nil {
		writeError(w, 500, "db error")
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var id, content, contentWarning string
		var createdAt time.Time
		if err := rows.Scan(&id, &content, &contentWarning, &createdAt); err != nil {
			continue
		}
		items = append(items, s.buildCreateActivity(actor, id, content, createdAt, "", contentWarning))
	}
	if items == nil {
		items = []map[string]any{}
	}

	// AGORA-422: totalItems is what Mastodon shows as the account's post
	// count; len(items) is only the 20-post page above, so it capped at 20.
	var total int
	s.db.QueryRow(`
		SELECT COUNT(*) FROM posts
		WHERE author_id = $1 AND visibility = 'public' AND parent_id IS NULL
		  AND deleted_at IS NULL AND is_remote = false
	`, u.ID).Scan(&total)

	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":     "https://www.w3.org/ns/activitystreams",
		"id":           actor + "/outbox",
		"type":         "OrderedCollection",
		"totalItems":   total,
		"orderedItems": items,
	})
}

// GetPost serves a single local post's ActivityPub object representation at
// its own object URL (.../federation/users/{handle}/posts/{postID}).
//
// AGORA-357: this route never existed — buildNoteObject has always minted
// that exact URL as objID (the "id" of every Create/Update/Announce this
// instance sends), but nothing ever served a GET on it, so any remote
// server dereferencing a post by its own object id got a 404. That breaks
// more than a direct lookup: Mastodon fetches a boosted, quoted, or
// mentioned object by its id to render it, so a boost of one of this
// instance's own posts could deliver successfully as an Announce activity
// and still never display anything on the receiving end, because the
// object it pointed at was unfetchable.
//
// Scoped to top-level posts only (parent_id IS NULL), mirroring Outbox's
// own scope restriction just above — serving a reply/comment's object here
// too is a separate follow-up, not attempted here.
func (s *Service) GetPost(w http.ResponseWriter, r *http.Request) {
	handle := chi.URLParam(r, "handle")
	postID := chi.URLParam(r, "postID")

	// AGORA-411: this object URL is the "original" link another instance
	// shares for one of our posts, so a person following it in a browser is
	// sent to the readable post page instead of being handed raw JSON. That
	// page applies the same visibility rules as everywhere else.
	if wantsHTML(r) {
		http.Redirect(w, r, strings.TrimRight(s.cfg.InstanceDomain, "/")+"/post/"+url.PathEscape(postID), http.StatusFound)
		return
	}

	u, ok := s.apEligibleUser(handle)
	if !ok {
		writeError(w, 404, "user not found")
		return
	}

	var content, contentWarning, visibility, authorID string
	var isRemote bool
	var createdAt time.Time
	err := s.db.QueryRow(`
		SELECT content, content_warning, visibility, author_id, is_remote, created_at
		FROM posts
		WHERE id = $1 AND parent_id IS NULL AND deleted_at IS NULL
	`, postID).Scan(&content, &contentWarning, &visibility, &authorID, &isRemote, &createdAt)
	if err != nil || authorID != u.ID || isRemote || visibility != "public" {
		writeError(w, 404, "post not found")
		return
	}

	note := s.buildNoteObject(s.actorURL(u.Username), postID, content, createdAt, "", contentWarning)
	note["@context"] = "https://www.w3.org/ns/activitystreams"

	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(note)
}

// buildCreateActivity builds a Create activity wrapping a Note, used by the
// Outbox (historical posts), BroadcastPublicPost (new top-level posts), and
// DeliverReply (comment replies — inReplyTo set, to targeted at the
// recipient instead of just Public).
// buildNoteObject builds the ActivityPub Note object for a post or comment,
// shared by Create (new post, AGORA-145) and Update (edited post, AGORA-150)
// activities. A non-empty contentWarning maps to Note.summary — the standard
// ActivityPub content-warning mechanism (AGORA-154): Mastodon and other
// fediverse clients show content behind a reveal prompt when it's set.
func (s *Service) buildNoteObject(actor, postID, content string, createdAt time.Time, inReplyTo, contentWarning string) map[string]any {
	objID := actor + "/posts/" + postID
	published := createdAt.UTC().Format(time.RFC3339)
	note := map[string]any{
		"id":           objID,
		"type":         "Note",
		"attributedTo": actor,
		"content":      plainTextToHTML(content),
		"published":    published,
		"to":           []string{"https://www.w3.org/ns/activitystreams#Public"},
		"cc":           []string{actor + "/followers"},
		// AGORA-255: FEP-044f — without an explicit interactionPolicy,
		// Mastodon 4.4+ won't offer a quote button on this post at all
		// (boosts are unaffected; they predate this and aren't gated by it).
		// automaticApproval: Public mirrors how open reposting/boosting of
		// these same posts already is — anyone who could boost it can quote
		// it too, no separate manual-approval queue.
		"interactionPolicy": map[string]any{
			"canQuote": map[string]any{
				"automaticApproval": "https://www.w3.org/ns/activitystreams#Public",
			},
		},
	}
	if inReplyTo != "" {
		note["inReplyTo"] = inReplyTo
	}
	if contentWarning != "" {
		// AGORA-224: Mastodon (and most other AP software) only treats a
		// post as content-warned if "sensitive" is true — "summary" alone
		// is not enough. Without this, the post shows up on the fediverse
		// with its content fully visible and no warning at all, silently
		// dropping the author's own trigger warning.
		note["summary"] = contentWarning
		note["sensitive"] = true
	}
	// AGORA-152: attach images so they render on Mastodon etc., not just as a
	// caption with no photo. Queried here (rather than threaded through every
	// caller) to keep buildCreateActivity/buildUpdateActivity's signatures stable.
	if images := s.postImages(postID); len(images) > 0 {
		attachments := make([]map[string]any, 0, len(images))
		for _, img := range images {
			a := map[string]any{
				"type":      "Image",
				"mediaType": guessImageMediaType(img.URL),
				"url":       img.URL,
			}
			// AGORA-400: Mastodon and most AP software read an attachment's
			// description from "name".
			if img.Alt != "" {
				a["name"] = img.Alt
			}
			attachments = append(attachments, a)
		}
		note["attachment"] = attachments
	}
	// AGORA-368: same reasoning as the image block above, video was never
	// attached at all, so a video post federated as text-only. Independent
	// of the image check (not an else) rather than a replacement for it,
	// since a post could in principle carry both; the compose UI keeps them
	// mutually exclusive today, but nothing here needs to assume that.
	if videoURL, thumbURL := s.postVideoURL(postID); videoURL != "" {
		// AGORA-445: a "Document" with a video mediaType is how Mastodon
		// sends video and what Loops documents for its own (FEDERATION.md,
		// Outbound > Create). Agora used to say "Video", which is a valid
		// ActivityStreams type but not one receivers are known to expect on
		// an attachment; mediaType is what they read either way, and every
		// receiver that handles the common shape handles this one.
		video := map[string]any{
			"type":      "Document",
			"mediaType": "video/mp4",
			"url":       videoURL,
		}
		if thumbURL != "" {
			video["icon"] = map[string]string{"type": "Image", "url": thumbURL}
		}
		// AGORA-437: lets a receiving app lay the video out before it loads.
		if m := s.postVideoShape(postID); m.known() {
			if m.Width > 0 && m.Height > 0 {
				video["width"], video["height"] = m.Width, m.Height
			}
			if m.DurationMs > 0 {
				video["duration"] = isoDurationFromMs(m.DurationMs)
			}
		}
		existing, _ := note["attachment"].([]map[string]any)
		note["attachment"] = append(existing, video)
	}
	return note
}

// postImage is one image attached to a post, with its description
// (AGORA-400; "" when it has none).
type postImage struct {
	URL string
	Alt string
}

// postImages returns the images attached to a post or comment, resolved
// to absolute URLs for remote consumption. Posts with 2+ images use
// post_photos (AGORA-93); everything else (including comments, which only
// ever have one) uses the single image_url column.
func (s *Service) postImages(postID string) []postImage {
	rows, err := s.db.Query(`SELECT url, alt FROM post_photos WHERE post_id = $1 ORDER BY position ASC`, postID)
	if err == nil {
		defer rows.Close()
		var images []postImage
		for rows.Next() {
			var u, alt string
			if rows.Scan(&u, &alt) == nil && u != "" {
				images = append(images, postImage{URL: s.absoluteURL(u), Alt: alt})
			}
		}
		if len(images) > 0 {
			return images
		}
	}
	var imageURL, imageAlt string
	s.db.QueryRow(`SELECT image_url, image_alt FROM posts WHERE id = $1`, postID).Scan(&imageURL, &imageAlt)
	if imageURL != "" {
		return []postImage{{URL: s.absoluteURL(imageURL), Alt: imageAlt}}
	}
	return nil
}

// postVideoURL returns a post's attached video (and its poster thumbnail, if
// any) as absolute URLs, mirroring postImages (AGORA-368). A post has at
// most one video (AGORA-137's own composer treats video and photos as
// mutually exclusive), so unlike post_photos there's no ordered multi-row
// table behind it, just the posts row's own two columns.
func (s *Service) postVideoURL(postID string) (videoURL, thumbURL string) {
	var v, t string
	s.db.QueryRow(`SELECT video_url, video_thumb_url FROM posts WHERE id = $1`, postID).Scan(&v, &t)
	if v == "" {
		return "", ""
	}
	if t != "" {
		t = s.absoluteURL(t)
	}
	return s.absoluteURL(v), t
}

func guessImageMediaType(url string) string {
	lower := strings.ToLower(url)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

// buildCreateActivity wraps a Note in a Create activity, used by the Outbox
// (historical posts), BroadcastPublicPost (new top-level posts), and
// DeliverReply (comment replies).
func (s *Service) buildCreateActivity(actor, postID, content string, createdAt time.Time, inReplyTo, contentWarning string) map[string]any {
	note := s.buildNoteObject(actor, postID, content, createdAt, inReplyTo, contentWarning)
	return s.wrapCreateActivity(actor, postID, note)
}

// outboundPoll holds the data needed to render a local poll as an
// ActivityPub Question object (AGORA-277) — the outbound mirror of
// parseAPPoll/applyInboundPoll (AGORA-210), which already parse this same
// shape coming from a remote Mastodon poll.
type outboundPoll struct {
	Options   []string
	Multiple  bool
	ExpiresAt *time.Time
}

// buildQuestionObject builds the ActivityPub Question object for a poll
// post: oneOf for single-choice, anyOf for multiple-choice, per the
// Mastodon/ActivityStreams poll convention parseAPPoll already expects on
// the inbound side.
func (s *Service) buildQuestionObject(actor, postID, content string, createdAt time.Time, contentWarning string, poll *outboundPoll) map[string]any {
	note := s.buildNoteObject(actor, postID, content, createdAt, "", contentWarning)
	note["type"] = "Question"
	options := make([]map[string]any, len(poll.Options))
	for i, opt := range poll.Options {
		options[i] = map[string]any{
			"type": "Note",
			"name": opt,
			"replies": map[string]any{
				"type":       "Collection",
				"totalItems": 0,
			},
		}
	}
	if poll.Multiple {
		note["anyOf"] = options
	} else {
		note["oneOf"] = options
	}
	if poll.ExpiresAt != nil {
		note["endTime"] = poll.ExpiresAt.UTC().Format(time.RFC3339)
	}
	note["votersCount"] = 0
	return note
}

// buildCreateActivityForPoll is BroadcastPublicPost's poll-aware counterpart
// to buildCreateActivity (AGORA-277) — same Create wrapper, but around a
// Question object instead of a Note so the poll federates as an actual,
// votable poll rather than silently degrading to plain text.
func (s *Service) buildCreateActivityForPoll(actor, postID, content string, createdAt time.Time, contentWarning string, poll *outboundPoll) map[string]any {
	note := s.buildQuestionObject(actor, postID, content, createdAt, contentWarning, poll)
	return s.wrapCreateActivity(actor, postID, note)
}

func (s *Service) wrapCreateActivity(actor, postID string, note map[string]any) map[string]any {
	objID := actor + "/posts/" + postID
	return map[string]any{
		"@context":  "https://www.w3.org/ns/activitystreams",
		"id":        objID + "/activity",
		"type":      "Create",
		"actor":     actor,
		"published": note["published"],
		"to":        note["to"],
		"cc":        note["cc"],
		"object":    note,
	}
}

// buildUpdateActivity wraps the same Note shape in an Update activity, sent
// when a previously-federated post is edited (AGORA-150).
func (s *Service) buildUpdateActivity(actor, postID, content string, createdAt time.Time, inReplyTo, contentWarning string) map[string]any {
	note := s.buildNoteObject(actor, postID, content, createdAt, inReplyTo, contentWarning)
	return s.wrapUpdateActivity(actor, postID, note)
}

// buildUpdateActivityForPoll is BroadcastUpdatePost's poll-aware counterpart
// to buildUpdateActivity (AGORA-277): an edited poll post must keep being
// sent as a Question, not degrade back to a Note, since Mastodon already
// knows this object's id as a Question from the original Create — an Update
// changing its type would likely be rejected or ignored on arrival rather
// than actually clearing the poll.
func (s *Service) buildUpdateActivityForPoll(actor, postID, content string, createdAt time.Time, contentWarning string, poll *outboundPoll) map[string]any {
	note := s.buildQuestionObject(actor, postID, content, createdAt, contentWarning, poll)
	return s.wrapUpdateActivity(actor, postID, note)
}

func (s *Service) wrapUpdateActivity(actor, postID string, note map[string]any) map[string]any {
	objID := actor + "/posts/" + postID
	to := note["to"]
	cc := note["cc"]
	updated := time.Now().UTC().Format(time.RFC3339)
	// AGORA-229: Mastodon's receiving side (ProcessStatusUpdateService) only
	// applies an Update to a Note if the object itself carries a present
	// "updated" timestamp — without it the whole activity is silently
	// no-op'd on arrival, even though delivery succeeded.
	note["updated"] = updated
	return map[string]any{
		"@context":  "https://www.w3.org/ns/activitystreams",
		"id":        fmt.Sprintf("%s/updates/%d", objID, time.Now().UnixNano()),
		"type":      "Update",
		"actor":     actor,
		"published": updated,
		"to":        to,
		"cc":        cc,
		"object":    note,
	}
}

func plainTextToHTML(s string) string {
	return linkifyURLs(strings.ReplaceAll(html.EscapeString(s), "\n", "<br>"))
}

// linkifyURLs wraps a bare URL in an anchor tag (AGORA-211) — Mastodon-style
// clients render a Note's "content" HTML close to verbatim rather than
// auto-linking plain-text URLs themselves (the same reasoning
// linkifyMentionTags already documents for @mentions), so without this a
// URL in a federated post displays as inert text on every remote client
// even though Agora's own renderContent already linkifies it locally.
// linkify.Find (AGORA-375) is the same detection renderContent uses, so a
// scheme-less "bit.ly/..." links here too, to https://. contentHTML is
// already HTML-escaped, so the matched text is safe to reuse as the href.
func linkifyURLs(contentHTML string) string {
	var b strings.Builder
	last := 0
	for _, m := range linkify.Find(contentHTML) {
		b.WriteString(contentHTML[last:m.Start])
		fmt.Fprintf(&b, `<a href="%s" rel="nofollow noopener noreferrer" target="_blank">%s</a>`, m.Href, contentHTML[m.Start:m.End])
		last = m.End
	}
	b.WriteString(contentHTML[last:])
	return b.String()
}

// linkifyMentionTags rewrites each resolved fediverse mention's plain-text
// occurrence in a Note's (already HTML-escaped) content into the standard
// Mastodon-style mention anchor (h-card/u-url microformat real fediverse
// software emits for its own mentions). The "tag" array alone is enough to
// make a mention trigger a remote notification, but Mastodon and friends
// render "content" close to verbatim rather than auto-linking @handle@domain
// text themselves — without this, a mention notifies correctly but displays
// as inert plain text, unlike every other mention in the same thread.
func linkifyMentionTags(contentHTML string, tags []map[string]any) string {
	for _, t := range tags {
		name, _ := t["name"].(string)
		href, _ := t["href"].(string)
		if name == "" || href == "" {
			continue
		}
		handle := strings.TrimPrefix(name, "@")
		if at := strings.Index(handle, "@"); at != -1 {
			handle = handle[:at]
		}
		anchor := fmt.Sprintf(`<span class="h-card" translate="no"><a href="%s" class="u-url mention">@<span>%s</span></a></span>`,
			html.EscapeString(href), html.EscapeString(handle))
		contentHTML = strings.ReplaceAll(contentHTML, name, anchor)
	}
	return contentHTML
}

// ── Followers collection ──────────────────────────────────────────────────────
//
// Exposes only totalItems, not the follower list itself — consistent with
// this codebase's privacy-conscious defaults elsewhere (e.g. profile_private).

func (s *Service) Followers(w http.ResponseWriter, r *http.Request) {
	handle := chi.URLParam(r, "handle")
	u, ok := s.apEligibleUser(handle)
	if !ok {
		writeError(w, 404, "user not found")
		return
	}

	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM ap_followers WHERE followed_user_id = $1`, u.ID).Scan(&count)

	actor := s.actorURL(u.Username)
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":   "https://www.w3.org/ns/activitystreams",
		"id":         actor + "/followers",
		"type":       "OrderedCollection",
		"totalItems": count,
	})
}

// AGORA-422: the actor document advertised no "following" collection, so
// Mastodon and the rest showed 0 following for every Agora account. Like
// Followers this exposes only totalItems, and only the fediverse follows the
// account actually holds: accepted ones, since a pending request is not yet
// a follow. Friendships and Bluesky follows are not fediverse relationships.
func (s *Service) Following(w http.ResponseWriter, r *http.Request) {
	handle := chi.URLParam(r, "handle")
	u, ok := s.apEligibleUser(handle)
	if !ok {
		writeError(w, 404, "user not found")
		return
	}

	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM ap_following WHERE follower_user_id = $1 AND accepted = true`, u.ID).Scan(&count)

	actor := s.actorURL(u.Username)
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":   "https://www.w3.org/ns/activitystreams",
		"id":         actor + "/following",
		"type":       "OrderedCollection",
		"totalItems": count,
	})
}

// ── Page actor document / outbox / followers (AGORA-115) ─────────────────────
//
// Unlike GetUser, there's no legacy custom-protocol JSON shape to fall back
// to for pages — this endpoint always serves the ActivityPub actor document.

func (s *Service) GetPageActor(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	p, ok := s.apEligiblePage(slug)
	if !ok {
		writeError(w, 404, "page not found")
		return
	}

	pubPEM, _, _, err := s.getOrCreatePageKeyPair(p.ID, p.PubKeyPEM, p.PrivKeyPEM)
	if err != nil {
		writeError(w, 500, "key error")
		return
	}

	actor := s.pageActorURL(p.Slug)
	obj := map[string]any{
		"@context": []string{
			"https://www.w3.org/ns/activitystreams",
			"https://w3id.org/security/v1",
		},
		"id":                actor,
		"type":              "Organization",
		"preferredUsername": p.Slug,
		"name":              p.DisplayName,
		"summary":           p.Bio,
		"inbox":             strings.TrimRight(s.cfg.InstanceDomain, "/") + "/federation/inbox",
		"outbox":            actor + "/outbox",
		"followers":         actor + "/followers",
		"url":               strings.TrimRight(s.cfg.InstanceDomain, "/") + "/pages/" + p.Slug,
		"publicKey": map[string]string{
			"id":           actor + "#main-key",
			"owner":        actor,
			"publicKeyPem": pubPEM,
		},
	}
	if p.AvatarURL != "" {
		obj["icon"] = map[string]string{"type": "Image", "url": s.absoluteURL(p.AvatarURL)}
	}

	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(obj)
}

func (s *Service) PageOutbox(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	p, ok := s.apEligiblePage(slug)
	if !ok {
		writeError(w, 404, "page not found")
		return
	}
	actor := s.pageActorURL(p.Slug)

	// Page posts are always visibility='public' (enforced at creation in
	// pages.CreatePost), so unlike the user outbox there's no per-post
	// privacy check needed here.
	rows, err := s.db.Query(`
		SELECT id, content, content_warning, created_at
		FROM posts
		WHERE page_id = $1 AND parent_id IS NULL AND deleted_at IS NULL AND is_remote = false
		ORDER BY created_at DESC
		LIMIT 20
	`, p.ID)
	if err != nil {
		writeError(w, 500, "db error")
		return
	}
	defer rows.Close()

	var items []map[string]any
	for rows.Next() {
		var id, content, contentWarning string
		var createdAt time.Time
		if err := rows.Scan(&id, &content, &contentWarning, &createdAt); err != nil {
			continue
		}
		items = append(items, s.buildCreateActivity(actor, id, content, createdAt, "", contentWarning))
	}
	if items == nil {
		items = []map[string]any{}
	}

	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":     "https://www.w3.org/ns/activitystreams",
		"id":           actor + "/outbox",
		"type":         "OrderedCollection",
		"totalItems":   len(items),
		"orderedItems": items,
	})
}

func (s *Service) PageFollowers(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	p, ok := s.apEligiblePage(slug)
	if !ok {
		writeError(w, 404, "page not found")
		return
	}

	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM page_remote_subscribers WHERE page_id = $1`, p.ID).Scan(&count)

	actor := s.pageActorURL(p.Slug)
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(map[string]any{
		"@context":   "https://www.w3.org/ns/activitystreams",
		"id":         actor + "/followers",
		"type":       "OrderedCollection",
		"totalItems": count,
	})
}

// ── Inbound Follow / Undo(Follow) ─────────────────────────────────────────────

// handleStandardInbox is reached from Inbox (federation.go) once the payload
// has been identified as a standard ActivityPub activity rather than the
// legacy custom-protocol shape. It verifies the HTTP Signature (not the old
// embedded-JSON-field Ed25519 scheme) before doing anything else.
func (s *Service) handleStandardInbox(w http.ResponseWriter, r *http.Request, body []byte) {
	verifiedActor, err := s.verifyInboundSignature(r, body)
	if err != nil {
		log.Printf("federation: ap signature verification failed: %v", err)
		writeError(w, 401, "invalid signature")
		return
	}

	// verifiedActor (derived from the signature's keyId, above) is the
	// trustworthy signer identity — the body's own "actor"/"attributedTo"
	// fields are not cryptographically tied to the signature and are only
	// used below where they don't need to be trusted on their own.
	var a struct {
		ID         string          `json:"id"`
		Type       string          `json:"type"`
		Object     json.RawMessage `json:"object"`
		Instrument json.RawMessage `json:"instrument"`
		// AGORA-329: the marker that distinguishes a friend request from an
		// ordinary follow. Read from the compact JSON-LD form, since both ends
		// of this exchange are Agora. Absent on every Follow from anywhere
		// else, which is exactly the intended degradation.
		FriendRequest bool `json:"agora:friendRequest"`
		// AGORA-341: the activity's own actor, needed to tell a Like sent by
		// its liker apart from one forwarded by a thread owner on their behalf.
		// verifiedActor is who signed; this is who acted, and for a forward
		// they differ.
		Actor string `json:"actor"`
		// AGORA-466: where a Move says the account went. A URL, or an object
		// with an id, so kept raw.
		Target json.RawMessage `json:"target"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		writeError(w, 400, "invalid activity")
		return
	}

	switch a.Type {
	case "Follow":
		s.handleInboundFollow(a.ID, verifiedActor, a.Object, a.FriendRequest)
	case "Undo":
		var inner struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		json.Unmarshal(a.Object, &inner)
		switch inner.Type {
		case "Follow":
			s.handleInboundUndoFollow(verifiedActor, inner.Object)
		case "Like":
			// a.Actor is the Undo's own actor, which for a forwarded
			// withdrawal is the person who made it rather than the signer.
			s.handleInboundUndoLike(verifiedActor, a.Actor, inner.Object, body)
		case "Announce":
			s.handleInboundUndoAnnounce(verifiedActor, a.Actor, inner.Object, body)
		case "Block":
			s.handleInboundUndoBlock(verifiedActor, inner.Object)
		}
	case "Create":
		// AGORA-222: a Create signed by a relay this instance is subscribed
		// to is forwarded on behalf of some other, unrelated instance's
		// author — handleInboundCreate's normal attributedTo==verifiedActor
		// check would (correctly, for every other sender) reject that
		// outright, so relay-sourced Creates get their own ingestion path
		// instead of weakening that check for everyone.
		// AGORA-322: a peer whose timeline we subscribe to is a relay source
		// for ingest purposes. Same reasoning AGORA-222 applied to relays: the
		// normal attributedTo == verifiedActor check would reject content
		// forwarded on another author's behalf, which is exactly what this is.
		if s.matchRelayByDomain(verifiedActor, "enabled", "pending") != "" || s.isTimelineExchangePeer(verifiedActor) {
			s.ingestRelayForwardedCreate(a.Object)
		} else {
			s.handleInboundCreate(verifiedActor, a.Object, body)
		}
	case "Update":
		// AGORA-380: an actor announcing changes to its own profile (Mastodon
		// and Agora both send this when someone changes their avatar, name or
		// bio). handleInboundUpdate only understands posts and drops anything
		// without attributedTo, which an actor object never has, so these were
		// all being thrown away and cached profiles never changed.
		if isSelfActorUpdate(a.Object, verifiedActor) {
			go s.refreshRemoteActor(verifiedActor)
			break
		}
		s.handleInboundUpdate(verifiedActor, a.Object, body)
	case "Delete":
		s.handleInboundAPDelete(verifiedActor, a.Object, body)
	case "Like":
		s.handleInboundLike(verifiedActor, a.Actor, a.Object, body)
	case "Announce":
		// AGORA-222: mirrors the relay check on Create above —
		// handleInboundAnnounce only ever resolves an Announce's object
		// against one of Agora's *own* posts (resolveFederatableTarget),
		// which a relay-forwarded Announce (pointing at some other
		// instance's post entirely) can never satisfy.
		if s.matchRelayByDomain(verifiedActor, "enabled", "pending") != "" || s.isTimelineExchangePeer(verifiedActor) {
			s.ingestRelayForwardedAnnounce(a.Object)
		} else {
			s.handleInboundAnnounce(a.ID, verifiedActor, a.Object)
		}
	case "Block":
		s.handleInboundBlock(verifiedActor, a.Object)
	case "Move":
		s.handleInboundMove(verifiedActor, a.Actor, a.Object, a.Target)
	case "Accept":
		s.handleInboundAcceptFollow(verifiedActor, a.Object)
	case "Reject":
		s.handleInboundRejectFollow(verifiedActor, a.Object)
	case "QuoteRequest":
		s.handleInboundQuoteRequest(a.ID, verifiedActor, a.Object, a.Instrument)
	}

	writeJSON(w, 202, map[string]string{"message": "accepted"})
}

func (s *Service) handleInboundFollow(followID, followerActor string, objectRaw json.RawMessage, friendRequest bool) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}

	domain := domainFromURL(followerActor)
	if s.isInstanceBlocked(domain) {
		return
	}

	// AGORA-329: a friend request is a Follow plus a marker, so it takes the
	// same path and additionally creates the pending friendship. Gated on the
	// friend_requests_from setting; a refused request degrades to the plain
	// follow it already is rather than being dropped, since the follow itself
	// was never the objectionable part.
	if friendRequest && !s.friendRequestsAccepted(domain) {
		log.Printf("federation: friend request from %s refused: friend_requests_from is peered_only and it is not a peer", domain)
		friendRequest = false
	}

	// AGORA-330: an inbound friend request is an Agora instance introducing
	// itself, and is now what registers a first contact. That used to fall out
	// of fetching the sender's legacy signing key, which no longer happens.
	//
	// Deliberately after the gate above, and conditioned on the request having
	// survived it: registering a refused sender would enrol them as a peer and
	// let the next request through, quietly undoing the setting that just
	// refused this one.
	if friendRequest {
		go s.registerInboundPeer(domain)
	}

	// AGORA-322: a Follow of this instance's own actor is a peer asking to
	// carry our public posts, not a follow of anybody in particular. Checked
	// before the user and page branches, since the instance actor URL is not a
	// username and would otherwise fall through to nothing.
	if objectURL == s.instanceActorURL() {
		s.handleInboundFollowInstance(followID, followerActor)
		return
	}

	if username := usernameFromActorURL(objectURL, s.cfg.InstanceDomain); username != "" {
		s.handleInboundFollowUser(followID, followerActor, objectURL, username, friendRequest)
		return
	}
	// A page cannot have friends, so the marker is ignored here rather than
	// being an error: it is a follow of a page, which is a real thing.
	if slug := pageSlugFromActorURL(objectURL, s.cfg.InstanceDomain); slug != "" {
		s.handleInboundFollowPage(followID, followerActor, objectURL, slug)
	}
}

// recordAPFollower upserts an inbound follower and reports whether this call
// is the one that created the row. AGORA-313 needs that distinction: a Follow
// arrives more than once (Mastodon retries on its own schedule, and a refollow
// after an unfollow we processed lands here too), and only the first should be
// worth a notification. xmax = 0 holds exactly on a row the statement inserted
// rather than updated, which is the cheapest way to tell the two apart without
// a separate existence probe racing the insert.
func (s *Service) recordAPFollower(followedUserID, followerActor, followerInbox string) (bool, error) {
	var inserted bool
	err := s.db.QueryRow(`
		INSERT INTO ap_followers (followed_user_id, follower_actor_url, follower_inbox_url)
		VALUES ($1, $2, $3)
		ON CONFLICT (followed_user_id, follower_actor_url) DO UPDATE SET follower_inbox_url = $3
		RETURNING (xmax = 0)
	`, followedUserID, followerActor, followerInbox).Scan(&inserted)
	return inserted, err
}

func (s *Service) handleInboundFollowUser(followID, followerActor, objectURL, username string, friendRequest bool) {
	// AGORA-366: a friend request may reach a private profile (it only ever
	// creates a pending request Agora's own model requires the recipient to
	// accept, never an automatic relationship or shared content); a plain
	// fediverse Follow may not, since that would let a private profile be
	// auto-followed by any random account.
	var u *apUser
	var ok bool
	if friendRequest {
		u, ok = s.apEligibleUserIdentityOnly(username)
	} else {
		u, ok = s.apEligibleUser(username)
	}
	if !ok {
		return
	}

	profile, err := s.fetchActorProfileSigned(u.ID, followerActor)
	if err != nil || profile.Inbox == "" {
		return
	}
	followerInbox := profile.Inbox

	// AGORA-468: a moved account takes no new followers. Say no, rather than
	// leave the follower waiting for an answer that never comes; the actor it
	// can fetch next says where the account went.
	if s.movedTo(u.ID) != "" {
		followObj := map[string]any{"type": "Follow", "actor": followerActor, "object": objectURL}
		if followID != "" {
			followObj["id"] = followID
		}
		s.enqueueAPDelivery(u.ID, followerInbox, map[string]any{
			"@context": "https://www.w3.org/ns/activitystreams",
			"id":       s.actorURL(u.Username) + fmt.Sprintf("/rejects/%d", time.Now().UnixNano()),
			"type":     "Reject",
			"actor":    s.actorURL(u.Username),
			"object":   followObj,
		})
		return
	}

	inserted, err := s.recordAPFollower(u.ID, followerActor, followerInbox)
	if err != nil {
		return
	}

	followObj := map[string]any{
		"type":   "Follow",
		"actor":  followerActor,
		"object": objectURL,
	}
	if followID != "" {
		followObj["id"] = followID
	}
	accept := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       s.actorURL(u.Username) + fmt.Sprintf("/accepts/%d", time.Now().UnixNano()),
		"type":     "Accept",
		"actor":    s.actorURL(u.Username),
		"object":   followObj,
	}
	s.enqueueAPDelivery(u.ID, followerInbox, accept)

	// AGORA-329: a friend request needs the stub regardless of whether the
	// follow itself was new, because the friendship is a separate record with
	// its own lifecycle. A refollow after an unfollow, for instance, reports
	// inserted = false but may still carry a genuine new request.
	if friendRequest {
		// Point an existing legacy stub for this person at the incoming actor
		// URL before upserting, so upsertRemoteAPUser conflicts onto that row
		// rather than creating a second one. Without it, a marked Follow
		// arriving for someone this instance already knows through the legacy
		// protocol produces a duplicate stub and a duplicate friendship, and
		// the pending row the user is actually looking at never changes.
		if existing := s.remoteUserIDForActor(followerActor); existing != "" {
			s.adoptActorURLForLegacyStub(existing, followerActor)
		}
		if followerID, err := s.upsertRemoteAPUser(followerActor, profile); err == nil && followerID != u.ID {
			s.recordInboundFriendRequest(u.ID, followerID)
		}
		return
	}

	// The Accept goes out first: a notification is worth less than the
	// handshake the remote instance is waiting on, so nothing about naming the
	// follower should be able to hold it up.
	if !inserted || s.notif == nil {
		return
	}
	followerID, err := s.upsertRemoteAPUser(followerActor, profile)
	if err != nil {
		return
	}
	if followerID != u.ID {
		s.notif.Create(u.ID, followerID, "fediverse_follow", "", "")
	}
}

// handleInboundFollowPage mirrors handleInboundFollowUser (AGORA-115), except
// it records the subscription in page_remote_subscribers and signs the
// Accept with the page's own key rather than any member's.
func (s *Service) handleInboundFollowPage(followID, followerActor, objectURL, slug string) {
	p, ok := s.apEligiblePage(slug)
	if !ok {
		return
	}

	profile, err := s.fetchActorProfileSignedAsPage(p.ID, followerActor)
	if err != nil || profile.Inbox == "" {
		return
	}
	followerInbox := profile.Inbox

	s.db.Exec(`
		INSERT INTO page_remote_subscribers (page_id, follower_actor_url, follower_inbox_url)
		VALUES ($1, $2, $3)
		ON CONFLICT (page_id, follower_actor_url) DO UPDATE SET follower_inbox_url = $3
	`, p.ID, followerActor, followerInbox)

	followObj := map[string]any{
		"type":   "Follow",
		"actor":  followerActor,
		"object": objectURL,
	}
	if followID != "" {
		followObj["id"] = followID
	}
	actor := s.pageActorURL(p.Slug)
	accept := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + fmt.Sprintf("/accepts/%d", time.Now().UnixNano()),
		"type":     "Accept",
		"actor":    actor,
		"object":   followObj,
	}
	s.enqueuePageAPDelivery(p.ID, followerInbox, accept)
}

func (s *Service) handleInboundUndoFollow(followerActor string, objectRaw json.RawMessage) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	// AGORA-322: a peer unsubscribing from this instance's timeline.
	if objectURL == s.instanceActorURL() {
		s.handleInboundUndoFollowInstance(followerActor)
		return
	}

	if username := usernameFromActorURL(objectURL, s.cfg.InstanceDomain); username != "" {
		var userID string
		s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND is_remote = false`, username).Scan(&userID)
		if userID == "" {
			return
		}
		s.db.Exec(`DELETE FROM ap_followers WHERE followed_user_id = $1 AND follower_actor_url = $2`, userID, followerActor)

		// AGORA-333: an Undo of a marked Follow is also a withdrawn friend
		// request or an unfriending, so the pending row and the notification
		// pointing at it have to go too. Leaving them would show the recipient
		// a request they can accept into a friendship the other side has
		// already abandoned.
		if remoteUserID := s.remoteUserIDForActor(followerActor); remoteUserID != "" {
			s.withdrawInboundFriendRequest(userID, remoteUserID)
		}
		return
	}
	if slug := pageSlugFromActorURL(objectURL, s.cfg.InstanceDomain); slug != "" {
		var pageID string
		s.db.QueryRow(`SELECT id FROM pages WHERE LOWER(slug) = LOWER($1)`, slug).Scan(&pageID)
		if pageID == "" {
			return
		}
		s.db.Exec(`DELETE FROM page_remote_subscribers WHERE page_id = $1 AND follower_actor_url = $2`, pageID, followerActor)
	}
}

// ── Inbound Block/Undo(Block) (AGORA-170) ─────────────────────────────────────
//
// Recorded per local user (only — page actors have no blocking concept in
// this ticket's scope), keyed by inbox URL so enqueueAPDelivery can filter
// every outbound path from one place rather than needing a guard at each of
// its call sites. Mirrors handleInboundFollowUser's own inbox resolution.

func (s *Service) handleInboundBlock(blockerActor string, objectRaw json.RawMessage) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	username := usernameFromActorURL(objectURL, s.cfg.InstanceDomain)
	if username == "" {
		return
	}
	var userID string
	s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND is_remote = false`, username).Scan(&userID)
	if userID == "" {
		return
	}

	var blockerInbox string
	if profile, err := s.fetchActorProfileSigned(userID, blockerActor); err == nil {
		blockerInbox = profile.Inbox
	}

	s.db.Exec(`
		INSERT INTO ap_blocked_by (local_user_id, blocker_actor_url, blocker_inbox_url)
		VALUES ($1, $2, $3)
		ON CONFLICT (local_user_id, blocker_actor_url) DO UPDATE SET blocker_inbox_url = $3
	`, userID, blockerActor, blockerInbox)

	// Mirrors what a local block already does (auto-unfriend) — if the local
	// user follows the actor who just blocked them, that follow is now
	// pointless (the blocker will never accept/keep serving them) and worth
	// clearing so it doesn't linger as a dead entry in "Your follows".
	s.db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, blockerActor)
}

func (s *Service) handleInboundUndoBlock(blockerActor string, objectRaw json.RawMessage) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	username := usernameFromActorURL(objectURL, s.cfg.InstanceDomain)
	if username == "" {
		return
	}
	var userID string
	s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND is_remote = false`, username).Scan(&userID)
	if userID == "" {
		return
	}
	s.db.Exec(`DELETE FROM ap_blocked_by WHERE local_user_id = $1 AND blocker_actor_url = $2`, userID, blockerActor)
}

// ── Inbound Accept/Reject(Follow) — outbound-follow confirmation (AGORA-146) ──
//
// The remote server echoes the original Follow's "actor" (us) and "object"
// (them) back inside the Accept/Reject — no separately-stored follow ID is
// needed to match it to the right ap_following row: follow.Actor tells us
// which local user's Follow this confirms, and verifiedActor (the Accept's
// own signer) is who's confirming it, which must be followed_actor_url.
//
// The spec also allows "object" to be a bare IRI string referencing the
// original Follow's id instead of an embedded object (threads.net does this
// — AGORA-175). Our own outbound Follow ids are shaped
// {actor}/follows/{timestamp}, so usernameFromActorURL's prefix match still
// recovers the right local user straight from that string.

// usernameFromAcceptObject extracts the local username an inbound
// Accept(Follow)'s "object" refers to, whether the remote server sent it as
// an embedded Follow object ({"actor": "..."}) or as a bare IRI string
// referencing the original Follow's id (threads.net does this — AGORA-175).
func usernameFromAcceptObject(objectRaw json.RawMessage, instanceDomain string) string {
	var follow struct {
		Actor string `json:"actor"`
	}
	if err := json.Unmarshal(objectRaw, &follow); err == nil && follow.Actor != "" {
		return usernameFromActorURL(follow.Actor, instanceDomain)
	}
	var objectID string
	if err := json.Unmarshal(objectRaw, &objectID); err != nil || objectID == "" {
		return ""
	}
	return usernameFromActorURL(objectID, instanceDomain)
}

// followObjectActor extracts the raw "actor" URL/IRI an inbound Accept or
// Reject's "object" refers to, whether it's an embedded Follow object
// ({"actor": "..."}) or a bare IRI string referencing the original Follow's
// id (threads.net does this — AGORA-175). Groundwork shared by
// usernameFromAcceptObject (per-user Accept, above) and the relay
// Accept/Reject check below (AGORA-220) — kept separate from that function
// rather than reused, since each caller compares the extracted actor
// against a different kind of local actor URL.
func followObjectActor(objectRaw json.RawMessage) string {
	var follow struct {
		Actor string `json:"actor"`
	}
	if err := json.Unmarshal(objectRaw, &follow); err == nil && follow.Actor != "" {
		return follow.Actor
	}
	var objectID string
	if err := json.Unmarshal(objectRaw, &objectID); err == nil {
		return objectID
	}
	return ""
}

func (s *Service) handleInboundAcceptFollow(verifiedActor string, objectRaw json.RawMessage) {
	// AGORA-220: a relay confirming our subscription looks identical to a
	// user's outbound-follow Accept, except the followed object is the
	// instance actor rather than any /federation/users/{username} URL.
	if followObjectActor(objectRaw) == s.instanceActorURL() {
		s.handleRelayAccept(verifiedActor)
		return
	}

	username := usernameFromAcceptObject(objectRaw, s.cfg.InstanceDomain)
	if username == "" {
		return
	}
	var userID string
	s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND is_remote = false`, username).Scan(&userID)
	if userID == "" {
		return
	}
	s.db.Exec(`UPDATE ap_following SET accepted = true WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, verifiedActor)
	// AGORA-466: if this follow replaces one on an account that moved, the old
	// one can go now.
	s.finishMovedFollow(userID, verifiedActor)

	// AGORA-329: an Accept whose inner Follow carries the friend-request marker
	// is the far side accepting a friendship, not merely confirming a follow.
	// Both are true at once, which is the point of riding Follow: the follow is
	// confirmed above and the friendship below, from one activity.
	if acceptedFollowWasFriendRequest(objectRaw) {
		// Resolved through remoteUserIDForActor rather than by ap_actor_url
		// alone: the pending friendship this Accept answers may point at a
		// legacy stub, which has no actor URL, in which case a direct lookup
		// finds nothing and the friendship stays pending forever.
		if remoteUserID := s.remoteUserIDForActor(verifiedActor); remoteUserID != "" {
			s.handleInboundFriendAcceptAP(userID, remoteUserID)
		}
	}
}

// acceptedFollowWasFriendRequest reports whether the Follow inside an Accept
// carried the friend-request marker.
func acceptedFollowWasFriendRequest(objectRaw json.RawMessage) bool {
	var inner struct {
		FriendRequest bool `json:"agora:friendRequest"`
	}
	json.Unmarshal(objectRaw, &inner)
	return inner.FriendRequest
}

// handleInboundRejectFollow removes the pending ap_following row so the UI
// reverts to "not following" and the user can retry or give up.
func (s *Service) handleInboundRejectFollow(verifiedActor string, objectRaw json.RawMessage) {
	// AGORA-220: mirrors the relay check in handleInboundAcceptFollow above.
	if followObjectActor(objectRaw) == s.instanceActorURL() {
		s.handleRelayReject(verifiedActor)
		return
	}

	var follow struct {
		Actor string `json:"actor"`
	}
	if err := json.Unmarshal(objectRaw, &follow); err != nil || follow.Actor == "" {
		return
	}
	username := usernameFromActorURL(follow.Actor, s.cfg.InstanceDomain)
	if username == "" {
		return
	}
	var userID string
	s.db.QueryRow(`SELECT id FROM users WHERE LOWER(username) = LOWER($1) AND is_remote = false`, username).Scan(&userID)
	if userID == "" {
		return
	}
	s.db.Exec(`DELETE FROM ap_following WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, verifiedActor)
}

// apAttachment is a Note's "attachment" entry, shared by handleInboundCreate
// and handleInboundUpdate.
type apAttachment struct {
	Type      string `json:"type"`
	MediaType string `json:"mediaType"`
	URL       string `json:"url"`
	Name      string `json:"name"` // the image description (AGORA-400)
	// AGORA-437: a video's size and length, when the sender gives them. Raw
	// because servers disagree on the type (a number, a string, or for the
	// duration an ISO 8601 string) and an optional field must never be able
	// to fail the whole Note; read with apInt and apDurationMs.
	Width    json.RawMessage `json:"width,omitempty"`
	Height   json.RawMessage `json:"height,omitempty"`
	Duration json.RawMessage `json:"duration,omitempty"`
}

// apImageField (AGORA-308) decodes an ActivityStreams Image|Link property
// that in practice shows up in three shapes across remote implementations:
// a single {"url": "..."} object, an array of such objects (permitted by the
// spec for a multi-valued property, and what Threads appears to send for at
// least actor icons), or a bare string URL (Link shorthand). Any one of
// these used to either fail outright or silently abort the decode of the
// whole containing object; this tolerates all three and takes the first
// non-empty URL.
type apImageField struct {
	URL string
}

func (f *apImageField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var single struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(data, &single); err == nil {
		f.URL = single.URL
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		f.URL = str
		return nil
	}
	var list []struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, item := range list {
		if item.URL != "" {
			f.URL = item.URL
			return nil
		}
	}
	return nil
}

// apTagEntry (AGORA-213, extended AGORA-258) is a Note's or actor's "tag"
// array element — shared shape for Mention, Hashtag, and Emoji entries.
// Icon is only ever populated on an Emoji entry (Mention/Hashtag never set
// it), which is exactly the field hashtagsFromAPTags ignores and
// emojisFromAPTags reads.
type apTagEntry struct {
	Type string       `json:"type"`
	Name string       `json:"name"`
	Icon apImageField `json:"icon"`
}

// emojisFromAPTags extracts a shortcode->image-URL map from a Note's or
// actor's own "tag" array (AGORA-258) — mirrors hashtagsFromAPTags' shape
// for the Emoji-type entries that function ignores. Returns nil (not an
// empty map) when there's nothing to store, so callers can cheaply check
// len() without allocating on the common no-custom-emoji path.
func emojisFromAPTags(entries []apTagEntry) map[string]string {
	var emojis map[string]string
	for _, t := range entries {
		if t.Type != "Emoji" || t.Name == "" || t.Icon.URL == "" {
			continue
		}
		if emojis == nil {
			emojis = map[string]string{}
		}
		emojis[t.Name] = t.Icon.URL
	}
	return emojis
}

// emojisJSON marshals an emoji map for storage in the emojis JSONB column,
// normalizing a nil/empty map to a literal "{}" rather than SQL NULL/JSON
// null — the column's own DEFAULT is '{}', and consumers (frontend
// rendering, other backend readers) only ever need to handle "is this key
// present", not a three-way nil/null/empty distinction.
func emojisJSON(m map[string]string) []byte {
	if len(m) == 0 {
		return []byte("{}")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// hashtagsFromAPTags extracts distinct, lowercased tag names from a Note's
// own "tag" array — read directly from the source data (never re-parsed
// from rendered HTML content, which a renderer may have reformatted or
// dropped the leading # from).
func hashtagsFromAPTags(entries []apTagEntry) []string {
	seen := map[string]bool{}
	var tags []string
	for _, t := range entries {
		if t.Type != "Hashtag" || t.Name == "" {
			continue
		}
		tag := strings.ToLower(strings.TrimPrefix(t.Name, "#"))
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		tags = append(tags, tag)
	}
	return tags
}

// parseAPTime parses an ActivityStreams object's "published" field (ISO
// 8601/RFC3339, per the Note/Create vocabulary) into the real origin
// publish time (AGORA-270). Falls back to now for an empty or malformed
// value — a missing/bad timestamp shouldn't block ingestion, and "just
// ingested" is the same fallback creating a local post already uses.
func parseAPTime(published string) time.Time {
	if t, err := time.Parse(time.RFC3339, published); err == nil {
		return clampPublished(t)
	}
	return time.Now()
}

// maxPublishedSkew is how far ahead of now an ingested post's origin timestamp
// may sit before it is treated as wrong. internal/atproto has its own copy for
// the AT Proto ingest path; keep the two in step.
const maxPublishedSkew = 5 * time.Minute

// clampPublished bounds a remote-supplied publish time (AGORA-332).
//
// Every feed orders by published_at, and until now it was whatever the sending
// instance said it was. A peer that stamps a post a year ahead pins it above
// everything else in the receiving instance's feeds indefinitely, and a peer
// with a badly wrong clock does the same thing without meaning to.
//
// Deliberately one-sided. An old timestamp is left exactly as sent: a backfilled
// archive and a genuinely old post being ingested for the first time both
// produce one, and an old post sorts harmlessly downward, so clamping it would
// corrupt real data to defend against something that is not an attack. Anyone
// tidying this into a symmetric range check has broken backfill.
func clampPublished(t time.Time) time.Time {
	now := time.Now()
	if t.After(now.Add(maxPublishedSkew)) {
		return now
	}
	return t
}

// storeHashtags mirrors feed.Service's own helper of the same name —
// replaces postID's stored hashtag set, the same replace-not-merge
// convention this file already uses for a Note's attachments/poll options
// on update.
func (s *Service) storeHashtags(postID string, tags []string) {
	s.db.Exec(`DELETE FROM post_hashtags WHERE post_id = $1`, postID)
	for _, tag := range tags {
		s.db.Exec(`INSERT INTO post_hashtags (post_id, tag) VALUES ($1, $2) ON CONFLICT DO NOTHING`, postID, tag)
	}
}

// matchAttachments sorts a Note's attachments into image URLs and (at most
// one) video URL, reusing Agora's existing native video-post columns
// (video_url/video_thumb_url) — only the first video is kept, mirroring how
// Agora's own composer only supports a single video per post. Audio-only
// attachments have no Agora post-type equivalent yet and are intentionally
// dropped (tracked separately, not this ticket).
//
// AGORA-180: threads.net attachments have no "mediaType" at all — just
// {"type":"Video","url":"...","width":...,"height":...} — so the
// ActivityStreams "type" is checked as a fallback alongside mediaType.
func matchAttachments(attachments []apAttachment) (imageURLs []string, videoURL string) {
	for _, a := range attachments {
		switch {
		case isImageAttachment(a):
			imageURLs = append(imageURLs, a.URL)
		case (strings.HasPrefix(a.MediaType, "video/") || a.Type == "Video") && a.URL != "" && videoURL == "":
			videoURL = a.URL
		}
	}
	return imageURLs, videoURL
}

func isImageAttachment(a apAttachment) bool {
	return (strings.HasPrefix(a.MediaType, "image/") || a.Type == "Image") && a.URL != ""
}

// attachmentAlts returns the description of each image attachment
// (AGORA-400), in the same order as matchAttachments' imageURLs, since both
// select images with isImageAttachment.
func attachmentAlts(attachments []apAttachment) []string {
	var alts []string
	for _, a := range attachments {
		if isImageAttachment(a) {
			alts = append(alts, a.Name)
		}
	}
	return alts
}

// apPollOption is one entry of a Question's "oneOf"/"anyOf" array — a
// single-choice poll uses oneOf, a multiple-choice poll uses anyOf, per the
// Mastodon/ActivityStreams poll convention (both share this same shape).
type apPollOption struct {
	Name    string `json:"name"`
	Replies struct {
		TotalItems int `json:"totalItems"`
	} `json:"replies"`
}

// apPoll is the parsed poll data from an inbound "Question" object, shared
// by handleInboundCreate and handleInboundUpdate.
type apPoll struct {
	Options  []apPollOption
	Multiple bool
	EndTime  string
}

// parseAPPoll returns nil for anything that isn't a poll (AGORA-210) — a
// Mastodon poll's outer object type is "Question", not "Note", but
// handleInboundCreate/handleInboundUpdate never checked the object's "type"
// at all before this, so a poll's oneOf/anyOf/endTime were silently
// discarded and only its bare question text (still present in "content",
// same field a plain Note uses) got ingested as an ordinary post.
func parseAPPoll(objType string, oneOf, anyOf []apPollOption, endTime string) *apPoll {
	if objType != "Question" {
		return nil
	}
	options, multiple := oneOf, false
	if len(anyOf) > 0 {
		options, multiple = anyOf, true
	}
	if len(options) == 0 {
		return nil
	}
	return &apPoll{Options: options, Multiple: multiple, EndTime: endTime}
}

// applyInboundPoll stores a parsed poll's options/vote-tallies/settings
// against an already-ingested post (AGORA-210). Replaces any existing
// poll_options wholesale rather than merging — mirrors the same
// replace-not-append convention storeInboundImages/handleInboundUpdate's own
// image handling already uses, since a poll's option set can change between
// an inbound Create and a later Update (Mastodon re-sends the full object,
// including any admin-added write-in options, not a diff).
func (s *Service) applyInboundPoll(postID string, poll *apPoll) {
	if poll == nil {
		return
	}
	var expiresAt any
	if poll.EndTime != "" {
		if t, err := time.Parse(time.RFC3339, poll.EndTime); err == nil {
			expiresAt = t
		}
	}
	s.db.Exec(`UPDATE posts SET poll_multiple_choice = $1, poll_expires_at = $2 WHERE id = $3`,
		poll.Multiple, expiresAt, postID)
	s.db.Exec(`DELETE FROM poll_options WHERE post_id = $1`, postID)
	for i, opt := range poll.Options {
		name := strings.TrimSpace(opt.Name)
		if name == "" {
			continue
		}
		s.db.Exec(`INSERT INTO poll_options (post_id, text, position, remote_votes) VALUES ($1, $2, $3, $4)`,
			postID, name, i, opt.Replies.TotalItems)
	}
}

// ── Inbound Create (replies into threads we own, or a followed account's own
//    top-level posts — AGORA-146) ─────────────────────────────────────────────
// rawActivity is the exact bytes that arrived, kept so AGORA-340 can forward
// a reply verbatim to the rest of a thread's audience without re-serializing
// somebody else's activity through a struct this version may not fully model.
func (s *Service) handleInboundCreate(verifiedActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var note struct {
		ID           string           `json:"id"`
		Type         string           `json:"type"` // AGORA-210: "Question" for a poll, "Note" otherwise
		AttributedTo string           `json:"attributedTo"`
		Content      string           `json:"content"`
		InReplyTo    string           `json:"inReplyTo"`
		Summary      string           `json:"summary"` // AGORA-154: content-warning text, if any
		Attachment   apAttachmentList `json:"attachment"`
		Tag          []apTagEntry     `json:"tag"` // AGORA-213: hashtags (mixed with Mention entries)
		OneOf        []apPollOption   `json:"oneOf"`
		AnyOf        []apPollOption   `json:"anyOf"`
		EndTime      string           `json:"endTime"`
		Name         string           `json:"name"`      // AGORA-268: set only on a poll-vote Note, never a normal reply
		Published    string           `json:"published"` // AGORA-270: origin publish time
		// AGORA-337: a friends-only post from another Agora instance is
		// addressed to named actors with no Public, and says so. to/cc are read
		// to verify that claim rather than trust it.
		To       []string `json:"to"`
		CC       []string `json:"cc"`
		Audience string   `json:"agora:audience"`
		// AGORA-323: a direct message. Read here rather than in a second parse
		// so the branch below can be taken before any post handling runs.
		DirectMessage bool `json:"agora:directMessage"`
		// AGORA-453: which post this one quotes, when the sender says.
		apQuoteRefs
	}
	if err := json.Unmarshal(objectRaw, &note); err != nil {
		return
	}

	// AGORA-323: a Note addressed to one local actor with no inReplyTo is a
	// direct message, not a post, and taking this branch first is what keeps it
	// out of anybody's feed. Returns true for a message it refused as well as
	// one it stored, since a refused message must not fall through and become a
	// post either.
	if s.handleInboundDirectMessage(verifiedActor, inboundNote{
		ID: note.ID, Content: note.Content, Published: note.Published,
		InReplyTo: note.InReplyTo, To: note.To, CC: note.CC,
		DirectMessage: note.DirectMessage, Audience: note.Audience,
	}) {
		return
	}
	// attributedTo must match the cryptographically verified signer — an
	// activity envelope signed by A cannot claim to contain a Note by B.
	//
	// AGORA-340 carves out one exception: the instance that owns a thread may
	// forward a reply into it on behalf of the replier. That is the only way a
	// limited-audience conversation can work. Alice addresses a friends-only
	// post to Bob and Carol; Bob replies, but Bob's instance was told nothing
	// about Carol (deliberately, per ADR-002), so only Alice's instance knows
	// the audience and only it can complete the conversation.
	//
	// The carve-out is narrow, and isThreadOwnerForwarding states exactly how.
	// Without it a peer could put words in anyone's mouth; with it, a peer can
	// only do so inside a thread it already controls entirely.
	forwarded := false
	if note.AttributedTo == "" {
		return
	}
	if note.AttributedTo != verifiedActor {
		if note.InReplyTo == "" || !s.isThreadOwnerForwarding(verifiedActor, note.InReplyTo) {
			return
		}
		forwarded = true
	}
	if note.ID == "" {
		return
	}

	// AGORA-148: an admin-blocked instance can't Follow, but until now could
	// still reply into threads — apply the same block-list check Follow uses.
	if s.isInstanceBlocked(domainFromURL(verifiedActor)) {
		return
	}

	// AGORA-268: a poll vote is a bare Note with "name" set to the chosen
	// option and inReplyTo the poll — never real reply content, so it must
	// be intercepted before the normal reply-threading path below tries to
	// ingest it as a comment.
	if note.Name != "" && note.InReplyTo != "" && s.handleInboundVote(verifiedActor, note.InReplyTo, note.Name) {
		return
	}

	imageURLs, videoURL := matchAttachments(note.Attachment)
	imageAlts := attachmentAlts(note.Attachment) // AGORA-400
	logUnmatchedAttachments(verifiedActor, objectRaw, note.Attachment, imageURLs, videoURL)
	poll := parseAPPoll(note.Type, note.OneOf, note.AnyOf, note.EndTime)

	// AGORA-146: no inReplyTo means this isn't a reply into a thread we
	// own — it's either unrelated top-level fediverse noise (dropped) or a
	// followed account's own post (ingested), handled entirely separately
	// from the reply-threading path below. A poll is always top-level in
	// practice (no real AP client posts a poll as a reply), so poll data
	// only ever flows through this branch.
	if note.InReplyTo == "" {
		// AGORA-337: a friends-only post from another Agora instance stores as
		// 'friends' rather than 'public', so the feed shows it to this
		// instance's friends of the author and to nobody else. The marker is
		// only honoured when the addressing actually backs it up: a Note
		// claiming to be friends-only while addressed to Public is stored
		// public, since that is what its author's own followers already saw.
		visibility := friendsOnlyVisibility(note.Audience, isAddressedPublicly(note.To, note.CC))
		postID := s.ingestFollowedPostAs(visibility, verifiedActor, note.ID, note.Content, note.Summary, imageURLs, imageAlts, videoURL, poll, hashtagsFromAPTags(note.Tag), emojisFromAPTags(note.Tag), parseAPTime(note.Published))
		if postID != "" {
			s.storeInboundVideoMeta(postID, matchVideoMeta(note.Attachment)) // AGORA-437
			s.linkInboundQuote(postID, note.apQuoteRefs.first())             // AGORA-453
		}

		// AGORA-342: a list post is stored invisible and becomes visible only
		// through this record. Written after the insert rather than before,
		// so a post that failed to ingest leaves no audience row pointing at
		// nothing.
		if postID != "" && note.Audience == "list" {
			n := s.recordPostAudience(postID, append(append([]string{}, note.To...), note.CC...))
			log.Printf("federation: list post %s addressed to %d local user(s)", note.ID, n)
		}

		// AGORA-330: an audience marker is Agora vocabulary, so a post carrying
		// one is the other first-contact signal, alongside a friend request.
		// Nothing is gated on it; it is what puts the sender in the Federation
		// tab so an admin can see who is talking to them.
		if note.Audience != "" {
			go s.registerInboundPeer(domainFromURL(verifiedActor))
		}
		return
	}

	parentID, rootPostID, visibility, postAuthorID, externalOnly, ok := s.resolveReplyTarget(note.InReplyTo)
	if !ok {
		return
	}

	// Re-check the thread is still eligible now, not just when it was created —
	// mirrors the same defense-in-depth re-check BroadcastPublicPost does.
	var profilePrivate, apEnabled bool
	if err := s.db.QueryRow(`SELECT profile_private, activitypub_enabled FROM users WHERE id = $1`, postAuthorID).
		Scan(&profilePrivate, &apEnabled); err != nil || !apEnabled {
		return
	}

	// AGORA-339: which threads a remote actor may reply into.
	//
	// This used to be `visibility != "public"` and nothing else, so a friends-
	// only post accepted no replies at all: a remote friend could see the post
	// (AGORA-337) and their reply was silently discarded on arrival. A friend
	// on another instance is a friend, and that has to include being able to
	// answer.
	//
	// A public thread stays open to anyone, as before, and still refuses a
	// private profile's thread. A friends-only thread is open to the author's
	// accepted friends and to nobody else, which is the same rule that governs
	// who could see the post in the first place.
	//
	// AGORA-340: a forwarded reply is authorised differently, and deliberately.
	// The check above already established that the signer owns this thread, and
	// a thread owner deciding who is in their own conversation is the whole
	// point. Requiring the replier to be OUR user's friend as well would be
	// wrong, not merely strict: in Alice's thread, Carol sees Bob's reply
	// because Alice's audience includes them both, not because Carol knows Bob.
	switch {
	case forwarded:
		// Authorised by thread ownership, verified above.
	case visibility == "public", externalOnly:
		// AGORA-373: an external_only thread is stored 'private' but was
		// delivered to the Fediverse exactly like a public thread, so a
		// reply into it is opened the same way a public thread's is.
		if profilePrivate {
			return
		}
	case visibility == "friends":
		if !s.isAcceptedFriendByActor(postAuthorID, verifiedActor) {
			log.Printf("federation: dropping a reply into a friends-only thread from %s, who is not a friend of its author", verifiedActor)
			return
		}
	case visibility == "group":
		// AGORA-342: a friend-list thread is open to the list, which is the
		// same set the post was delivered to.
		if !s.isAddressedListMember(rootPostID, verifiedActor) {
			log.Printf("federation: dropping a reply into a friend-list thread from %s, who is not in that list", verifiedActor)
			return
		}
	default:
		// A plain 'private' thread has no federated audience: locally that
		// means a post the author addressed to nobody, and inbound it means a
		// remote list post whose own instance is the one place a reply is
		// authorised.
		return
	}

	// AGORA-340: the comment belongs to whoever wrote it, which for a forwarded
	// reply is not the signer. Attributing it to the forwarding instance would
	// put Bob's words under Alice's name on every instance but Bob's own.
	remoteUserID, err := s.getOrCreateRemoteAPUser(note.AttributedTo, postAuthorID)
	if err != nil || remoteUserID == "" {
		return
	}

	domain := domainFromURL(note.ID)
	var commentID string
	err = s.db.QueryRow(`
		INSERT INTO posts (author_id, content, visibility, parent_id, is_remote, remote_post_id, remote_instance, content_warning, emojis, published_at)
		VALUES ($1, $2, $3, $4, true, $5, $6, $7, $8, $9)
		ON CONFLICT (remote_post_id, remote_instance) WHERE is_remote = true AND remote_post_id != '' DO NOTHING
		RETURNING id
	`, remoteUserID, HTMLToPlainText(note.Content), visibility, parentID, note.ID, domain, HTMLToPlainText(note.Summary),
		emojisJSON(emojisFromAPTags(note.Tag)), parseAPTime(note.Published)).Scan(&commentID)
	if err != nil {
		// ON CONFLICT DO NOTHING with a RETURNING clause yields sql.ErrNoRows
		// when the row already existed — expected on redelivery, not an error.
		return
	}
	s.storeInboundImages(commentID, imageURLs, imageAlts)
	s.storeInboundVideo(commentID, videoURL)
	s.storeInboundVideoMeta(commentID, matchVideoMeta(note.Attachment)) // AGORA-437
	s.storeHashtags(commentID, hashtagsFromAPTags(note.Tag)) // AGORA-213

	// AGORA-340: this instance owns the thread, so it is the only party that
	// knows the audience and the only one that can complete the conversation.
	// Forwarded verbatim, and only onward: a reply that arrived as a forward is
	// not forwarded again, or two instances would bounce it between them.
	if !forwarded && visibility == "friends" && len(rawActivity) > 0 {
		go s.FanOutThreadReply(rootPostID, note.AttributedTo, rawActivity)
	}

	if s.notif != nil {
		if postAuthorID != remoteUserID {
			s.notif.CreateOnComment(postAuthorID, remoteUserID, "post_comment", rootPostID, commentID, "") // AGORA-460
		}
	}
}

// handleInboundUpdate is handleInboundCreate's edit-time counterpart
// (AGORA-168) — a followed account's own post or a remote reply we already
// ingested has been edited on its origin server, and should stop being
// stale. Deliberately does not fall back to inserting a new row on a
// cache miss (unlike Create's ON CONFLICT DO NOTHING dance): an Update for a
// post Agora never ingested in the first place is a safe no-op, not a
// reason to retroactively ingest it now.
func (s *Service) handleInboundUpdate(verifiedActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var note struct {
		ID           string           `json:"id"`
		Type         string           `json:"type"` // AGORA-210
		AttributedTo string           `json:"attributedTo"`
		Content      string           `json:"content"`
		Summary      string           `json:"summary"`
		Attachment   apAttachmentList `json:"attachment"`
		Tag          []apTagEntry     `json:"tag"` // AGORA-213
		OneOf        []apPollOption   `json:"oneOf"`
		AnyOf        []apPollOption   `json:"anyOf"`
		EndTime      string           `json:"endTime"`
	}
	if err := json.Unmarshal(objectRaw, &note); err != nil {
		return
	}
	if note.AttributedTo == "" || note.ID == "" {
		return
	}

	// Same cryptographic tie-back handleInboundCreate does: an edit can only be
	// applied by the same actor whose signature we already verified.
	//
	// AGORA-347 adds the one exception, and it is the same one AGORA-340 made
	// for the reply itself. An edit forwarded by the owner of a limited thread
	// is attributed to the replier and signed by the thread's author, so this
	// check would refuse every forwarded edit and the fan-out below would be
	// delivering into a wall. Authorised by thread ownership instead, verified
	// against a thread this instance already holds.
	forwarded := note.AttributedTo != verifiedActor
	if forwarded && !s.isThreadOwnerForwardingComment(verifiedActor, s.localPostIDForRemoteObject(note.ID, note.AttributedTo)) {
		return
	}

	// AGORA-323: an edit to a direct message, matched on the sender's own
	// object id and scoped to that sender, so one instance cannot edit
	// another's messages. Tried before the post path because a message id
	// resolves to no post and would otherwise be a silent no-op.
	if s.handleInboundDirectMessageUpdate(verifiedActor, note.ID, note.Content) {
		return
	}

	domain := domainFromURL(note.ID)
	var postID string
	// Scoped to the actor's own remote_post_id/remote_instance pair, joined
	// through the post's author actually being verifiedActor — a different
	// remote actor sending an Update can't touch a post they don't own, the
	// same defense-in-depth resolveFederatableTarget's callers already rely
	// on for Like/Announce.
	// Scoped to the author the edit claims, not the signer. For a direct edit
	// those are the same; for a forwarded one the author is the replier, and
	// attributing the edit to the forwarder would put their name on somebody
	// else's words.
	if err := s.db.QueryRow(`
		SELECT p.id FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.remote_post_id = $1 AND p.remote_instance = $2 AND u.ap_actor_url = $3 AND p.deleted_at IS NULL
	`, note.ID, domain, note.AttributedTo).Scan(&postID); err != nil {
		return // never ingested, or actor mismatch — safe no-op
	}

	imageURLs, videoURL := matchAttachments(note.Attachment)
	imageAlts := attachmentAlts(note.Attachment) // AGORA-400
	logUnmatchedAttachments(verifiedActor, objectRaw, note.Attachment, imageURLs, videoURL)

	s.db.Exec(`
		UPDATE posts SET content = $1, content_warning = $2, image_url = '', video_url = '', video_width = 0, video_height = 0, video_duration_ms = 0, edited_at = NOW(), emojis = $4
		WHERE id = $3
	`, HTMLToPlainText(note.Content), HTMLToPlainText(note.Summary), postID, emojisJSON(emojisFromAPTags(note.Tag)))
	// Attachments are fully replaced, not merged — clear the old multi-image
	// rows before reapplying whatever the edit currently carries, mirroring
	// EditPost's own replace-not-append handling of image_urls.
	s.db.Exec(`DELETE FROM post_photos WHERE post_id = $1`, postID)
	s.storeInboundImages(postID, imageURLs, imageAlts)
	s.storeInboundVideo(postID, videoURL)
	s.storeInboundVideoMeta(postID, matchVideoMeta(note.Attachment)) // AGORA-437
	// AGORA-210: Mastodon re-sends a poll's full object (not a diff) as vote
	// tallies change, so this is the mechanism that keeps an already-ingested
	// poll's counts from going stale over its lifetime.
	s.applyInboundPoll(postID, parseAPPoll(note.Type, note.OneOf, note.AnyOf, note.EndTime))
	// AGORA-213: same replace-not-merge treatment as attachments/poll above.
	s.storeHashtags(postID, hashtagsFromAPTags(note.Tag))

	// AGORA-347: this instance owns the thread, so it is the only party that
	// can carry the edit to the rest of the audience. Never re-forwards a
	// forward, for the same reason replies do not: two instances would bounce
	// it between them.
	if !forwarded {
		go s.FanOutThreadLifecycle(postID, note.AttributedTo, rawActivity)
	}
}

// logUnmatchedAttachments logs the raw "attachment" JSON when an inbound
// fediverse post carries attachments but none were recognized as an image
// or video (AGORA-180) — e.g. a threads.net post whose video never showed
// up in the feed. Authorized-fetch instances 404 an unsigned GET on the
// post's own canonical URL after the fact (same wall as AGORA-175), so this
// is the only way to see the actual shape of an attachment we're failing to
// capture, to fix the real cause instead of guessing at it.
func logUnmatchedAttachments(actor string, objectRaw json.RawMessage, attachments []apAttachment, imageURLs []string, videoURL string) {
	if len(attachments) == 0 || len(imageURLs) > 0 || videoURL != "" {
		return
	}
	var raw struct {
		Attachment json.RawMessage `json:"attachment"`
	}
	json.Unmarshal(objectRaw, &raw)
	log.Printf("federation: AGORA-180 inbound post from %s has %d attachment(s) but none matched image/video — raw: %s", actor, len(attachments), raw.Attachment)
}

// handleInboundAPDelete is handleInboundCreate's removal-time counterpart
// (AGORA-169) — a followed account has deleted a post Agora already
// ingested (top-level, or a reply into a local thread), and it shouldn't
// keep showing up here indefinitely just because the origin took it down.
// A Delete's object is either a bare object-id string or a Tombstone
// ({"id": ..., "type": "Tombstone"}) — both are handled. Named distinctly
// from federation.go's handleInboundDelete, which is the older custom
// pre-ActivityPub protocol's own unrelated delete handler.
func (s *Service) handleInboundAPDelete(verifiedActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var objectID string
	if err := json.Unmarshal(objectRaw, &objectID); err != nil || objectID == "" {
		var tombstone struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(objectRaw, &tombstone); err != nil || tombstone.ID == "" {
			return
		}
		objectID = tombstone.ID
	}

	// AGORA-323: withdrawing a direct message, same ownership scoping as the
	// edit above.
	if s.handleInboundDirectMessageDelete(verifiedActor, objectID) {
		return
	}

	domain := domainFromURL(objectID)

	// Scoped to the post's author actually being verifiedActor, the same
	// ownership check handleInboundUpdate uses, so one remote actor can't
	// delete a post ingested from someone else.
	//
	// AGORA-347: a Delete carries no attributedTo, only an id, so the author is
	// whoever this instance recorded as having written it. That makes the
	// forwarded case simpler than the edit's: resolve the row first, then
	// decide whether the signer is entitled to remove it, either by being its
	// author or by owning the limited thread it sits in.
	var postID, authorActor string
	s.db.QueryRow(`
		SELECT p.id, COALESCE(u.ap_actor_url, '')
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.remote_post_id = $1 AND p.remote_instance = $2 AND p.deleted_at IS NULL
	`, objectID, domain).Scan(&postID, &authorActor)
	if postID == "" {
		return // never ingested or already deleted, safe no-op
	}

	forwarded := authorActor != verifiedActor
	if forwarded && !s.isThreadOwnerForwardingComment(verifiedActor, postID) {
		return // not theirs to delete
	}

	res, err := s.db.Exec(`UPDATE posts SET deleted_at = NOW() WHERE id = $1 AND deleted_at IS NULL`, postID)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // raced with another delete
	}

	// AGORA-347: carry the withdrawal to the rest of a thread this instance
	// owns. A delete that reaches fewer people than the reply did is the
	// failure worth avoiding, which is the same call AGORA-343 made for posts.
	if !forwarded {
		go s.FanOutThreadLifecycle(postID, authorActor, rawActivity)
	}
}

// ingestFollowedPost handles a followed account's own top-level post
// (AGORA-146) — distinct from the reply-threading path above, gated on
// whether any local user actively follows this actor rather than on the
// post being a reply into a thread Agora already owns. Ingested once
// regardless of how many local users follow the actor (idempotent insert,
// same redelivery-tolerant pattern as the reply path) — per-viewer
// visibility is enforced later at custom-feed query time (execCustomFeed),
// not here, since a single ingested post is shared by every local follower.
func (s *Service) ingestFollowedPost(actorURL, noteID, content, summary string, imageURLs, imageAlts []string, videoURL string, poll *apPoll, tags []string, emojis map[string]string, publishedAt time.Time) {
	s.ingestFollowedPostAs("public", actorURL, noteID, content, summary, imageURLs, imageAlts, videoURL, poll, tags, emojis, publishedAt)
}

// ingestFollowedPostAs is ingestFollowedPost with the stored visibility made
// explicit (AGORA-337). Every caller but one wants "public"; a friends-only
// post from another Agora instance wants "friends", which is what makes the
// feed show it to the author's friends here and to nobody else.
func (s *Service) ingestFollowedPostAs(visibility, actorURL, noteID, content, summary string, imageURLs, imageAlts []string, videoURL string, poll *apPoll, tags []string, emojis map[string]string, publishedAt time.Time) (ingestedPostID string) {
	var followerUserID string
	s.db.QueryRow(`SELECT follower_user_id FROM ap_following WHERE followed_actor_url = $1 AND accepted = true LIMIT 1`, actorURL).Scan(&followerUserID)
	if followerUserID == "" {
		return ""
	}

	remoteUserID, err := s.getOrCreateRemoteAPUser(actorURL, followerUserID)
	if err != nil || remoteUserID == "" {
		return ""
	}

	domain := domainFromURL(noteID)
	var postID string
	err = s.db.QueryRow(`
		INSERT INTO posts (author_id, content, visibility, parent_id, is_remote, remote_post_id, remote_instance, content_warning, emojis, published_at)
		VALUES ($1, $2, $8, NULL, true, $3, $4, $5, $6, $7)
		ON CONFLICT (remote_post_id, remote_instance) WHERE is_remote = true AND remote_post_id != '' DO NOTHING
		RETURNING id
	`, remoteUserID, HTMLToPlainText(content), noteID, domain, HTMLToPlainText(summary), emojisJSON(emojis), publishedAt, visibility).Scan(&postID)
	if err != nil {
		// ON CONFLICT DO NOTHING + RETURNING yields sql.ErrNoRows on
		// redelivery (or a second local follower's copy of the same
		// delivery, since Agora presents one shared inbox per actor with no
		// sharedInbox optimization declared) — expected, not an error. Also
		// means the notification loop below only ever runs on the actual
		// first insert, never on a redelivery/duplicate no-op.
		return ""
	}
	s.storeInboundImages(postID, imageURLs, imageAlts)
	s.storeInboundVideo(postID, videoURL)
	s.applyInboundPoll(postID, poll) // AGORA-210
	s.storeHashtags(postID, tags)    // AGORA-213

	// AGORA-160/164/166: notify local users who actively follow this actor,
	// have the global fediverse-notifications toggle on, AND have
	// specifically opted into notifications for this account (af.notify) —
	// following alone no longer implies notification, same as local
	// profiles. A single ingested post is shared by all of them (per
	// AGORA-146's design), so this is a loop over followers, not a single
	// notif.Create.
	if s.notif != nil {
		rows, err := s.db.Query(`
			SELECT af.follower_user_id
			FROM ap_following af JOIN users u ON u.id = af.follower_user_id
			WHERE af.followed_actor_url = $1 AND af.accepted = true
			  AND af.notify = true AND u.fediverse_notifications_enabled = true
		`, actorURL)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var followerID string
				if rows.Scan(&followerID) == nil {
					s.notif.Create(followerID, remoteUserID, "fediverse_post", postID, "")
				}
			}
		}
	}
	return postID
}

// storeInboundImages persists a remote Note's image attachments — a single
// URL into posts.image_url, or all of them into post_photos plus the first
// into image_url too, mirroring how pages.CreatePost and postImages'
// read-side already treat the multi-image case. imageAlts are the matching
// descriptions (AGORA-400), as attachmentAlts returns them.
func (s *Service) storeInboundImages(postID string, imageURLs, imageAlts []string) {
	if len(imageURLs) == 0 {
		return
	}
	alts := alttext.Clean(imageAlts, len(imageURLs))
	s.db.Exec(`UPDATE posts SET image_url = $1, image_alt = $2 WHERE id = $3`, imageURLs[0], alts[0], postID)
	if len(imageURLs) > 1 {
		for i, u := range imageURLs {
			s.db.Exec(`INSERT INTO post_photos (post_id, url, position, alt) VALUES ($1, $2, $3, $4)`, postID, u, i, alts[i])
		}
	}
}

// storeInboundVideo persists a remote Note's video attachment into the same
// video_url column Agora's own native video posts use (AGORA-161) — no
// video_thumb_url equivalent exists in ActivityPub's Attachment shape, so
// that column is left at its default empty string; PostCard already treats
// video_thumb_url as optional.
func (s *Service) storeInboundVideo(postID, videoURL string) {
	if videoURL == "" {
		return
	}
	s.db.Exec(`UPDATE posts SET video_url = $1 WHERE id = $2`, videoURL, postID)
}

// resolveReplyTarget resolves an inReplyTo URL to a local insertion point,
// applying the same two-level depth cap CreateComment enforces (feed.go)
// so inbound replies can't create threads deeper than the UI supports.
// inReplyTo may point at either one of our own post/comment AP object URLs,
// or a previously-ingested remote reply (looked up by remote_post_id).
func (s *Service) resolveReplyTarget(inReplyTo string) (parentID, rootPostID, visibility, postAuthorID string, externalOnly bool, ok bool) {
	targetID := localPostIDFromURL(inReplyTo, s.cfg.InstanceDomain)
	if targetID == "" {
		s.db.QueryRow(`SELECT id FROM posts WHERE remote_post_id = $1 AND is_remote = true`, inReplyTo).Scan(&targetID)
	}
	if targetID == "" {
		return "", "", "", "", false, false
	}

	var targetParentID *string
	if err := s.db.QueryRow(`SELECT parent_id FROM posts WHERE id = $1 AND deleted_at IS NULL`, targetID).
		Scan(&targetParentID); err != nil {
		return "", "", "", "", false, false
	}

	if targetParentID == nil {
		// Target is a top-level post — the reply becomes a depth-0 comment.
		rootPostID = targetID
	} else {
		// Target is itself a comment — walk up one more level. If ITS parent
		// also has a parent, target is already as deep as the UI allows.
		var grandParentID *string
		s.db.QueryRow(`SELECT parent_id FROM posts WHERE id = $1 AND deleted_at IS NULL`, *targetParentID).Scan(&grandParentID)
		if grandParentID != nil {
			return "", "", "", "", false, false
		}
		rootPostID = *targetParentID
	}
	parentID = targetID

	if err := s.db.QueryRow(`SELECT visibility, author_id, external_only FROM posts WHERE id = $1 AND deleted_at IS NULL`, rootPostID).
		Scan(&visibility, &postAuthorID, &externalOnly); err != nil || postAuthorID == "" {
		return "", "", "", "", false, false
	}
	return parentID, rootPostID, visibility, postAuthorID, externalOnly, true
}

// localPostIDFromURL extracts the trailing post/comment UUID from one of our
// own AP object URLs — either a user actor's
// (.../federation/users/{username}/posts/{id}[/activity]) or a page actor's
// (.../federation/pages/{slug}/posts/{id}[/activity]), added by AGORA-115 so
// future inbound reply/like support for pages doesn't need to touch this
// parsing again — returning "" for anything that isn't ours.
func localPostIDFromURL(u, instanceDomain string) string {
	for _, prefix := range []string{"/federation/users/", "/federation/pages/"} {
		base := strings.TrimRight(instanceDomain, "/") + prefix
		if !strings.HasPrefix(u, base) {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(u, base), "/")
		if len(parts) < 3 || parts[1] != "posts" {
			return ""
		}
		return strings.SplitN(parts[2], "#", 2)[0]
	}
	return ""
}

// getOrCreateRemoteAPUser returns the local stub user id for a remote AP
// actor, fetching and caching their profile on first sight. Distinct from
// getOrCreateRemoteUser (federation.go), which is the old custom protocol's
// stub creation via its own non-standard profile endpoint. signerUserID is
// whichever local user this cache-miss fetch is happening on behalf of
// (a reply's recipient, an existing follower, etc.) — the fetch is signed as
// them so authorized-fetch instances like Threads don't blanket-404 it.
func (s *Service) getOrCreateRemoteAPUser(actorURL, signerUserID string) (string, error) {
	var id, inboxURL string
	s.db.QueryRow(`SELECT id, ap_inbox_url FROM users WHERE ap_actor_url = $1`, actorURL).Scan(&id, &inboxURL)
	// AGORA-254: a cache hit with no inbox URL is a broken/stale stub — every
	// outbound delivery keyed off it (Like, Announce, a repost's own
	// Create) silently no-ops forever via lookupRemoteTarget's ok=false,
	// with nothing logged anywhere, since a plain id match short-circuited
	// here before ever re-checking completeness. Self-heal by falling
	// through to a fresh fetch+upsert instead of trusting the stale row
	// indefinitely — upsertRemoteAPUser's ON CONFLICT patches the existing
	// row's ap_inbox_url (among other fields) rather than erroring on the
	// now-duplicate ap_actor_url.
	if id != "" && inboxURL != "" {
		return id, nil
	}
	if id != "" {
		log.Printf("federation: cached actor %s has no inbox URL, re-fetching to repair", actorURL)
	}

	profile, err := s.fetchActorProfileSigned(signerUserID, actorURL)
	if err != nil {
		return "", err
	}
	return s.upsertRemoteAPUser(actorURL, profile)
}

// upsertRemoteAPUser is getOrCreateRemoteAPUser's cache-miss body, split out
// so a caller that already has a freshly-fetched profile (e.g.
// FollowFediverseAccount, which fetches it anyway to get the inbox URL)
// doesn't need to fetch it again over the network a second time.
func (s *Service) upsertRemoteAPUser(actorURL string, profile *remoteActorProfile) (string, error) {
	var id string
	domain := domainFromURL(actorURL)
	handle := profile.PreferredUsername
	if handle == "" {
		handle = "user"
	}
	displayName := profile.Name
	if displayName == "" {
		displayName = handle + "@" + domain
	}
	syntheticUsername := handle + "@" + domain

	// AGORA-164: profile_private defaults to TRUE for any users row that
	// doesn't explicitly set it, which meant every remote stub was
	// unreachable via GetPost's non-author access check (a local viewer can
	// never be "friends" with a remote stub) — the post rendered fine inside
	// a custom feed (execCustomFeed doesn't check profile_private) but its
	// permalink 403'd for everyone. A followed remote account's posts are
	// public by definition (ingestFollowedPost only ever ingests public
	// posts), so the stub itself has no reason to read as private.
	// AGORA-306: manually_approves_followers is refreshed on conflict, not just
	// set on insert — it's the one cached field a remote account can toggle at
	// will (locking or unlocking their account), so a first-seen value kept
	// forever would leave the lock badge permanently wrong for them.
	// AGORA-308: a re-sync whose actor fetch comes back with no icon/image
	// (parse hiccup, or the remote server genuinely omitting it that time)
	// must not blank out a previously-cached avatar/cover — NULLIF/COALESCE
	// keeps the existing value when the freshly-fetched one is empty.
	// AGORA-380: and keeps a local copy (mediacache) when it's a copy of the
	// very image just fetched, rather than flipping back to the remote URL
	// until cacheActorImages swaps it in again.
	err := s.db.QueryRow(`
		INSERT INTO users (username, email, password_hash, display_name, avatar_url, cover_url, bio,
		                   email_verified, is_remote, remote_user_id, remote_instance, remote_synced_at,
		                   ap_actor_url, ap_inbox_url, profile_private, emojis, manually_approves_followers)
		VALUES ($1, $1, '', $2, $3, $4, $5, true, true, $6, $7, NOW(), $8, $9, false, $10, $11)
		ON CONFLICT (ap_actor_url) WHERE ap_actor_url != '' DO UPDATE
		  SET display_name = $2,
		      avatar_url = CASE WHEN EXISTS (SELECT 1 FROM remote_media_cache c WHERE c.source_url = $3 AND c.local_url = users.avatar_url)
		                        THEN users.avatar_url ELSE COALESCE(NULLIF($3, ''), users.avatar_url) END,
		      cover_url  = CASE WHEN EXISTS (SELECT 1 FROM remote_media_cache c WHERE c.source_url = $4 AND c.local_url = users.cover_url)
		                        THEN users.cover_url ELSE COALESCE(NULLIF($4, ''), users.cover_url) END,
		      bio = $5, remote_synced_at = NOW(), ap_inbox_url = $9, profile_private = false, emojis = $10, manually_approves_followers = $11
		RETURNING id
	`, syntheticUsername, displayName, profile.IconURL, profile.ImageURL, HTMLToPlainText(profile.Summary),
		handle, domain, actorURL, profile.Inbox, emojisJSON(profile.Emojis), profile.ManuallyApprovesFollowers,
	).Scan(&id)
	if err != nil {
		return "", err
	}
	go s.cacheActorImages(id, profile.IconURL, profile.ImageURL)
	return id, nil
}

// isSelfActorUpdate reports whether an Update's object is the sending actor
// itself. Only the actor's own profile counts: anything else is left to
// handleInboundUpdate, and one actor can never refresh another's profile.
func isSelfActorUpdate(objectRaw json.RawMessage, verifiedActor string) bool {
	var obj struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(objectRaw, &obj); err != nil || obj.ID == "" || obj.ID != verifiedActor {
		return false
	}
	switch obj.Type {
	case "Person", "Service", "Application", "Group", "Organization":
		return true
	}
	return false
}

// refreshRemoteActor (AGORA-380) re-fetches a cached remote actor's profile
// and writes it back, which also re-caches its avatar and cover. The profile
// is fetched from the actor's own server rather than read off whatever
// object triggered the refresh, so the result is always the authoritative
// current one. An actor with no stub here is ignored: there's nothing to
// refresh, and a stray Update shouldn't create one.
//
// remote_synced_at is bumped even when the fetch fails, so an actor whose
// server is gone drops to the back of syncStaleAPActors' queue instead of
// being retried on every pass.
func (s *Service) refreshRemoteActor(actorURL string) error {
	var id string
	if err := s.db.QueryRow(`SELECT id FROM users WHERE ap_actor_url = $1 AND is_remote = true`, actorURL).Scan(&id); err != nil {
		return err
	}
	if s.isInstanceBlocked(domainFromURL(actorURL)) {
		return fmt.Errorf("instance is blocked")
	}

	var profile *remoteActorProfile
	var err error
	if signer := s.signerUserIDForActorFetch(actorURL); signer != "" {
		profile, err = s.fetchActorProfileSigned(signer, actorURL)
	} else {
		profile, err = s.fetchActorProfileSignedAsInstance(actorURL)
	}
	if err != nil || profile == nil || profile.Inbox == "" {
		s.db.Exec(`UPDATE users SET remote_synced_at = NOW() WHERE id = $1`, id)
		if err == nil {
			err = fmt.Errorf("actor has no inbox")
		}
		log.Printf("federation: refreshing actor %s: %v", actorURL, err)
		return err
	}
	_, err = s.upsertRemoteAPUser(actorURL, profile)
	return err
}

// syncStaleAPActors (AGORA-380) refreshes ActivityPub stubs not synced in a
// day. Before this, a stub was fetched once on first sight and then kept
// forever unless the account was followed again, so profile changes never
// arrived from servers that don't send Update(Person) to us. The legacy
// syncStaleRemoteUsers only ever covered Agora-protocol stubs (AGORA-330).
//
// Limited to accounts someone here actually sees: ones a local user follows
// or is followed by, and ones that have posted here in the last two weeks.
// That keeps the work bounded on an instance that has cached thousands of
// relay authors nobody looks at.
func (s *Service) syncStaleAPActors() {
	for _, a := range s.staleAPActors(24*time.Hour, 50) {
		s.refreshRemoteActor(a)
	}
}

// staleAPActors lists up to limit ActivityPub actors, among the ones people
// here see, that haven't been synced for at least minAge, oldest first.
func (s *Service) staleAPActors(minAge time.Duration, limit int) []string {
	rows, err := s.db.Query(`
		SELECT u.ap_actor_url FROM users u
		WHERE u.is_remote = true AND COALESCE(u.ap_actor_url, '') LIKE 'https://%'
		  AND (u.remote_synced_at IS NULL OR u.remote_synced_at < NOW() - make_interval(secs => $1))
		  AND (
		    EXISTS (SELECT 1 FROM ap_following f WHERE f.followed_actor_url = u.ap_actor_url)
		    OR EXISTS (SELECT 1 FROM ap_followers f WHERE f.follower_actor_url = u.ap_actor_url)
		    OR EXISTS (SELECT 1 FROM posts p WHERE p.author_id = u.id AND p.created_at > NOW() - INTERVAL '14 days')
		  )
		ORDER BY u.remote_synced_at ASC NULLS FIRST
		LIMIT $2
	`, minAge.Seconds(), limit)
	if err != nil {
		log.Printf("federation: listing stale actors: %v", err)
		return nil
	}
	defer rows.Close()
	var actors []string
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil {
			actors = append(actors, a)
		}
	}
	return actors
}

// ErrNotRefreshable is returned for an account that isn't a cached remote one.
var ErrNotRefreshable = errors.New("not a remote account")

// remoteRefreshCooldown is how soon one remote profile may be refreshed again
// on request, so repeated clicks don't hammer the other server.
const remoteRefreshCooldown = 2 * time.Minute

// RefreshRemoteProfile (AGORA-381) refreshes one remote account's cached
// profile now instead of waiting for the hourly sync. Covers both an
// ActivityPub stub and a legacy Agora-protocol one. A refresh within the
// cooldown is a no-op: the profile is as fresh as it is going to get.
func (s *Service) RefreshRemoteProfile(remoteUserID string) error {
	var synced sql.NullTime
	if err := s.db.QueryRow(`SELECT remote_synced_at FROM users WHERE id = $1 AND is_remote = true`, remoteUserID).Scan(&synced); err != nil {
		return ErrNotRefreshable
	}
	if synced.Valid && time.Since(synced.Time) < remoteRefreshCooldown {
		return nil
	}
	return s.refreshRemoteUser(remoteUserID)
}

// refreshRemoteUser is RefreshRemoteProfile without the cooldown, for
// refreshes the instance decides on itself rather than ones a person asks for.
func (s *Service) refreshRemoteUser(remoteUserID string) error {
	var actorURL, handle, instance string
	if err := s.db.QueryRow(`
		SELECT COALESCE(ap_actor_url, ''), COALESCE(remote_user_id, ''), COALESCE(remote_instance, '')
		  FROM users WHERE id = $1 AND is_remote = true
	`, remoteUserID).Scan(&actorURL, &handle, &instance); err != nil {
		return ErrNotRefreshable
	}
	switch {
	case strings.HasPrefix(actorURL, "https://"):
		return s.refreshRemoteActor(actorURL)
	case handle != "" && instance != "":
		return s.refreshLegacyRemoteUser(handle, instance)
	}
	return ErrNotRefreshable
}

// bulkRefreshRunning keeps RefreshAllRemoteProfiles to one run at a time.
var bulkRefreshRunning atomic.Bool

// RefreshAllRemoteProfiles (AGORA-381) starts a background refresh of every
// remote account people here see, without waiting for the daily schedule. It
// works in batches of 50 and skips anything refreshed in the last ten
// minutes, so a second click soon after has little left to do. Reports false
// if a run is already going.
func (s *Service) RefreshAllRemoteProfiles() bool {
	if !bulkRefreshRunning.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer bulkRefreshRunning.Store(false)
		refreshed := 0
		// refreshRemoteActor bumps remote_synced_at even when the fetch
		// fails, so every batch shrinks the pool and this always ends. The
		// batch cap is only a backstop.
		for batch := 0; batch < 200; batch++ {
			actors := s.staleAPActors(10*time.Minute, 50)
			if len(actors) == 0 {
				break
			}
			for _, a := range actors {
				s.refreshRemoteActor(a)
				refreshed++
			}
		}
		log.Printf("federation: on-demand refresh of %d remote profile(s) finished", refreshed)
	}()
	return true
}

// cacheActorImages (AGORA-380) swaps a remote stub's hot-linked avatar and
// cover for local copies. Run after the upsert rather than inside it so a
// slow image server never holds up inbox processing; until it finishes the
// stub simply shows the remote URL, as it always used to.
//
// Each swap only applies while the column still holds the URL it was copied
// from, so a newer profile update that lands meanwhile isn't overwritten.
func (s *Service) cacheActorImages(userID, iconURL, imageURL string) {
	if s.mcache == nil {
		return
	}
	for _, img := range []struct{ column, kind, url string }{
		{"avatar_url", mediacache.KindAvatar, iconURL},
		{"cover_url", mediacache.KindCover, imageURL},
	} {
		if img.url == "" {
			continue
		}
		local, err := s.mcache.Store(img.url, img.kind)
		if err != nil {
			if err != mediacache.ErrDisabled {
				log.Printf("federation: caching %s %s: %v", img.kind, img.url, err)
			}
			continue
		}
		s.db.Exec(`UPDATE users SET `+img.column+` = $2 WHERE id = $1 AND `+img.column+` = $3`, userID, local, img.url)
	}
}

// HTMLToPlainText converts the (sanitized) HTML content fediverse software
// sends in a Note's "content" field into plain text, consistent with how
// Agora's own renderContent expects plain text and does its own @mention/URL
// linkification. Good enough for the small tag set Mastodon etc. emit
// (p, br, a, span, strong, em, ...); not a general HTML sanitizer.
var htmlTagRe = regexp.MustCompile(`<[^>]*>`)
var htmlBlockBreakRe = regexp.MustCompile(`(?i)<(br|/p|/li)\s*/?>`)
var htmlATagRe = regexp.MustCompile(`(?is)<a\s[^>]*href=["']([^"']*)["'][^>]*>(.*?)</a>`)

func HTMLToPlainText(s string) string {
	s = htmlBlockBreakRe.ReplaceAllString(s, "\n")
	// Preserve <a> hrefs before the generic tag strip below discards them —
	// Mastodon etc. wrap auto-linked URLs in nested <span>s (to CSS-truncate
	// the visible portion), so link text is usually already the URL once its
	// own tags are stripped; @mentions/#hashtags are likewise already
	// meaningful as bare text. linkify.PlainTextLink decides the rest: link
	// text that renderContent would not link back to the same href on its
	// own (a scheme-less or shortened URL, AGORA-375, or "click here") is
	// replaced by, or followed by, the real href.
	s = htmlATagRe.ReplaceAllStringFunc(s, func(m string) string {
		parts := htmlATagRe.FindStringSubmatch(m)
		href := strings.TrimSpace(html.UnescapeString(parts[1]))
		text := strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(parts[2], "")))
		return linkify.PlainTextLink(text, href)
	})
	s = htmlTagRe.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

// ── Inbound Like / Announce (favorites / boosts) ──────────────────────────────

// resolveFederatableTarget resolves an object URL to one of our own local
// posts the given actor is allowed to interact with — not blocked, post
// still exists/public, author still ap-enabled. Shared by inbound Like and
// Announce, which (unlike Create) only ever target a post directly, never a
// remote-comment reply chain, so this is simpler than resolveReplyTarget.
func (s *Service) resolveFederatableTarget(verifiedActor, objectURL string) (postID, postAuthorID string, ok bool) {
	return s.resolveFederatableTargetFor(verifiedActor, verifiedActor, objectURL)
}

// resolveFederatableTargetFor separates the signer from the party whose
// relationship to the author is being checked (AGORA-341).
//
// They are the same for every direct interaction, which is what
// resolveFederatableTarget passes. They differ for a forwarded one, where the
// signer is the thread's owner and authorizeAs is empty, because ownership has
// already been verified and no relationship to the liker is required or
// meaningful.
func (s *Service) resolveFederatableTargetFor(verifiedActor, authorizeAs, objectURL string) (postID, postAuthorID string, ok bool) {
	if s.isInstanceBlocked(domainFromURL(verifiedActor)) {
		return "", "", false
	}
	postID = localPostIDFromURL(objectURL, s.cfg.InstanceDomain)
	if postID == "" {
		return "", "", false
	}
	var visibility string
	var profilePrivate, apEnabled, externalOnly bool
	err := s.db.QueryRow(`
		SELECT p.author_id, p.visibility, u.profile_private, u.activitypub_enabled, p.external_only
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.deleted_at IS NULL
	`, postID).Scan(&postAuthorID, &visibility, &profilePrivate, &apEnabled, &externalOnly)
	if err != nil || !apEnabled {
		return "", "", false
	}

	// AGORA-339: the same widening the reply path needed, in the one place that
	// gates Likes, Undo(Like), Announce and Undo(Announce). It read
	// `visibility != "public"` and nothing else, so a remote friend could see a
	// friends-only post but not react to it, and their reaction disappeared
	// without a word.
	//
	// Friends-only opens to the author's accepted friends and nobody else,
	// which is the same rule that decided who could see the post. Everything
	// with no federated audience yet ('group', plain 'private') stays closed.
	//
	// AGORA-373: an external_only post is stored 'private' but was delivered
	// to the Fediverse exactly like a public post, so a Like/Announce
	// targeting it is opened the same way a public post's is.
	switch {
	case authorizeAs == "":
		// Forwarded: authorised by thread ownership, verified by the caller.
		if visibility != "friends" && visibility != "group" {
			return "", "", false
		}
	case visibility == "public", externalOnly:
		if profilePrivate {
			return "", "", false
		}
	case visibility == "friends":
		if !s.isAcceptedFriendByActor(postAuthorID, authorizeAs) {
			return "", "", false
		}
	case visibility == "group":
		// AGORA-342: a friend-list post opens to the members of that list, which
		// is precisely the set it was delivered to.
		if !s.isAddressedListMember(postID, authorizeAs) {
			return "", "", false
		}
	default:
		return "", "", false
	}
	return postID, postAuthorID, true
}

func (s *Service) handleInboundLike(verifiedActor, activityActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}

	// AGORA-341: reactions fan out the same way replies do (AGORA-340), and so
	// need the same distinction between who signed and who acted. Without it a
	// forwarded Like would be recorded as the thread owner reacting to their
	// own post, and Carol's reaction count would still disagree with Alice's,
	// just for a different reason.
	liker := activityActor
	if liker == "" {
		liker = verifiedActor
	}
	forwarded := liker != verifiedActor
	if forwarded && !s.isThreadOwnerForwarding(verifiedActor, objectURL) {
		return
	}

	// A forwarded Like is authorised by thread ownership, already checked, so
	// it is the signer's own right to speak for this thread that is verified
	// rather than the liker's relationship to us.
	authorizeAs := verifiedActor
	if forwarded {
		authorizeAs = ""
	}
	postID, postAuthorID, ok := s.resolveFederatableTargetFor(verifiedActor, authorizeAs, objectURL)
	if !ok {
		return
	}
	remoteUserID, err := s.getOrCreateRemoteAPUser(liker, postAuthorID)
	if err != nil || remoteUserID == "" {
		return
	}

	// AGORA-360: another Agora instance carries the exact reaction chosen in
	// this custom property (see DeliverLike's outbound side) — real
	// fediverse software never sets it, and this defaults to a plain "like"
	// exactly as before when it's absent. Trusting a claimed value from an
	// unconfirmed sender costs nothing worse than showing the wrong (but
	// still validly normalized) reaction type locally, so this doesn't
	// independently re-verify the sender's software the way DeliverLike
	// checks isAgoraInstance on the way out.
	reactionType := "like"
	if len(rawActivity) > 0 {
		var likeExt struct {
			AgoraReaction string `json:"agoraReaction"`
		}
		if json.Unmarshal(rawActivity, &likeExt) == nil && likeExt.AgoraReaction != "" {
			if normalized, ok := store.NormalizeReaction(likeExt.AgoraReaction); ok {
				reactionType = normalized
			}
		}
	}

	// AGORA-157: write to reactions, not the legacy likes table — the UI's
	// like button (ReactPost) writes there, and enrichReactions (feed.go)
	// only falls back to likes for a post that has zero reactions rows at
	// all, so a Like landing in likes is invisible to the reaction
	// count/list for virtually every real post. Mirrors ReactPost's own
	// upsert + legacy-row cleanup exactly.
	//
	// AGORA-360: DO UPDATE instead of the old DO NOTHING, but only when the
	// type actually changed — WHERE reactions.reaction_type IS DISTINCT
	// FROM $3 keeps a genuine redelivery of the same reaction a true no-op
	// (RowsAffected=0 below, preserving the anti-redelivery-spam guard)
	// while a real change (love -> pride from the same Agora peer) reports
	// as affected and updates.
	res, err := s.db.Exec(`
		INSERT INTO reactions (user_id, post_id, reaction_type)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_id, post_id) DO UPDATE SET reaction_type = $3
		WHERE reactions.reaction_type IS DISTINCT FROM $3
	`, remoteUserID, postID, reactionType)
	if err != nil {
		return
	}
	s.db.Exec(`DELETE FROM likes WHERE user_id = $1 AND post_id = $2`, remoteUserID, postID)
	if n, _ := res.RowsAffected(); n == 0 {
		return // already recorded this exact reaction — redelivery, don't re-notify
	}

	// AGORA-341: forward to the rest of the audience, so a reaction count means
	// the same thing on every instance in the thread. Gated on this being a
	// genuinely new reaction, since the redelivery return above is what keeps a
	// retried Like from being fanned out repeatedly. Never re-forwards a
	// forward, for the same reason replies do not.
	if !forwarded && len(rawActivity) > 0 {
		go s.FanOutThreadReply(postID, liker, rawActivity)
	}

	if s.notif != nil && postAuthorID != remoteUserID {
		var parentID *string
		s.db.QueryRow(`SELECT parent_id FROM posts WHERE id = $1`, postID).Scan(&parentID)
		notifType := "post_like"
		if parentID != nil {
			notifType = "comment_like"
		}
		s.notif.Create(postAuthorID, remoteUserID, notifType, postID, "")
	}
}

// handleInboundQuoteRequest answers a FEP-044f QuoteRequest — sent to a
// post's author's inbox by the quoting user's own server, before it'll let
// that quote render anywhere. buildNoteObject already advertises
// automaticApproval: Public for canQuote (AGORA-255), so there's no manual
// review queue here: every structurally valid request against one of our
// own eligible posts is granted immediately, recorded so the same request
// (redelivered, or re-checked later by a third server) always resolves to
// the same dereferenceable QuoteAuthorization, and answered with the
// Accept/result the requesting server needs to actually show the quote.
func (s *Service) handleInboundQuoteRequest(requestID, verifiedActor string, objectRaw, instrumentRaw json.RawMessage) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	postID, postAuthorID, ok := s.resolveFederatableTarget(verifiedActor, objectURL)
	if !ok {
		return
	}
	var instrument struct {
		ID string `json:"id"`
	}
	json.Unmarshal(instrumentRaw, &instrument)
	if instrument.ID == "" {
		return
	}

	var authID string
	err := s.db.QueryRow(`
		INSERT INTO quote_authorizations (post_id, quoting_actor_url, quoting_object_url)
		VALUES ($1, $2, $3)
		ON CONFLICT (post_id, quoting_object_url) DO UPDATE SET quoting_actor_url = $2
		RETURNING id
	`, postID, verifiedActor, instrument.ID).Scan(&authID)
	if err != nil || authID == "" {
		return
	}

	var username string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, postAuthorID).Scan(&username)
	if username == "" {
		return
	}
	remoteUserID, err := s.getOrCreateRemoteAPUser(verifiedActor, postAuthorID)
	if err != nil || remoteUserID == "" {
		return
	}
	var inboxURL string
	s.db.QueryRow(`SELECT ap_inbox_url FROM users WHERE id = $1`, remoteUserID).Scan(&inboxURL)
	if inboxURL == "" {
		return
	}

	actor := s.actorURL(username)
	quoteAuthContext := []any{
		"https://www.w3.org/ns/activitystreams",
		map[string]string{"QuoteRequest": "https://w3id.org/fep/044f#QuoteRequest"},
	}
	accept := map[string]any{
		"@context": quoteAuthContext,
		"id":       actor + "/posts/" + postID + "/quote-accepts/" + authID,
		"type":     "Accept",
		"actor":    actor,
		"object": map[string]any{
			"type": "QuoteRequest",
			"id":   requestID,
		},
		"result": actor + "/posts/" + postID + "/quote-authorizations/" + authID,
	}
	s.enqueueAPDelivery(postAuthorID, inboxURL, accept)
}

// GetQuoteAuthorization serves the dereferenceable FEP-044f QuoteAuthorization
// object a quoting server's Accept "result" points at — the stamp other
// servers check to verify a rendered quote was actually granted by the
// quoted post's author, not merely claimed.
func (s *Service) GetQuoteAuthorization(w http.ResponseWriter, r *http.Request) {
	handle := chi.URLParam(r, "handle")
	postID := chi.URLParam(r, "postID")
	authID := chi.URLParam(r, "authID")

	var quotingObjectURL string
	err := s.db.QueryRow(`
		SELECT qa.quoting_object_url
		FROM quote_authorizations qa
		JOIN posts p ON p.id = qa.post_id
		JOIN users u ON u.id = p.author_id
		WHERE qa.id = $1 AND qa.post_id = $2 AND u.username = $3
	`, authID, postID, handle).Scan(&quotingObjectURL)
	if err != nil || quotingObjectURL == "" {
		writeError(w, 404, "quote authorization not found")
		return
	}

	actor := s.actorURL(handle)
	obj := map[string]any{
		"@context": []any{
			"https://www.w3.org/ns/activitystreams",
			map[string]string{"QuoteAuthorization": "https://w3id.org/fep/044f#QuoteAuthorization"},
		},
		"id":                actor + "/posts/" + postID + "/quote-authorizations/" + authID,
		"type":              "QuoteAuthorization",
		"attributedTo":      actor,
		"interactionTarget": actor + "/posts/" + postID,
		"interactingObject": quotingObjectURL,
	}
	w.Header().Set("Content-Type", "application/activity+json")
	json.NewEncoder(w).Encode(obj)
}

// handleInboundUndoLike removes a reaction and, in a limited thread this
// instance owns, forwards the withdrawal to the rest of that thread's audience.
//
// AGORA-344: the fan-out is the half AGORA-341 left. Without it, counts agreed
// across instances until somebody changed their mind and then drifted apart
// exactly as before, which is the worse failure of the two: it looks correct
// most of the time and goes wrong only on a specific action.
//
// The parameters mirror handleInboundLike for the same reason it needed them:
// activityActor is who withdrew the reaction and verifiedActor is who signed,
// and for a forwarded Undo they differ. Keying the removal on the signer would
// try to un-react on behalf of the thread owner, leaving the reaction it was
// meant to remove in place on every instance downstream.
func (s *Service) handleInboundUndoLike(verifiedActor, activityActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	postID := localPostIDFromURL(objectURL, s.cfg.InstanceDomain)
	if postID == "" {
		return
	}

	unliker := activityActor
	if unliker == "" {
		unliker = verifiedActor
	}
	forwarded := unliker != verifiedActor
	if forwarded && !s.isThreadOwnerForwarding(verifiedActor, objectURL) {
		return
	}

	// Resolved through remoteUserIDForActor rather than a bare ap_actor_url
	// lookup, so a reaction from somebody held as a legacy stub can still be
	// withdrawn. No actor fetch: removing a reaction from an account we have
	// never seen is a no-op, so there is nothing to create.
	remoteUserID := s.remoteUserIDForActor(unliker)
	if remoteUserID == "" {
		return
	}

	// Only remove the reaction if it's still the 'like' we created — a remote
	// actor's Undo(Like) shouldn't be able to clear a since-changed reaction.
	res, err := s.db.Exec(`DELETE FROM reactions WHERE user_id = $1 AND post_id = $2 AND reaction_type = 'like'`, remoteUserID, postID)
	if err != nil {
		return
	}
	s.db.Exec(`DELETE FROM likes WHERE user_id = $1 AND post_id = $2`, remoteUserID, postID)

	// Gated on a real state change, so a redelivered Undo for a reaction that is
	// already gone is not forwarded again. Never re-forwards a forward.
	if n, _ := res.RowsAffected(); n == 0 || forwarded || len(rawActivity) == 0 {
		return
	}
	go s.FanOutThreadReply(postID, unliker, rawActivity)
}

func (s *Service) handleInboundAnnounce(activityID, verifiedActor string, objectRaw json.RawMessage) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" || activityID == "" {
		return
	}
	postID, postAuthorID, ok := s.resolveFederatableTarget(verifiedActor, objectURL)
	if !ok {
		// Not one of our own posts. resolveFederatableTarget only ever
		// resolves against Agora-originated content, so a followed actor
		// boosting a post genuinely native to their own (or a third) instance
		// used to fall through to a silent no-op here (AGORA-265).
		s.handleInboundAnnounceOfRemotePost(activityID, verifiedActor, objectURL)
		return
	}
	remoteUserID, err := s.getOrCreateRemoteAPUser(verifiedActor, postAuthorID)
	if err != nil || remoteUserID == "" {
		return
	}

	var repostID string
	err = s.db.QueryRow(`
		INSERT INTO posts (author_id, visibility, repost_of_id, is_remote, remote_post_id, remote_instance)
		VALUES ($1, 'public', $2, true, $3, $4)
		ON CONFLICT (remote_post_id, remote_instance) WHERE is_remote = true AND remote_post_id != '' DO NOTHING
		RETURNING id
	`, remoteUserID, postID, activityID, domainFromURL(activityID)).Scan(&repostID)
	if err != nil {
		// ON CONFLICT DO NOTHING + RETURNING yields sql.ErrNoRows on
		// redelivery — expected, not an error.
		return
	}

	if s.notif != nil && postAuthorID != remoteUserID {
		s.notif.Create(postAuthorID, remoteUserID, "post_repost", postID, "")
	}
}

// handleInboundAnnounceOfRemotePost is handleInboundAnnounce's fallback
// (AGORA-265) for boosting content that didn't originate on Agora. Only
// proceeds if some local user actually follows the boosting actor — same
// audience gate ingestFollowedPost uses — since otherwise there's no local
// follower whose feed the resulting repost should appear in. Dereferences
// the boosted object signed as the instance (mirrors the relay path's
// fetchRemoteNoteSignedAsInstance, since there's no single local user this
// fetch is "on behalf of" the way a Like/reply's signerUserID is), ingests it
// as a remote post if not already known, then attaches a repost row to it
// attributed to the boosting actor's own remote-user stub — matching how the
// Agora-originated case above already renders a "Reposted" boost.
func (s *Service) handleInboundAnnounceOfRemotePost(activityID, verifiedActor, objectURL string) {
	var followerUserID string
	s.db.QueryRow(`SELECT follower_user_id FROM ap_following WHERE followed_actor_url = $1 AND accepted = true LIMIT 1`, verifiedActor).Scan(&followerUserID)
	if followerUserID == "" {
		return
	}
	if s.isInstanceBlocked(domainFromURL(objectURL)) {
		return
	}
	note, err := s.fetchRemoteNoteSignedAsInstance(objectURL)
	if err != nil || note == nil || note.ID == "" || note.AttributedTo == "" {
		return
	}
	if s.isInstanceBlocked(domainFromURL(note.AttributedTo)) {
		return
	}

	postID, ok := s.storeStandaloneRemoteNote(note)
	if !ok {
		return
	}

	remoteReposterID, err := s.getOrCreateRemoteAPUserAsInstance(verifiedActor)
	if err != nil || remoteReposterID == "" {
		return
	}
	s.db.Exec(`
		INSERT INTO posts (author_id, visibility, repost_of_id, is_remote, remote_post_id, remote_instance)
		VALUES ($1, 'public', $2, true, $3, $4)
		ON CONFLICT (remote_post_id, remote_instance) WHERE is_remote = true AND remote_post_id != '' DO NOTHING
	`, remoteReposterID, postID, activityID, domainFromURL(activityID))
}

// handleInboundUndoAnnounce withdraws a repost, with the same fan-out and the
// same signer/actor distinction as Undo(Like) above (AGORA-344). A repost count
// drifts apart across a limited thread for exactly the same reason a reaction
// count does.
func (s *Service) handleInboundUndoAnnounce(verifiedActor, activityActor string, objectRaw json.RawMessage, rawActivity []byte) {
	var objectURL string
	if err := json.Unmarshal(objectRaw, &objectURL); err != nil || objectURL == "" {
		return
	}
	postID := localPostIDFromURL(objectURL, s.cfg.InstanceDomain)
	if postID == "" {
		return
	}

	booster := activityActor
	if booster == "" {
		booster = verifiedActor
	}
	forwarded := booster != verifiedActor
	if forwarded && !s.isThreadOwnerForwarding(verifiedActor, objectURL) {
		return
	}

	remoteUserID := s.remoteUserIDForActor(booster)
	if remoteUserID == "" {
		return
	}
	res, err := s.db.Exec(`UPDATE posts SET deleted_at = NOW() WHERE author_id = $1 AND repost_of_id = $2 AND is_remote = true AND deleted_at IS NULL`,
		remoteUserID, postID)
	if err != nil {
		return
	}

	if n, _ := res.RowsAffected(); n == 0 || forwarded || len(rawActivity) == 0 {
		return
	}
	go s.FanOutThreadReply(postID, booster, rawActivity)
}

// usernameFromActorURL extracts the username from one of our own actor URLs
// (.../federation/users/{username}), rejecting anything that isn't ours.
func usernameFromActorURL(u, instanceDomain string) string {
	prefix := strings.TrimRight(instanceDomain, "/") + "/federation/users/"
	if !strings.HasPrefix(u, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(u, prefix)
	rest = strings.SplitN(rest, "/", 2)[0]
	rest = strings.SplitN(rest, "#", 2)[0]
	return rest
}

// pageSlugFromActorURL mirrors usernameFromActorURL for page actors
// (AGORA-115): (.../federation/pages/{slug}), rejecting anything that isn't ours.
func pageSlugFromActorURL(u, instanceDomain string) string {
	prefix := strings.TrimRight(instanceDomain, "/") + "/federation/pages/"
	if !strings.HasPrefix(u, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(u, prefix)
	rest = strings.SplitN(rest, "/", 2)[0]
	rest = strings.SplitN(rest, "#", 2)[0]
	return rest
}

// remoteActorProfile is what we need from a remote actor document, whether
// we're just resolving their inbox (Follow accept) or creating a full
// remote-user stub for them (inbound replies).
type remoteActorProfile struct {
	// AGORA-465: the ActivityStreams actor type ("Person", "Service", ...).
	Type              string
	// AGORA-466: the two sides of a Fediverse move. The new account lists the
	// old one in AlsoKnownAs, and the old one points at the new in MovedTo.
	AlsoKnownAs []string
	MovedTo     string
	Inbox             string
	PreferredUsername string
	Name              string
	Summary           string
	IconURL           string
	ImageURL          string
	// AGORA-253: collection URLs for a remote actor's follower/following/post
	// counts. Standard ActivityStreams fields Mastodon/Pleroma actors already
	// expose — never parsed before because nothing needed them until now.
	FollowersURL string
	FollowingURL string
	OutboxURL    string
	// AGORA-258: shortcode (":stl_blues:") -> image URL, parsed from the
	// actor's own "tag" array. nil/empty for an actor with no custom emoji.
	Emojis map[string]string
	// AGORA-306: the actor gates follows behind manual approval (a "locked"
	// account). Absent from most actor documents, in which case the zero
	// value is the correct reading: no gate.
	ManuallyApprovesFollowers bool
}

// signerUserIDForActorFetch picks which local user's key to sign an
// authorized-fetch actor GET with. Instances that enforce "authorized fetch"
// (Threads chief among them) blanket-404 unsigned actor GETs — which used to
// break verifying the HTTP Signature on every inbound activity they send us,
// including the Accept(Follow) that confirms an outbound follow, leaving it
// stuck "Requested" forever (AGORA-175). Prefers whichever local user has a
// pending (or past) follow of actorURL, since we already have a legitimate
// reason to query them; failing that, any local user with an existing
// keypair; failing that, any local user at all (getOrCreateUserKeyPair
// lazily generates one).
func (s *Service) signerUserIDForActorFetch(actorURL string) string {
	var userID string
	// AGORA-381: a friend first. A private Agora profile shows its avatar and
	// cover only to a fetch signed by one of its friends (writeActorObject), so
	// signing as anyone else brings back the redacted profile.
	s.db.QueryRow(`
		SELECT l.id FROM users r
		  JOIN friendships f ON f.status = 'accepted' AND (f.requester_id = r.id OR f.addressee_id = r.id)
		  JOIN users l ON l.id = CASE WHEN f.requester_id = r.id THEN f.addressee_id ELSE f.requester_id END
		 WHERE r.ap_actor_url = $1 AND r.is_remote = true AND l.is_remote = false
		 LIMIT 1
	`, actorURL).Scan(&userID)
	if userID == "" {
		s.db.QueryRow(`SELECT follower_user_id FROM ap_following WHERE followed_actor_url = $1 LIMIT 1`, actorURL).Scan(&userID)
	}
	if userID == "" {
		s.db.QueryRow(`SELECT id FROM users WHERE is_remote = false AND federation_private_key <> '' ORDER BY created_at LIMIT 1`).Scan(&userID)
	}
	if userID == "" {
		s.db.QueryRow(`SELECT id FROM users WHERE is_remote = false ORDER BY created_at LIMIT 1`).Scan(&userID)
	}
	return userID
}

// remoteActorKeyTTL bounds how long a cached actor public key (AGORA-354) is
// trusted before fetchActorPublicKeySigned falls back to a live fetch again,
// independent of whether verifyInboundSignature's own refresh-on-mismatch
// ever triggers for that actor.
const remoteActorKeyTTL = 24 * time.Hour

// fetchActorPublicKeySigned resolves an actor's HTTP-Signature public key,
// preferring a cached copy (remote_actor_keys, AGORA-354) over a live signed
// fetch. Before this cache existed, every inbound federated request paid for
// a live actor-document GET here — up to fedHTTPClient's 10s timeout — and
// any transient failure of that fetch (timeout, remote 5xx, DNS hiccup)
// failed signature verification outright, which the sender's delivery queue
// then recorded as a failed attempt and backed off on (see AGORA-353's
// exponential retry schedule). fromCache tells the caller whether this
// result came from the cache, so it knows whether a subsequent verification
// failure is worth one live re-fetch (the remote side may have rotated its
// key) rather than being a genuine forgery.
func (s *Service) fetchActorPublicKeySigned(keyID string) (key *rsa.PublicKey, fromCache bool, err error) {
	actorURL := strings.SplitN(keyID, "#", 2)[0]

	if pubPEM, fetchedAt, ok := s.cachedActorPublicKeyPEM(actorURL); ok && time.Since(fetchedAt) < remoteActorKeyTTL {
		if key, err := parseRSAPublicKeyPEM(pubPEM); err == nil {
			return key, true, nil
		}
		// Fall through and refetch live if the cached PEM is somehow unparseable.
	}

	key, err = s.fetchActorPublicKeyLive(keyID)
	return key, false, err
}

// cachedActorPublicKeyPEM looks up a previously-cached actor public key.
// Returns ok=false on a cache miss; the caller is responsible for checking
// fetchedAt against remoteActorKeyTTL since a stale-but-present row is still
// useful as the pre-refresh key in the refresh-on-mismatch path.
func (s *Service) cachedActorPublicKeyPEM(actorURL string) (pubPEM string, fetchedAt time.Time, ok bool) {
	err := s.db.QueryRow(`SELECT public_key_pem, fetched_at FROM remote_actor_keys WHERE actor_url = $1`, actorURL).
		Scan(&pubPEM, &fetchedAt)
	return pubPEM, fetchedAt, err == nil
}

func (s *Service) cacheActorPublicKeyPEM(actorURL, pubPEM string) {
	if _, err := s.db.Exec(`
		INSERT INTO remote_actor_keys (actor_url, public_key_pem, fetched_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (actor_url) DO UPDATE SET public_key_pem = $2, fetched_at = NOW()
	`, actorURL, pubPEM); err != nil {
		log.Printf("federation: failed to cache actor public key for %s: %v", actorURL, err)
	}
}

// fetchActorPublicKeyLive always dereferences the actor document over the
// network (never the cache) — the original behavior of this file's
// fetchActorPublicKeySigned before AGORA-354 added caching in front of it.
// Used both for a cache miss and for verifyInboundSignature's
// refresh-on-mismatch retry when a cached key fails to verify.
func (s *Service) fetchActorPublicKeyLive(keyID string) (*rsa.PublicKey, error) {
	actorURL := strings.SplitN(keyID, "#", 2)[0]

	userID := s.signerUserIDForActorFetch(actorURL)
	if userID == "" {
		return nil, fmt.Errorf("no local user available to sign actor fetch")
	}

	var username, pubPEM, privPEM string
	if err := s.db.QueryRow(`SELECT username, federation_public_key, federation_private_key FROM users WHERE id = $1`, userID).
		Scan(&username, &pubPEM, &privPEM); err != nil {
		return nil, err
	}
	_, _, privKey, err := s.getOrCreateUserKeyPair(userID, pubPEM, privPEM)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, actorURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/activity+json")
	if err := signRequest(req, s.actorKeyID(username), privKey, []byte{}); err != nil {
		return nil, err
	}
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("actor fetch returned %d", resp.StatusCode)
	}

	var actor struct {
		PublicKey struct {
			PublicKeyPem string `json:"publicKeyPem"`
		} `json:"publicKey"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&actor); err != nil {
		return nil, err
	}
	if actor.PublicKey.PublicKeyPem == "" {
		return nil, fmt.Errorf("actor has no publicKeyPem")
	}
	key, err := parseRSAPublicKeyPEM(actor.PublicKey.PublicKeyPem)
	if err != nil {
		return nil, err
	}
	s.cacheActorPublicKeyPEM(actorURL, actor.PublicKey.PublicKeyPem)
	return key, nil
}

// fetchActorProfileSigned dereferences a remote actor URL (via the SSRF-safe
// fedHTTPClient), signed as userID's own actor — needed for instances
// (Threads chief among them) that enforce "authorized fetch", requiring a
// valid HTTP Signature on every actor GET, not just inbound activity
// deliveries, and returning a blanket 404 to anonymous requests otherwise.
// Generates a keypair for userID first if they don't have one yet (mirrors
// deliverAPActivity's own lazy key handling for outbound POSTs).
func (s *Service) fetchActorProfileSigned(userID, actorURL string) (*remoteActorProfile, error) {
	if !strings.HasPrefix(actorURL, "https://") {
		return nil, fmt.Errorf("actor url must be https")
	}

	var username, pubPEM, privPEM string
	if err := s.db.QueryRow(`SELECT username, federation_public_key, federation_private_key FROM users WHERE id = $1`, userID).
		Scan(&username, &pubPEM, &privPEM); err != nil {
		return nil, err
	}
	_, _, privKey, err := s.getOrCreateUserKeyPair(userID, pubPEM, privPEM)
	if err != nil {
		return nil, err
	}

	return signedActorProfileFetch(actorURL, s.actorKeyID(username), privKey)
}

// fetchActorProfileSignedAsPage mirrors fetchActorProfileSigned but signs as
// a Page actor's own key instead of a user's — needed by
// handleInboundFollowPage, which has no local user in context to sign as.
func (s *Service) fetchActorProfileSignedAsPage(pageID, actorURL string) (*remoteActorProfile, error) {
	if !strings.HasPrefix(actorURL, "https://") {
		return nil, fmt.Errorf("actor url must be https")
	}

	var slug, pubPEM, privPEM string
	if err := s.db.QueryRow(`SELECT slug, federation_public_key, federation_private_key FROM pages WHERE id = $1`, pageID).
		Scan(&slug, &pubPEM, &privPEM); err != nil {
		return nil, err
	}
	_, _, privKey, err := s.getOrCreatePageKeyPair(pageID, pubPEM, privPEM)
	if err != nil {
		return nil, err
	}

	return signedActorProfileFetch(actorURL, s.pageActorKeyID(slug), privKey)
}

// fetchActorProfileSignedAsInstance mirrors fetchActorProfileSigned but signs
// as the instance actor (AGORA-219/220) rather than any user or page — used
// to resolve a relay's own actor document (to get its inbox URL) when
// subscribing, since a relay Follow has no local user in context to sign as.
func (s *Service) fetchActorProfileSignedAsInstance(actorURL string) (*remoteActorProfile, error) {
	if !strings.HasPrefix(actorURL, "https://") {
		return nil, fmt.Errorf("actor url must be https")
	}
	_, _, privKey, err := s.getOrCreateInstanceKeyPair()
	if err != nil {
		return nil, err
	}
	return signedActorProfileFetch(actorURL, s.instanceActorKeyID(), privKey)
}

// signedActorProfileFetch is the key-agnostic signing+fetch body shared by
// fetchActorProfileSigned and fetchActorProfileSignedAsPage. An empty-body
// GET still needs a Digest header for our own signedHeaderList to be
// self-consistent; SHA-256 of the empty string is the standard value
// fediverse verifiers expect here.
func signedActorProfileFetch(actorURL, keyID string, privKey *rsa.PrivateKey) (*remoteActorProfile, error) {
	req, err := http.NewRequest(http.MethodGet, actorURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/activity+json")
	if err := signRequest(req, keyID, privKey, []byte{}); err != nil {
		return nil, err
	}
	return doActorProfileFetch(req)
}

func doActorProfileFetch(req *http.Request) (*remoteActorProfile, error) {
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("actor fetch returned %d", resp.StatusCode)
	}
	var actor struct {
		Type string `json:"type"`
		// AGORA-466: a single URL or a list, since the spec allows either.
		AlsoKnownAs apURLList `json:"alsoKnownAs"`
		MovedTo     string    `json:"movedTo"`
		Inbox       string    `json:"inbox"`
		PreferredUsername string `json:"preferredUsername"`
		Name              string `json:"name"`
		Summary           string `json:"summary"`
		// AGORA-308: icon/image are typed as ActivityStreams Image|Link, and
		// the spec allows either a single object or an array of them (some
		// remote implementations, including Threads, send an array). Decoding
		// straight into a single-object struct meant a type mismatch on this
		// one field aborted the whole actor decode via the err check below,
		// discarding an otherwise-valid profile. apImageField tolerates both
		// shapes plus a bare string URL.
		Icon  apImageField `json:"icon"`
		Image apImageField `json:"image"`
		// AGORA-253: followers/following/outbox are plain collection URLs on
		// the actor object itself (not nested), per standard ActivityStreams.
		Followers string `json:"followers"`
		Following string `json:"following"`
		Outbox    string `json:"outbox"`
		// AGORA-258: custom emoji shortcodes referenced in Name/Summary (e.g.
		// "Koree A. Smith :stl_blues:") resolve to an image only via this
		// separate tag array — the shortcode text alone is meaningless.
		Tag []apTagEntry `json:"tag"`
		// AGORA-306: a plain top-level boolean on the actor object, same shape
		// as followers/following/outbox above. Mastodon, Pleroma and Misskey
		// all publish it; an actor that omits it decodes to false, which is
		// the right default (an unlocked account).
		ManuallyApprovesFollowers bool `json:"manuallyApprovesFollowers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&actor); err != nil {
		return nil, err
	}
	if actor.Inbox == "" {
		return nil, fmt.Errorf("actor has no inbox")
	}
	return &remoteActorProfile{
		Type:              actor.Type,
		AlsoKnownAs:       actor.AlsoKnownAs,
		MovedTo:           actor.MovedTo,
		Inbox:             actor.Inbox,
		PreferredUsername: actor.PreferredUsername,
		Name:              actor.Name,
		Summary:           actor.Summary,
		IconURL:           actor.Icon.URL,
		ImageURL:          actor.Image.URL,
		FollowersURL:      actor.Followers,
		FollowingURL:      actor.Following,
		OutboxURL:         actor.Outbox,
		Emojis:            emojisFromAPTags(actor.Tag),

		ManuallyApprovesFollowers: actor.ManuallyApprovesFollowers,
	}, nil
}

// fetchCollectionTotal dereferences an ActivityStreams (Ordered)Collection
// URL — a remote actor's followers/following/outbox — and returns its
// totalItems, signed the same way an actor-document fetch is (AGORA-253):
// an instance that enforces "authorized fetch" for actor docs plausibly
// does the same for these. Best-effort: any failure (network, non-200,
// missing field, an instance that simply doesn't expose the count) just
// reports "unknown" rather than erroring the whole stats fetch.
func (s *Service) fetchCollectionTotal(userID, collectionURL string) (int, bool) {
	if collectionURL == "" || !strings.HasPrefix(collectionURL, "https://") {
		return 0, false
	}
	var username, pubPEM, privPEM string
	if err := s.db.QueryRow(`SELECT username, federation_public_key, federation_private_key FROM users WHERE id = $1`, userID).
		Scan(&username, &pubPEM, &privPEM); err != nil {
		return 0, false
	}
	_, _, privKey, err := s.getOrCreateUserKeyPair(userID, pubPEM, privPEM)
	if err != nil {
		return 0, false
	}

	req, err := http.NewRequest(http.MethodGet, collectionURL, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Accept", "application/activity+json")
	if err := signRequest(req, s.actorKeyID(username), privKey, []byte{}); err != nil {
		return 0, false
	}
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	var col struct {
		TotalItems *int `json:"totalItems"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&col); err != nil || col.TotalItems == nil {
		return 0, false
	}
	return *col.TotalItems, true
}

// GetRemoteActorStats fetches a fediverse account's live follower/following/
// post counts and bio (AGORA-253) — Agora only ever tracks its own follow
// relationship with a remote account, never their full social graph, so
// there's no local table these could come from; this is always a live
// fetch, for GetProfile's benefit. Each collection fetch is independently
// best-effort (an instance hiding its followers list, say, just leaves that
// one count unknown rather than failing the whole profile view).
//
// AGORA-306: also returns the actor's locked flag. It rides along here rather
// than in a method of its own precisely because this call already dereferences
// the actor document on every remote profile view — a separate accessor would
// double the fetches to read a field the response already contains.
// remoteActorStatsTTL bounds how long cached remote actor stats
// (remote_actor_stats, AGORA-355) are served without a refresh.
const remoteActorStatsTTL = 30 * time.Minute

func (s *Service) GetRemoteActorStats(actorURL string) (followers, following, posts int, bio string, locked, ok bool) {
	if followers, following, posts, bio, locked, fetchedAt, hit := s.cachedRemoteActorStats(actorURL); hit {
		if time.Since(fetchedAt) >= remoteActorStatsTTL {
			// Stale: still serve it immediately (better than blocking the
			// request on a live fetch) and refresh in the background so the
			// next viewer gets current numbers.
			go s.fetchAndCacheRemoteActorStats(actorURL)
		}
		return followers, following, posts, bio, locked, true
	}
	// Cache miss (an actor nobody here has viewed before) — nothing to show
	// yet, so this one has to be a live fetch. Rare in steady state; every
	// later view of this same actor is served from cache.
	return s.fetchAndCacheRemoteActorStats(actorURL)
}

// fetchAndCacheRemoteActorStats does the live network fetch GetRemoteActorStats
// used to do unconditionally on every call (AGORA-355) — now only reached on
// a cache miss or background refresh. The three collection-total fetches run
// concurrently rather than sequentially, cutting the worst case (each up to
// fedHTTPClient's 10s timeout) from ~30s to ~10s.
func (s *Service) fetchAndCacheRemoteActorStats(actorURL string) (followers, following, posts int, bio string, locked, ok bool) {
	signerID := s.signerUserIDForActorFetch(actorURL)
	if signerID == "" {
		return 0, 0, 0, "", false, false
	}
	profile, err := s.fetchActorProfileSigned(signerID, actorURL)
	if err != nil {
		return 0, 0, 0, "", false, false
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); followers, _ = s.fetchCollectionTotal(signerID, profile.FollowersURL) }()
	go func() { defer wg.Done(); following, _ = s.fetchCollectionTotal(signerID, profile.FollowingURL) }()
	go func() { defer wg.Done(); posts, _ = s.fetchCollectionTotal(signerID, profile.OutboxURL) }()
	wg.Wait()

	bio = HTMLToPlainText(profile.Summary)
	locked = profile.ManuallyApprovesFollowers
	s.cacheRemoteActorStats(actorURL, followers, following, posts, bio, locked)
	return followers, following, posts, bio, locked, true
}

func (s *Service) cachedRemoteActorStats(actorKey string) (followers, following, posts int, bio string, locked bool, fetchedAt time.Time, ok bool) {
	err := s.db.QueryRow(`
		SELECT followers, following, posts, bio, locked, fetched_at FROM remote_actor_stats WHERE actor_key = $1
	`, actorKey).Scan(&followers, &following, &posts, &bio, &locked, &fetchedAt)
	return followers, following, posts, bio, locked, fetchedAt, err == nil
}

func (s *Service) cacheRemoteActorStats(actorKey string, followers, following, posts int, bio string, locked bool) {
	if _, err := s.db.Exec(`
		INSERT INTO remote_actor_stats (actor_key, followers, following, posts, bio, locked, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (actor_key) DO UPDATE
		  SET followers = $2, following = $3, posts = $4, bio = $5, locked = $6, fetched_at = NOW()
	`, actorKey, followers, following, posts, bio, locked); err != nil {
		log.Printf("federation: failed to cache remote actor stats for %s: %v", actorKey, err)
	}
}

// resolveActorURLViaWebFinger is the client-side counterpart of the WebFinger
// HTTP handler above (AGORA-146) — that one answers WebFinger queries about
// our own local actors; this one queries a REMOTE instance's WebFinger
// endpoint to turn "user@instance.tld" into that user's actor URL, the first
// hop of resolving a typed-in fediverse handle (the second hop is
// fetchActorProfileSigned, above).
func resolveActorURLViaWebFinger(handle, domain string) (string, error) {
	if !isValidInstanceHost(domain) {
		return "", fmt.Errorf("invalid instance host")
	}
	resource := url.QueryEscape("acct:" + handle + "@" + domain)
	req, err := http.NewRequest(http.MethodGet, "https://"+domain+"/.well-known/webfinger?resource="+resource, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/jrd+json, application/json")
	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("webfinger returned %d", resp.StatusCode)
	}
	var jrd struct {
		Links []struct {
			Rel  string `json:"rel"`
			Type string `json:"type"`
			Href string `json:"href"`
		} `json:"links"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jrd); err != nil {
		return "", err
	}
	for _, l := range jrd.Links {
		if l.Rel == "self" && (l.Type == "application/activity+json" || l.Type == "application/ld+json") && l.Href != "" {
			return l.Href, nil
		}
	}
	return "", fmt.Errorf("no self link found for %s@%s", handle, domain)
}

// fediverseMentionRe (AGORA-163) — kept in sync with the identical pattern in
// internal/feed/feed.go, which only needs to know a match is fediverse-shaped
// (to avoid also treating it as a local mention); this package does the
// actual resolution.
var fediverseMentionRe = regexp.MustCompile(`@([a-zA-Z0-9_.-]+)@([a-zA-Z0-9-]+\.[a-zA-Z0-9.-]+)`)

// maxResolvedMentionsPerPost bounds worst-case latency/abuse surface — each
// resolution is a live WebFinger + signed actor fetch, so an unbounded count
// of mentions in one post could otherwise chain into many sequential
// outbound requests from a single goroutine.
const maxResolvedMentionsPerPost = 5

// resolveFediverseMentions parses @handle@instance.tld mentions out of post
// content and resolves each to an actor URL + inbox, for building the Note's
// "tag" array and directly addressing them in "to" — the mechanism that
// actually makes a mention trigger a notification on the remote side, the
// same way DeliverReply already explicitly addresses "to" at a reply target.
// An unresolvable handle (blocked instance, WebFinger failure, actor fetch
// failure) is silently skipped — the mention still appears as plain text in
// the post, just without the outbound effect, not a hard error.
func (s *Service) resolveFediverseMentions(userID, content string) (tags []map[string]any, actorURLs, inboxURLs []string) {
	matches := fediverseMentionRe.FindAllStringSubmatch(content, -1)
	seen := map[string]bool{}
	for _, m := range matches {
		if len(tags) >= maxResolvedMentionsPerPost {
			break
		}
		handle, domain := m[1], m[2]
		key := strings.ToLower(handle + "@" + domain)
		if seen[key] {
			continue
		}
		seen[key] = true

		if s.isInstanceBlocked(domain) {
			log.Printf("federation: mention %s skipped — instance blocked", key)
			continue
		}

		actorURL, err := resolveActorURLViaWebFinger(handle, domain)
		if err != nil {
			log.Printf("federation: mention %s webfinger resolution failed: %v", key, err)
			continue
		}
		profile, err := s.fetchActorProfileSigned(userID, actorURL)
		if err != nil {
			log.Printf("federation: mention %s actor fetch failed: %v", key, err)
			continue
		}
		if profile.Inbox == "" {
			log.Printf("federation: mention %s actor has no inbox", key)
			continue
		}

		tags = append(tags, map[string]any{
			"type": "Mention",
			"href": actorURL,
			"name": "@" + handle + "@" + domain,
		})
		actorURLs = append(actorURLs, actorURL)
		inboxURLs = append(inboxURLs, profile.Inbox)
	}
	return tags, actorURLs, inboxURLs
}

// ── Search / resolve a fediverse handle (AGORA-146) ───────────────────────────

// APLookup resolves a typed-in fediverse handle (user@instance.tld) or a
// direct profile URL to a preview card — the "search" AGORA-146 actually
// needs, since ActivityPub has no fediverse-wide search API. Authed-only
// (registered via RegisterAuthedRoutes), matching LookupUser's rationale.
func (s *Service) APLookup(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	raw := strings.TrimSpace(r.URL.Query().Get("handle"))
	if raw == "" {
		writeError(w, 400, "handle required")
		return
	}
	raw = strings.TrimPrefix(raw, "@")

	var actorURL string
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		actorURL = raw
	} else {
		parts := strings.SplitN(raw, "@", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			writeError(w, 400, "expected user@instance.tld or a profile URL")
			return
		}
		var err error
		actorURL, err = resolveActorURLViaWebFinger(parts[0], parts[1])
		if err != nil {
			writeError(w, 404, "could not resolve handle")
			return
		}
	}

	domain := domainFromURL(actorURL)
	if s.isInstanceBlocked(domain) {
		writeError(w, 404, "instance is blocked")
		return
	}

	// Signed: Threads and any Mastodon instance running with
	// AUTHORIZED_FETCH require a valid HTTP Signature on every actor GET,
	// not just inbound activity deliveries, and return a blanket 404
	// otherwise — an anonymous fetchActorProfile would fail here even for a
	// perfectly valid handle.
	profile, err := s.fetchActorProfileSigned(userID, actorURL)
	if err != nil {
		log.Printf("federation: actor fetch for %s failed: %v", actorURL, err)
		writeError(w, 404, "could not resolve actor")
		return
	}

	writeJSON(w, 200, map[string]any{
		"actor_url":          actorURL,
		"preferred_username": profile.PreferredUsername,
		"name":               profile.Name,
		"summary":            HTMLToPlainText(profile.Summary),
		"icon_url":           profile.IconURL,
		"instance":           domain,
	})
}

// ── Outbound Follow / Unfollow of a remote fediverse account (AGORA-146) ──────

// FollowFediverseAccount sends a Follow from the caller's own actor to a
// remote actor resolved via APLookup. The inbox is always re-derived
// server-side (fetchActorProfile) rather than trusting a client-supplied
// value, since a spoofed inbox URL would redirect delivery (and thus the
// remote server's confirmation) wherever an attacker wants.
func (s *Service) FollowFediverseAccount(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	var req struct {
		ActorURL string `json:"actor_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorURL == "" {
		writeError(w, 400, "actor_url required")
		return
	}
	accepted, ferr := s.followActor(userID, req.ActorURL, false)
	if ferr != nil {
		writeError(w, ferr.status, ferr.msg)
		return
	}
	// AGORA-307: don't make the requester wait out the queue ticker (up to
	// 20s) before the Follow even leaves this instance.
	go s.drainAPQueue()

	if accepted {
		writeJSON(w, 201, map[string]any{"message": "following", "accepted": true})
		return
	}
	writeJSON(w, 201, map[string]any{"message": "follow requested", "accepted": false})
}

// followError is why followActor could not follow, with the status the HTTP
// handler answers with.
type followError struct {
	status int
	msg    string
}

// followActor follows a remote account for a local member: it checks the
// account is reachable and allowed, records the follow, caches the account and
// queues the Follow for delivery. It reports whether the follow already stands
// (an account that does not gate follows behind approval), as opposed to
// waiting on the account's Accept. notify turns on the member's per-account
// notifications for it. The caller decides when to drain the delivery queue,
// since an import follows hundreds of accounts and should not do it for each.
//
// Shared by following one account from the app and by a follow-list import
// (AGORA-467), so the two cannot drift apart.
func (s *Service) followActor(userID, actorURL string, notify bool) (accepted bool, ferr *followError) {
	if !strings.HasPrefix(actorURL, "https://") {
		return false, &followError{400, "actor_url must be https"}
	}

	domain := domainFromURL(actorURL)
	if s.isInstanceBlocked(domain) {
		return false, &followError{403, "instance is blocked"}
	}

	profile, err := s.fetchActorProfileSigned(userID, actorURL)
	if err != nil || profile.Inbox == "" {
		log.Printf("federation: actor fetch for %s failed: %v", actorURL, err)
		return false, &followError{404, "could not resolve actor"}
	}

	var username string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username)
	if username == "" {
		return false, &followError{404, "user not found"}
	}

	accepted, err = s.recordOutboundFollow(userID, actorURL, profile.Inbox, profile.ManuallyApprovesFollowers)
	if err != nil {
		return false, &followError{500, "could not follow"}
	}
	if notify {
		s.db.Exec(`UPDATE ap_following SET notify = true WHERE follower_user_id = $1 AND followed_actor_url = $2`, userID, actorURL)
	}

	// Eagerly create the local stub for this remote actor now, using the
	// profile we already fetched above — otherwise it wouldn't exist until
	// their first post arrives, leaving the fediverse_account custom-feed
	// filter picker with nothing to offer for an account that's followed
	// but hasn't posted anything new since.
	s.upsertRemoteAPUser(actorURL, profile)

	actor := s.actorURL(username)
	s.enqueueAPDelivery(userID, profile.Inbox, map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + fmt.Sprintf("/follows/%d", time.Now().UnixNano()),
		"type":     "Follow",
		"actor":    actor,
		"object":   actorURL,
	})
	return accepted, nil
}

// recordOutboundFollow writes the ap_following row for a Follow we're about to
// send and reports whether it stands as accepted.
//
// An account that doesn't gate follows behind manual approval is followed the
// moment we ask, so it's recorded as accepted now rather than waiting on the
// remote's Accept. Leaving it pending made the follow hostage to that one
// activity arriving and matching: a lost or unmatched Accept kept the button
// on "Requested" and, since accepted also gates ingestion, dropped every post
// they sent. A locked account still waits for its Accept.
//
// The ON CONFLICT arm never demotes an accepted follow, but does promote a
// stuck pending one, so following again repairs a row left behind before this
// check existed or before the account unlocked itself.
func (s *Service) recordOutboundFollow(userID, actorURL, inboxURL string, locked bool) (bool, error) {
	var accepted bool
	err := s.db.QueryRow(`
		INSERT INTO ap_following (follower_user_id, followed_actor_url, followed_inbox_url, accepted)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (follower_user_id, followed_actor_url) DO UPDATE
		  SET followed_inbox_url = $3, accepted = ap_following.accepted OR EXCLUDED.accepted
		RETURNING accepted
	`, userID, actorURL, inboxURL, !locked).Scan(&accepted)
	return accepted, err
}

// UnfollowFediverseAccount deletes the local follow record and sends an
// outbound Undo(Follow) so the remote server actually stops delivering.
func (s *Service) UnfollowFediverseAccount(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	id := chi.URLParam(r, "id")

	var actorURL, inboxURL string
	if err := s.db.QueryRow(`
		SELECT followed_actor_url, followed_inbox_url FROM ap_following WHERE id = $1 AND follower_user_id = $2
	`, id, userID).Scan(&actorURL, &inboxURL); err != nil {
		writeError(w, 404, "not found")
		return
	}
	s.db.Exec(`DELETE FROM ap_following WHERE id = $1 AND follower_user_id = $2`, id, userID)

	var username string
	s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username)
	if username != "" && inboxURL != "" {
		actor := s.actorURL(username)
		undo := map[string]any{
			"@context": "https://www.w3.org/ns/activitystreams",
			"id":       actor + fmt.Sprintf("/undos/%d", time.Now().UnixNano()),
			"type":     "Undo",
			"actor":    actor,
			"object": map[string]any{
				"type":   "Follow",
				"actor":  actor,
				"object": actorURL,
			},
		}
		s.enqueueAPDelivery(userID, inboxURL, undo)
	}

	writeJSON(w, 200, map[string]string{"message": "unfollowed"})
}

// ToggleFollowNotify flips whether the caller gets fediverse_post
// notifications for a specific followed account's posts (AGORA-166) —
// independent of the global fediverse_notifications_enabled setting, which
// stays the all-accounts kill switch checked alongside this one.
func (s *Service) ToggleFollowNotify(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	id := chi.URLParam(r, "id")
	var req struct {
		Notify bool `json:"notify"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid body")
		return
	}
	res, err := s.db.Exec(`UPDATE ap_following SET notify = $1 WHERE id = $2 AND follower_user_id = $3`, req.Notify, id, userID)
	if err != nil {
		writeError(w, 500, "could not update")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"notify": req.Notify})
}

// ToggleShowInFeed flips whether a specific followed fediverse account's
// posts (already ingested into the local posts table by ingestFollowedPost)
// surface in the caller's main feed (AGORA-182) — off by default, same
// per-follow/opt-in shape as ToggleFollowNotify, so a user controls noise
// account-by-account instead of an all-or-nothing global toggle.
func (s *Service) ToggleShowInFeed(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	id := chi.URLParam(r, "id")
	var req struct {
		ShowInFeed bool `json:"show_in_feed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid body")
		return
	}
	res, err := s.db.Exec(`UPDATE ap_following SET show_in_feed = $1 WHERE id = $2 AND follower_user_id = $3`, req.ShowInFeed, id, userID)
	if err != nil {
		writeError(w, 500, "could not update")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"show_in_feed": req.ShowInFeed})
}

// ListFollowing returns the caller's fediverse follows, joined with the
// cached remote-actor profile (populated by getOrCreateRemoteAPUser the
// first time that actor's posts are ingested) for display and for the
// FeedBuilderModal's fediverse_account picker.
func (s *Service) ListFollowing(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())
	rows, err := s.db.Query(`
		SELECT af.id, af.followed_actor_url, af.accepted, af.notify, af.show_in_feed, af.created_at,
		       COALESCE(u.id::text, ''), COALESCE(u.username, ''), COALESCE(u.display_name, ''),
		       COALESCE(u.avatar_url, ''), COALESCE(u.remote_instance, ''),
		       EXISTS(
		         SELECT 1 FROM ap_followers apf
		         WHERE apf.followed_user_id = $1 AND apf.follower_actor_url = af.followed_actor_url
		       ),
		       COALESCE(u.emojis::text, '{}'),
		       COALESCE(u.manually_approves_followers, false)
		FROM ap_following af
		LEFT JOIN users u ON u.ap_actor_url = af.followed_actor_url
		WHERE af.follower_user_id = $1
		ORDER BY af.created_at DESC
	`, userID)
	if err != nil {
		writeError(w, 500, "db error")
		return
	}
	defer rows.Close()

	type followingEntry struct {
		ID          string `json:"id"`
		ActorURL    string `json:"actor_url"`
		Accepted    bool   `json:"accepted"`
		Notify      bool   `json:"notify"`
		ShowInFeed  bool   `json:"show_in_feed"`
		CreatedAt   string `json:"created_at"`
		UserID      string `json:"user_id,omitempty"`
		Username    string `json:"username,omitempty"`
		DisplayName string `json:"display_name,omitempty"`
		AvatarURL   string `json:"avatar_url,omitempty"`
		Instance    string `json:"instance,omitempty"`
		// AGORA-249: whether this account follows the caller back — a plain
		// local lookup here (unlike the AT Proto side), since an inbound
		// ActivityPub Follow is delivered straight to our own inbox and
		// already lives in ap_followers.
		FollowsBack bool            `json:"follows_back"`
		Emojis      json.RawMessage `json:"emojis,omitempty"`
		// AGORA-306: the account gates follows behind manual approval, which
		// is why an entry can sit un-Accepted indefinitely. COALESCEd because
		// the users join is a LEFT JOIN — a follow whose stub hasn't been
		// created yet has no row to read the flag from, and "unknown" reads
		// as "not locked" rather than showing a lock we can't stand behind.
		ManuallyApprovesFollowers bool `json:"manually_approves_followers"`
	}
	var list []followingEntry
	for rows.Next() {
		var f followingEntry
		var createdAt time.Time
		var emojis string
		if err := rows.Scan(&f.ID, &f.ActorURL, &f.Accepted, &f.Notify, &f.ShowInFeed, &createdAt,
			&f.UserID, &f.Username, &f.DisplayName, &f.AvatarURL, &f.Instance, &f.FollowsBack, &emojis,
			&f.ManuallyApprovesFollowers); err != nil {
			continue
		}
		f.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		f.Emojis = json.RawMessage(emojis)
		list = append(list, f)
	}

	// Backfill: a follow accepted before the stub-eager-creation fix (or one
	// whose stub creation failed at follow time) has no matching users row
	// yet, which would otherwise leave it permanently missing from the
	// fediverse_account custom-feed filter picker. Self-healing — this only
	// does real work once per such entry, since upsertRemoteAPUser caches.
	for i := range list {
		if !list[i].Accepted || list[i].UserID != "" {
			continue
		}
		uid, err := s.getOrCreateRemoteAPUser(list[i].ActorURL, userID)
		if err != nil || uid == "" {
			continue
		}
		list[i].UserID = uid
		var emojis string
		s.db.QueryRow(`SELECT username, display_name, avatar_url, remote_instance, COALESCE(emojis::text,'{}'), manually_approves_followers FROM users WHERE id = $1`, uid).
			Scan(&list[i].Username, &list[i].DisplayName, &list[i].AvatarURL, &list[i].Instance, &emojis, &list[i].ManuallyApprovesFollowers)
		list[i].Emojis = json.RawMessage(emojis)
	}

	if list == nil {
		list = []followingEntry{}
	}
	writeJSON(w, 200, map[string]any{"following": list})
}

// ListFollowers returns the caller's own inbound fediverse followers
// (AGORA-348) — self-scoped only, unlike the public
// /federation/users/{handle}/followers collection, which deliberately
// exposes nothing but a count (see Followers above) and stays that way.
func (s *Service) ListFollowers(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromCtx(r.Context())

	rows, err := s.db.Query(`
		SELECT apf.follower_actor_url, apf.created_at,
		       COALESCE(u.id::text, ''), COALESCE(u.username, ''), COALESCE(u.display_name, ''),
		       COALESCE(u.avatar_url, ''), COALESCE(u.remote_instance, ''), COALESCE(u.emojis::text, '{}'),
		       EXISTS(
		         SELECT 1 FROM ap_following af
		         WHERE af.follower_user_id = $1 AND af.followed_actor_url = apf.follower_actor_url
		       )
		FROM ap_followers apf
		LEFT JOIN users u ON u.ap_actor_url = apf.follower_actor_url
		WHERE apf.followed_user_id = $1
		ORDER BY apf.created_at DESC
	`, userID)
	if err != nil {
		writeError(w, 500, "db error")
		return
	}
	defer rows.Close()

	type followerEntry struct {
		ActorURL    string          `json:"actor_url"`
		CreatedAt   string          `json:"created_at"`
		UserID      string          `json:"user_id,omitempty"`
		Username    string          `json:"username,omitempty"`
		DisplayName string          `json:"display_name,omitempty"`
		AvatarURL   string          `json:"avatar_url,omitempty"`
		Instance    string          `json:"instance,omitempty"`
		Emojis      json.RawMessage `json:"emojis,omitempty"`
		// The inverse of ListFollowing's FollowsBack — whether the caller
		// already follows this follower back.
		FollowingBack bool `json:"following_back"`
	}
	var list []followerEntry
	for rows.Next() {
		var f followerEntry
		var createdAt time.Time
		var emojis string
		if err := rows.Scan(&f.ActorURL, &createdAt, &f.UserID, &f.Username, &f.DisplayName,
			&f.AvatarURL, &f.Instance, &emojis, &f.FollowingBack); err != nil {
			continue
		}
		f.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		f.Emojis = json.RawMessage(emojis)
		list = append(list, f)
	}

	// Backfill an unresolved stub the same way ListFollowing's own backfill
	// loop does above — a follower can arrive before anything else about them
	// is known locally (recordAPFollower only ever writes the actor/inbox
	// URLs), which would otherwise leave them permanently missing here.
	for i := range list {
		if list[i].UserID != "" {
			continue
		}
		uid, err := s.getOrCreateRemoteAPUser(list[i].ActorURL, userID)
		if err != nil || uid == "" {
			continue // an unresolvable follower is omitted, not returned bare
		}
		list[i].UserID = uid
		var emojis string
		s.db.QueryRow(`SELECT username, display_name, avatar_url, remote_instance, COALESCE(emojis::text,'{}') FROM users WHERE id = $1`, uid).
			Scan(&list[i].Username, &list[i].DisplayName, &list[i].AvatarURL, &list[i].Instance, &emojis)
		list[i].Emojis = json.RawMessage(emojis)
	}

	// Exclude anyone already tracked as a friend or a pending friend request
	// in either direction — a friend request from a remote Agora user arrives
	// as a marked Follow and writes an ap_followers row (recordAPFollower,
	// unconditional) before the friend-request branch runs, so without this a
	// friend or pending requester would double up in both this list and
	// Friends/Requests.
	connected := map[string]bool{}
	if crows, err := s.db.Query(`
		SELECT requester_id, addressee_id FROM friendships
		WHERE status IN ('pending','accepted') AND (requester_id = $1 OR addressee_id = $1)
	`, userID); err == nil {
		for crows.Next() {
			var reqID, addrID string
			if crows.Scan(&reqID, &addrID) == nil {
				if reqID == userID {
					connected[addrID] = true
				} else {
					connected[reqID] = true
				}
			}
		}
		crows.Close()
	}

	out := list[:0]
	for _, f := range list {
		if f.UserID == "" || connected[f.UserID] {
			continue
		}
		out = append(out, f)
	}
	if out == nil {
		out = []followerEntry{}
	}
	writeJSON(w, 200, map[string]any{"followers": out})
}

// ── Outbound: broadcast public posts to followers ─────────────────────────────

// BroadcastPublicPost is called after a new post is created. It re-checks
// eligibility itself (defense in depth — never trusts the caller) and enqueues
// a signed Create activity for each of the author's ActivityPub followers.
func (s *Service) BroadcastPublicPost(userID, postID string) {
	if !s.activityPubEnabled() {
		log.Printf("federation: BroadcastPublicPost %s skipped — ActivityPub disabled instance-wide", postID)
		return
	}

	var username, visibility, content, contentWarning string
	var profilePrivate, apEnabled, pollMultiple, federateAP, externalOnly bool
	var createdAt time.Time
	var repostOfID *string
	var pollExpiresAt *time.Time
	err := s.db.QueryRow(`
		SELECT u.username, u.profile_private, u.activitypub_enabled, p.visibility, p.content, p.content_warning, p.created_at, p.repost_of_id, p.poll_multiple_choice, p.poll_expires_at, p.federate_ap, p.external_only
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.author_id = $2 AND p.deleted_at IS NULL
	`, postID, userID).Scan(&username, &profilePrivate, &apEnabled, &visibility, &content, &contentWarning, &createdAt, &repostOfID, &pollMultiple, &pollExpiresAt, &federateAP, &externalOnly)
	// AGORA-370: federateAP is this post's own choice of whether to send it to
	// the Fediverse at all — re-checked here, not just at the CreatePost call
	// site, for the same defense-in-depth reason every other flag here is.
	//
	// AGORA-371: an external_only post is stored visibility = 'private' (so
	// every Agora-facing surface hides it) but is addressed to the outside
	// exactly like a public post — externalOnly widens the gate below to let
	// it through despite that stored visibility.
	if err != nil || (visibility != "public" && !externalOnly) || profilePrivate || !apEnabled || !federateAP {
		log.Printf("federation: BroadcastPublicPost %s skipped — err=%v visibility=%q externalOnly=%v profilePrivate=%v apEnabled=%v federateAP=%v", postID, err, visibility, externalOnly, profilePrivate, apEnabled, federateAP)
		return
	}

	// AGORA-277: a poll's options were previously never queried at all here,
	// so BroadcastPublicPost always emitted a plain Note — the poll
	// federated as inert commentary text with no way to vote on it.
	var poll *outboundPoll
	if rows, err := s.db.Query(`SELECT text FROM poll_options WHERE post_id = $1 ORDER BY position ASC`, postID); err == nil {
		var options []string
		for rows.Next() {
			var text string
			if rows.Scan(&text) == nil {
				options = append(options, text)
			}
		}
		rows.Close()
		if len(options) > 0 {
			poll = &outboundPoll{Options: options, Multiple: pollMultiple, ExpiresAt: pollExpiresAt}
		}
	}
	// AGORA-239: a quote-share's own Create(Note) only ever carried the
	// sharer's new commentary — the quoted post itself was never
	// referenced at all, so Mastodon (or any other receiver) had no way to
	// know a quote even happened. True native quote-embed rendering needs
	// FEP-044f's full consent/authorization handshake (a much bigger
	// feature); appending a plain link here is the universally-compatible
	// fallback that works on every receiver with no protocol support
	// needed — plainTextToHTML/linkifyURLs (below) auto-linkifies it.
	// AGORA-267: DeliverAnnounce already delivers the Announce half of a
	// quote-share directly to the quoted remote author's inbox (via
	// lookupRemoteTarget), but this Create(Note) — the half that actually
	// carries the quoting user's commentary — never did, addressing only
	// followers/mentions/relays. An Announce carries no content, so a quoted
	// remote author with few/no local followers of the quoter never saw the
	// quote text at all. Reuse the same lookupRemoteTarget DeliverAnnounce
	// and DeliverReply already call, rather than re-deriving remoteness
	// ad hoc the way quotedPostURL below does for its own, different purpose
	// (a human-readable fallback link, not an addressee).
	var quotedActorURL, quotedInboxURL, quoteRefURL string
	quotedOK := false
	if repostOfID != nil {
		if quoteURL := s.quotedPostURL(*repostOfID); quoteURL != "" {
			content = strings.TrimRight(content, " \n") + "\n\nRE: " + quoteURL
			quoteRefURL = quoteURL
		}
		quotedActorURL, quotedInboxURL, _, quotedOK = s.lookupRemoteTarget(*repostOfID)
	}

	var activity map[string]any
	if poll != nil {
		activity = s.buildCreateActivityForPoll(s.actorURL(username), postID, content, createdAt, contentWarning, poll)
	} else {
		activity = s.buildCreateActivity(s.actorURL(username), postID, content, createdAt, "", contentWarning)
	}
	// AGORA-163: a fediverse mention adds recipients on top of the normal
	// Public/followers audience — it doesn't replace it.
	// AGORA-453: name the quoted post in properties too, so software that reads
	// them (Misskey and its forks, Fedibird, Akkoma, Agora) can show a quote
	// instead of the "RE:" text above, which stays for Mastodon.
	if quoteRefURL != "" {
		if note, ok := activity["object"].(map[string]any); ok {
			note["quoteUrl"] = quoteRefURL
			note["quoteUri"] = quoteRefURL
			note["_misskey_quote"] = quoteRefURL
		}
	}
	tags, mentionedActorURLs, mentionedInboxURLs := s.resolveFediverseMentions(userID, content)
	log.Printf("federation: BroadcastPublicPost %s resolved %d fediverse mention(s)", postID, len(tags))
	if len(tags) > 0 || quotedOK {
		if note, ok := activity["object"].(map[string]any); ok {
			if len(tags) > 0 {
				note["tag"] = tags
				if content, ok := note["content"].(string); ok {
					note["content"] = linkifyMentionTags(content, tags)
				}
			}
			to := []string{"https://www.w3.org/ns/activitystreams#Public"}
			if quotedOK {
				to = append(to, quotedActorURL)
			}
			to = append(to, mentionedActorURLs...)
			note["to"] = to
			activity["to"] = to
		}
	}
	s.deliverToFollowers(userID, activity)
	if quotedOK {
		s.enqueueAPDelivery(userID, quotedInboxURL, activity)
	}
	for i, actorURL := range mentionedActorURLs {
		if quotedOK && actorURL == quotedActorURL {
			continue // already delivered above
		}
		s.enqueueAPDelivery(userID, mentionedInboxURLs[i], activity)
	}
	// AGORA-221: a relay only forwards what instances actually publish to
	// it — being subscribed (AGORA-220) alone doesn't make this post
	// discoverable through it.
	for _, inboxURL := range s.enabledRelayInboxes() {
		s.enqueueAPDelivery(userID, inboxURL, activity)
	}
}

// quotedPostURL resolves the canonical AP object URI a quote-share's
// fallback link (AGORA-239) should point at. Unlike lookupRemoteTarget
// (which only ever resolves a remote original, for Like/Announce), a
// quoted post can just as easily be a local Agora one — which never has a
// remote_post_id to key off — so this covers both directions itself
// rather than reusing that helper.
func (s *Service) quotedPostURL(postID string) string {
	var isRemote bool
	var username, remoteInstance, remotePostID string
	if err := s.db.QueryRow(`
		SELECT u.is_remote, u.username, p.remote_instance, p.remote_post_id
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.deleted_at IS NULL
	`, postID).Scan(&isRemote, &username, &remoteInstance, &remotePostID); err != nil {
		return ""
	}
	if isRemote {
		// AGORA-263: a Bluesky-origin post's remote_post_id is its at://
		// URI (AT Protocol's own record identifier, e.g.
		// "at://did:plc:xxx/app.bsky.feed.post/rkey") — meaningful to us,
		// but not a URL a human (or linkifyURLs' http(s)-only regex below)
		// can do anything with; it showed up on the receiving Mastodon
		// client as inert, unlinked at:// text. Bluesky's own web app
		// resolves that same shape at bsky.app/profile/{did}/post/{rkey},
		// so convert to that instead — the DID alone resolves fine there,
		// no handle lookup needed.
		if remoteInstance == "bsky.app" {
			if webURL, ok := blueskyATURIToWebURL(remotePostID); ok {
				return webURL
			}
		}
		return remotePostID
	}
	return s.actorURL(username) + "/posts/" + postID
}

// blueskyATURIToWebURL converts an at://did/app.bsky.feed.post/rkey AT-URI
// into the equivalent bsky.app web URL.
func blueskyATURIToWebURL(atURI string) (string, bool) {
	rest := strings.TrimPrefix(atURI, "at://")
	if rest == atURI {
		return "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "app.bsky.feed.post" || parts[2] == "" {
		return "", false
	}
	return "https://bsky.app/profile/" + parts[0] + "/post/" + parts[2], true
}

// BroadcastUpdatePost delivers a signed Update activity when a previously-
// federated post is edited (AGORA-150), re-deriving current state the same
// defense-in-depth way BroadcastPublicPost does rather than trusting the caller.
func (s *Service) BroadcastUpdatePost(userID, postID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username, visibility, content, contentWarning string
	var profilePrivate, apEnabled, pollMultiple, federateAP, externalOnly bool
	var createdAt time.Time
	var pollExpiresAt *time.Time
	err := s.db.QueryRow(`
		SELECT u.username, u.profile_private, u.activitypub_enabled, p.visibility, p.content, p.content_warning, p.created_at, p.poll_multiple_choice, p.poll_expires_at, p.federate_ap, p.external_only
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.author_id = $2 AND p.deleted_at IS NULL
	`, postID, userID).Scan(&username, &profilePrivate, &apEnabled, &visibility, &content, &contentWarning, &createdAt, &pollMultiple, &pollExpiresAt, &federateAP, &externalOnly)
	// AGORA-343: this read `visibility != "public"` and returned. Since
	// AGORA-337 and AGORA-342 a limited post federates, so that turned every
	// edit of one into a silent no-op: the author saw their correction and the
	// people it was addressed to kept the original text forever, with nothing
	// logged. A correction is usually the whole reason for an edit.
	//
	// profile_private is only consulted on the public (and AGORA-373:
	// external_only) path, matching BroadcastFriendsPost: it governs whether
	// strangers can see a profile, and a limited post's recipients are not
	// strangers.
	if err != nil || !apEnabled {
		return
	}
	if (visibility == "public" || externalOnly) && profilePrivate {
		return
	}
	// AGORA-370/373: federateAP only governs the public and external_only
	// paths — a limited (friends or list) post's federation is unconditional
	// and unaffected by it, same as CreatePost never consults it for those
	// visibilities either.
	if (visibility == "public" || externalOnly) && !federateAP {
		return
	}

	var poll *outboundPoll
	if rows, err := s.db.Query(`SELECT text FROM poll_options WHERE post_id = $1 ORDER BY position ASC`, postID); err == nil {
		var options []string
		for rows.Next() {
			var text string
			if rows.Scan(&text) == nil {
				options = append(options, text)
			}
		}
		rows.Close()
		if len(options) > 0 {
			poll = &outboundPoll{Options: options, Multiple: pollMultiple, ExpiresAt: pollExpiresAt}
		}
	}

	var activity map[string]any
	if poll != nil {
		activity = s.buildUpdateActivityForPoll(s.actorURL(username), postID, content, createdAt, contentWarning, poll)
	} else {
		activity = s.buildUpdateActivity(s.actorURL(username), postID, content, createdAt, "", contentWarning)
	}
	// AGORA-163: re-resolve current mentions on every edit too, same as a
	// fresh Create — not attempting to diff against what was previously sent.
	tags, mentionedActorURLs, mentionedInboxURLs := s.resolveFediverseMentions(userID, content)
	if len(tags) > 0 {
		if note, ok := activity["object"].(map[string]any); ok {
			note["tag"] = tags
			if content, ok := note["content"].(string); ok {
				note["content"] = linkifyMentionTags(content, tags)
			}
			to := append([]string{"https://www.w3.org/ns/activitystreams#Public"}, mentionedActorURLs...)
			note["to"] = to
			activity["to"] = to
		}
	}
	// AGORA-343: a limited post's edit goes to the audience the Create went to,
	// not to followers and not to Public. Returning here rather than falling
	// through is the point: followers and relays are the wrong list for it, and
	// a mention inside a limited post does not widen that list either.
	if recipients, limited := s.limitedPostAudience(userID, postID); limited {
		if len(recipients) == 0 {
			return
		}
		addressLimited(activity, recipients, audienceMarkerFor(visibility))
		n := s.deliverLimited(userID, recipients, activity)
		log.Printf("federation: edit of %s post %s delivered to %d instance inbox(es)", visibility, postID, n)
		return
	}

	s.deliverToFollowers(userID, activity)
	for _, inboxURL := range mentionedInboxURLs {
		s.enqueueAPDelivery(userID, inboxURL, activity)
	}
	// AGORA-221: keep a relay's copy from going stale the same way an edit
	// keeps followers' copies from going stale, above.
	for _, inboxURL := range s.enabledRelayInboxes() {
		s.enqueueAPDelivery(userID, inboxURL, activity)
	}
}

// BroadcastDeletePost enqueues a signed Delete/Tombstone for a removed post.
//
// AGORA-343: this used to say it did not need to re-derive the post's
// visibility, on the reasoning that a follower who never saw the Create ignores
// an unknown object id. That was true while only public posts federated. Since
// AGORA-337 and AGORA-342 it is wrong in both directions: followers are not the
// audience of a limited post, so somebody who received it may not be on that
// list and keeps their copy; and addressing Public announces that a post with
// that id existed and was deleted to people it was deliberately withheld from.
func (s *Service) BroadcastDeletePost(userID, postID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username string
	var profilePrivate, apEnabled bool
	if err := s.db.QueryRow(`SELECT username, profile_private, activitypub_enabled FROM users WHERE id = $1`, userID).
		Scan(&username, &profilePrivate, &apEnabled); err != nil || !apEnabled {
		return
	}
	// profile_private is checked on the public branch below rather than here.
	// It governs whether strangers can see a profile; a private-profile user's
	// friends still received their limited post and must still get its delete.

	actor := s.actorURL(username)
	objID := actor + "/posts/" + postID
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       objID + "/delete",
		"type":     "Delete",
		"actor":    actor,
		"object": map[string]any{
			"id":   objID,
			"type": "Tombstone",
		},
		"to": []string{"https://www.w3.org/ns/activitystreams#Public"},
	}

	// AGORA-343: a limited post is withdrawn from exactly the people it reached.
	// Derived after the row is soft-deleted, which is why limitedPostAudience
	// does not filter on deleted_at.
	if recipients, limited := s.limitedPostAudience(userID, postID); limited {
		if len(recipients) == 0 {
			return
		}
		var visibility string
		s.db.QueryRow(`SELECT visibility FROM posts WHERE id = $1`, postID).Scan(&visibility)
		addressLimited(activity, recipients, audienceMarkerFor(visibility))
		n := s.deliverLimited(userID, recipients, activity)
		log.Printf("federation: delete of %s post %s delivered to %d instance inbox(es)", visibility, postID, n)
		return
	}

	if profilePrivate {
		return
	}
	// AGORA-370: a public post created with federate_ap: false never reached
	// a single Fediverse follower in the first place, so its delete has
	// nowhere to withdraw anything from. Defaults true so a query failure
	// doesn't newly suppress a delete that would have gone out before this
	// column existed.
	federateAP := true
	s.db.QueryRow(`SELECT federate_ap FROM posts WHERE id = $1`, postID).Scan(&federateAP)
	if !federateAP {
		return
	}
	s.deliverToFollowers(userID, activity)
	// AGORA-221: a relay-forwarded post that gets deleted at the source
	// should stop being forwarded/shown too.
	for _, inboxURL := range s.enabledRelayInboxes() {
		s.enqueueAPDelivery(userID, inboxURL, activity)
	}
}

// DeliverReply delivers a new comment to the fediverse when it's a direct
// reply to a remote AP participant (someone whose reply we previously
// ingested via handleInboundCreate) — the minimum viable half of "at least
// the actor being replied to" from AGORA-147's AC — or when it @mentions a
// fediverse account (AGORA-163), which must reach them even if the reply's
// own parent isn't remote (e.g. a comment on a purely local post that
// mentions someone on Mastodon). A plain comment with neither is a no-op.
func (s *Service) DeliverReply(userID, commentID, replyToID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username, content, contentWarning string
	var apEnabled bool
	var createdAt time.Time
	if err := s.db.QueryRow(`
		SELECT u.username, u.activitypub_enabled, p.content, p.content_warning, p.created_at
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.author_id = $2
	`, commentID, userID).Scan(&username, &apEnabled, &content, &contentWarning, &createdAt); err != nil || !apEnabled {
		log.Printf("federation: DeliverReply %s: author lookup failed or activitypub disabled for user (err=%v)", commentID, err)
		return
	}

	// Reuse lookupRemoteTarget (shared with DeliverLike/DeliverAnnounce) rather
	// than re-querying inline, so a stale cached stub with no inbox URL gets
	// the same AGORA-254 self-heal here that it already gets for a Like or
	// Announce — this path had drifted out of sync with that fix and was
	// silently giving up on exactly the "broken stub" case AGORA-254 targeted.
	targetActorURL, targetInboxURL, targetRemotePostID, targetOK := s.lookupRemoteTarget(replyToID)

	tags, mentionedActorURLs, mentionedInboxURLs := s.resolveFediverseMentions(userID, content)
	if !targetOK && len(mentionedActorURLs) == 0 {
		log.Printf("federation: DeliverReply %s: parent %s is not a remote target and no fediverse mentions found, skipping", commentID, replyToID)
		return
	}

	actor := s.actorURL(username)
	inReplyTo := ""
	if targetOK {
		inReplyTo = targetRemotePostID
	}
	activity := s.buildCreateActivity(actor, commentID, content, createdAt, inReplyTo, contentWarning)

	// Address the reply at the recipient directly rather than Public/followers
	// when there's a genuine reply target, plus any mentioned actors on top.
	var to []string
	if targetOK {
		to = []string{targetActorURL}
	}
	to = append(to, mentionedActorURLs...)
	if note, ok := activity["object"].(map[string]any); ok {
		note["to"] = to
		if len(tags) > 0 {
			note["tag"] = tags
			if content, ok := note["content"].(string); ok {
				note["content"] = linkifyMentionTags(content, tags)
			}
		}
	}
	activity["to"] = to

	if targetOK {
		s.enqueueAPDelivery(userID, targetInboxURL, activity)
	}
	for i, mentionedActorURL := range mentionedActorURLs {
		if targetOK && mentionedActorURL == targetActorURL {
			continue // already delivered above
		}
		s.enqueueAPDelivery(userID, mentionedInboxURLs[i], activity)
	}
}

// DeliverReplyUpdate mirrors DeliverReply (AGORA-162) but sends an Update
// instead of a Create, for a previously-delivered reply that's since been
// edited — same remoteness/mention re-check as DeliverReply, since a reply's
// original recipients aren't tracked separately from just re-deriving them.
// A reply that was never federated in the first place (no remote target, no
// mentions) is a no-op here exactly as it is in DeliverReply.
func (s *Service) DeliverReplyUpdate(userID, commentID, replyToID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username, content, contentWarning string
	var apEnabled bool
	var createdAt time.Time
	if err := s.db.QueryRow(`
		SELECT u.username, u.activitypub_enabled, p.content, p.content_warning, p.created_at
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1 AND p.author_id = $2
	`, commentID, userID).Scan(&username, &apEnabled, &content, &contentWarning, &createdAt); err != nil || !apEnabled {
		log.Printf("federation: DeliverReplyUpdate %s: author lookup failed or activitypub disabled for user (err=%v)", commentID, err)
		return
	}

	// See DeliverReply: reuse lookupRemoteTarget for its AGORA-254 self-heal.
	targetActorURL, targetInboxURL, targetRemotePostID, targetOK := s.lookupRemoteTarget(replyToID)

	tags, mentionedActorURLs, mentionedInboxURLs := s.resolveFediverseMentions(userID, content)
	if !targetOK && len(mentionedActorURLs) == 0 {
		log.Printf("federation: DeliverReplyUpdate %s: parent %s is not a remote target and no fediverse mentions found, skipping", commentID, replyToID)
		return
	}

	actor := s.actorURL(username)
	inReplyTo := ""
	if targetOK {
		inReplyTo = targetRemotePostID
	}
	activity := s.buildUpdateActivity(actor, commentID, content, createdAt, inReplyTo, contentWarning)

	var to []string
	if targetOK {
		to = []string{targetActorURL}
	}
	to = append(to, mentionedActorURLs...)
	if note, ok := activity["object"].(map[string]any); ok {
		note["to"] = to
		if len(tags) > 0 {
			note["tag"] = tags
			if content, ok := note["content"].(string); ok {
				note["content"] = linkifyMentionTags(content, tags)
			}
		}
	}
	activity["to"] = to

	if targetOK {
		s.enqueueAPDelivery(userID, targetInboxURL, activity)
	}
	for i, mentionedActorURL := range mentionedActorURLs {
		if targetOK && mentionedActorURL == targetActorURL {
			continue // already delivered above
		}
		s.enqueueAPDelivery(userID, mentionedInboxURLs[i], activity)
	}

	// AGORA-347: also reach the thread's owner when they are not the parent's
	// author, which happens whenever this edits a reply to somebody else's
	// comment. They are the only party who can carry the edit to the rest of a
	// limited audience, so missing them means the edit stops at two instances.
	delivered := map[string]bool{}
	if targetOK {
		delivered[targetInboxURL] = true
	}
	for _, i := range mentionedInboxURLs {
		delivered[i] = true
	}
	for _, r := range s.threadLifecycleRecipients(replyToID, commentID) {
		if r.inboxURL == "" || delivered[r.inboxURL] {
			continue
		}
		delivered[r.inboxURL] = true
		s.enqueueAPDelivery(userID, r.inboxURL, activity)
	}
}

// ── Outbound Like / Undo(Like) (AGORA-158) ────────────────────────────────────
//
// The reverse of handleInboundLike (AGORA-153), which only ever handled a
// remote actor liking one of our posts. lookupRemoteTarget is shared by
// DeliverLike/DeliverUnlike/DeliverAnnounce/DeliverUnannounce — same
// defense-in-depth remoteness re-check DeliverReply does for its target.

func (s *Service) lookupRemoteTarget(postID string) (actorURL, inboxURL, remotePostID string, ok bool) {
	var isRemote bool
	err := s.db.QueryRow(`
		SELECT u.is_remote, u.ap_actor_url, u.ap_inbox_url, p.remote_post_id
		FROM posts p JOIN users u ON u.id = p.author_id
		WHERE p.id = $1
	`, postID).Scan(&isRemote, &actorURL, &inboxURL, &remotePostID)
	if err != nil || !isRemote || actorURL == "" || remotePostID == "" {
		log.Printf("federation: lookupRemoteTarget %s: not a remote target (err=%v isRemote=%v actorURL=%q remotePostID=%q)", postID, err, isRemote, actorURL, remotePostID)
		return "", "", "", false
	}
	if inboxURL == "" {
		// AGORA-254: a stale/broken cached stub with no inbox would silently
		// block every outbound delivery (Like, Announce, a repost's own
		// Create) to this author forever — nothing else on this path ever
		// re-fetches it, and getOrCreateRemoteAPUser*'s own self-heal only
		// fires on that actor's *next* inbound activity, which might never
		// come. Repair right here instead, so a repost/like against an
		// already-broken stub can succeed on its very next attempt rather
		// than waiting on the remote actor to post again.
		if _, err := s.getOrCreateRemoteAPUserAsInstance(actorURL); err != nil {
			log.Printf("federation: lookupRemoteTarget %s: self-heal fetch of actor %s failed: %v", postID, actorURL, err)
			return "", "", "", false
		}
		if err := s.db.QueryRow(`SELECT ap_inbox_url FROM users WHERE ap_actor_url = $1`, actorURL).Scan(&inboxURL); err != nil || inboxURL == "" {
			log.Printf("federation: lookupRemoteTarget %s: actor %s still has no inbox URL after self-heal (err=%v)", postID, actorURL, err)
			return "", "", "", false
		}
	}
	return actorURL, inboxURL, remotePostID, true
}

// instanceSoftwareCacheTTL bounds how long a remote domain's confirmed
// software (remote_instance_software, AGORA-360) is trusted before
// isAgoraInstance re-checks it. Long-lived on purpose — which software an
// instance runs essentially never changes, unlike the actor/profile data
// the other caches in this file hold.
const instanceSoftwareCacheTTL = 24 * time.Hour

// isAgoraInstance reports whether domain is confirmed to be running Agora,
// caching the result so DeliverLike doesn't pay for a live fetch on every
// single reaction. Reuses FetchInstanceInfo (federation.go) — the same
// .well-known/agora-instance check already used for admin-initiated
// peering — rather than a second, parallel way of asking the same question.
func (s *Service) isAgoraInstance(domain string) bool {
	var isAgora bool
	var checkedAt time.Time
	err := s.db.QueryRow(`SELECT is_agora, checked_at FROM remote_instance_software WHERE domain = $1`, domain).
		Scan(&isAgora, &checkedAt)
	if err == nil && time.Since(checkedAt) < instanceSoftwareCacheTTL {
		return isAgora
	}

	_, _, _, fetchErr := s.FetchInstanceInfo(domain)
	isAgora = fetchErr == nil
	if _, err := s.db.Exec(`
		INSERT INTO remote_instance_software (domain, is_agora, checked_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (domain) DO UPDATE SET is_agora = $2, checked_at = NOW()
	`, domain, isAgora); err != nil {
		log.Printf("federation: failed to cache instance software for %s: %v", domain, err)
	}
	return isAgora
}

// DeliverLike sends a Like for userID's reactionType on postID, whose
// author lives on a remote AP-tracked instance. AGORA-360: a confirmed
// Agora peer gets the exact reaction (any valence — Agora-to-Agora can
// represent all of them honestly) via the agoraReaction extension property;
// real fediverse/unconfirmed software instead gets AGORA-359's valence
// split — a plain Like for a positive/neutral reaction, or nothing at all
// (retracting any Like already sent) for a negative one, since there's no
// truthful way to send that anywhere but Agora.
func (s *Service) DeliverLike(userID, postID, reactionType string) {
	if !s.activityPubEnabled() {
		return
	}
	_, targetInboxURL, targetRemotePostID, ok := s.lookupRemoteTarget(postID)
	if !ok {
		log.Printf("federation: DeliverLike %s: not a remote target, skipping", postID)
		return
	}

	isAgoraPeer := s.isAgoraInstance(domainFromURL(targetInboxURL))
	if !isAgoraPeer && !store.FederatesAsLike[reactionType] {
		s.DeliverUnlike(userID, postID)
		return
	}

	var username string
	var apEnabled bool
	if err := s.db.QueryRow(`SELECT username, activitypub_enabled FROM users WHERE id = $1`, userID).
		Scan(&username, &apEnabled); err != nil || !apEnabled {
		log.Printf("federation: DeliverLike %s: liker %s lookup failed or activitypub disabled (err=%v)", postID, userID, err)
		return
	}

	actor := s.actorURL(username)
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + "/likes/" + postID,
		"type":     "Like",
		"actor":    actor,
		"object":   targetRemotePostID,
	}
	if isAgoraPeer {
		activity["agoraReaction"] = reactionType
	}
	s.enqueueAPDelivery(userID, targetInboxURL, activity)
}

// DeliverUnlike sends the corresponding Undo(Like). Deliberately does not
// gate on the liker's own activitypub_enabled the way DeliverLike does for
// the original Like — cleaning up a previously-sent action should still be
// allowed to propagate even if the user has since opted out, the same way
// UnfollowFediverseAccount always sends its Undo(Follow) unconditionally.
func (s *Service) DeliverUnlike(userID, postID string) {
	if !s.activityPubEnabled() {
		return
	}
	_, targetInboxURL, targetRemotePostID, ok := s.lookupRemoteTarget(postID)
	if !ok {
		log.Printf("federation: DeliverUnlike %s: not a remote target, skipping", postID)
		return
	}

	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil || username == "" {
		log.Printf("federation: DeliverUnlike %s: unliker %s lookup failed (err=%v)", postID, userID, err)
		return
	}

	actor := s.actorURL(username)
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + fmt.Sprintf("/undos/%d", time.Now().UnixNano()),
		"type":     "Undo",
		"actor":    actor,
		"object": map[string]any{
			"type":   "Like",
			"actor":  actor,
			"object": targetRemotePostID,
		},
	}
	s.enqueueAPDelivery(userID, targetInboxURL, activity)
}

// ── Outbound Announce / Undo(Announce) (AGORA-159) ────────────────────────────
//
// The reverse of handleInboundAnnounce (AGORA-153), which only ever handled a
// remote actor boosting one of our posts.

func (s *Service) DeliverAnnounce(userID, repostID, originalPostID string) {
	if !s.activityPubEnabled() {
		return
	}
	var username string
	var apEnabled bool
	if err := s.db.QueryRow(`SELECT username, activitypub_enabled FROM users WHERE id = $1`, userID).
		Scan(&username, &apEnabled); err != nil || !apEnabled {
		log.Printf("federation: DeliverAnnounce %s: reposter %s lookup failed or activitypub disabled (err=%v)", repostID, userID, err)
		return
	}

	// AGORA-357: object used to be targetRemotePostID, computed only after
	// requiring lookupRemoteTarget to succeed — which meant reposting
	// anything without its own ap_actor_url (a local Agora post, or a
	// Bluesky-origin post) returned here before ever calling
	// deliverToFollowers, so the boost never reached the reposter's own
	// fediverse followers at all. quotedPostURL resolves an object URL for
	// any origin (local, AP-remote, or Bluesky), so the follower fan-out
	// below can now always happen regardless of where the original came
	// from.
	objectURL := s.quotedPostURL(originalPostID)
	if objectURL == "" {
		log.Printf("federation: DeliverAnnounce %s: could not resolve an object URL for original post %s", repostID, originalPostID)
		return
	}

	actor := s.actorURL(username)
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + "/announces/" + repostID,
		"type":     "Announce",
		"actor":    actor,
		"object":   objectURL,
		"to":       []string{"https://www.w3.org/ns/activitystreams#Public"},
		"cc":       []string{actor + "/followers"},
	}
	// Fan out to the reposting user's own followers (so the boost shows up
	// in their timelines, same as any other outbound activity) — always,
	// regardless of the original's origin.
	s.deliverToFollowers(userID, activity)
	// Additionally deliver directly to the original post's author when it
	// has its own AP-remote inbox — most Agora users won't yet have
	// fediverse followers who'd otherwise relay it, and without a direct
	// copy the origin server would never register the boost at all. Not
	// applicable (and not an error) for a local or Bluesky-origin original,
	// which has no AP inbox to deliver a direct copy to.
	if _, targetInboxURL, _, ok := s.lookupRemoteTarget(originalPostID); ok {
		s.enqueueAPDelivery(userID, targetInboxURL, activity)
	}
}

func (s *Service) DeliverUnannounce(userID, repostID, originalPostID string) {
	if !s.activityPubEnabled() {
		return
	}

	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil || username == "" {
		log.Printf("federation: DeliverUnannounce %s: unreposter %s lookup failed (err=%v)", repostID, userID, err)
		return
	}

	// AGORA-357: mirrors DeliverAnnounce's own fix — must always reach the
	// unreposter's own followers (whatever origin the Announce being
	// retracted pointed at), not just when the original has its own
	// AP-remote inbox, or an Undo for a boost of a local/Bluesky-origin post
	// would never go out even though the Announce it retracts now does.
	objectURL := s.quotedPostURL(originalPostID)
	if objectURL == "" {
		log.Printf("federation: DeliverUnannounce %s: could not resolve an object URL for original post %s", repostID, originalPostID)
		return
	}

	actor := s.actorURL(username)
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       actor + fmt.Sprintf("/undos/%d", time.Now().UnixNano()),
		"type":     "Undo",
		"actor":    actor,
		"object": map[string]any{
			"id":     actor + "/announces/" + repostID,
			"type":   "Announce",
			"actor":  actor,
			"object": objectURL,
		},
	}
	s.deliverToFollowers(userID, activity)
	if _, targetInboxURL, _, ok := s.lookupRemoteTarget(originalPostID); ok {
		s.enqueueAPDelivery(userID, targetInboxURL, activity)
	}
}

// ── Outbound / Inbound Poll Vote (AGORA-268) ─────────────────────────────────
//
// A vote in ActivityPub isn't its own activity type — Mastodon's convention
// (ActivityPub::VoteSerializer) wraps a bare Note in a Create, with the
// chosen option's text in "name" instead of "content", inReplyTo the poll
// (Question) object, and addressed directly to the poll's actor rather than
// Public/followers. It's never rendered as a visible post anywhere, on
// either side. A multiple-choice vote is one such Create per selected
// option, not a single activity carrying several.

// DeliverVote sends an outbound Vote when a local user votes on a poll that
// originated from a remote Mastodon/ActivityPub actor. No-ops if postID
// isn't an AP remote target (lookupRemoteTarget's ok=false covers both a
// local poll and a Bluesky-origin post, neither of which has an ap_actor_url
// to address this at) — feed.PollVote calls this unconditionally on every
// vote, the same way it does for DeliverLike.
func (s *Service) DeliverVote(userID, postID, optionID string) {
	if !s.activityPubEnabled() {
		return
	}
	targetActorURL, targetInboxURL, targetRemotePostID, ok := s.lookupRemoteTarget(postID)
	if !ok {
		log.Printf("federation: DeliverVote %s: not a remote target, skipping", postID)
		return
	}

	var optionText string
	if err := s.db.QueryRow(`SELECT text FROM poll_options WHERE id = $1 AND post_id = $2`, optionID, postID).
		Scan(&optionText); err != nil || optionText == "" {
		log.Printf("federation: DeliverVote %s: option %s lookup failed (err=%v)", postID, optionID, err)
		return
	}

	var username string
	var apEnabled bool
	if err := s.db.QueryRow(`SELECT username, activitypub_enabled FROM users WHERE id = $1`, userID).
		Scan(&username, &apEnabled); err != nil || !apEnabled {
		log.Printf("federation: DeliverVote %s: voter %s lookup failed or activitypub disabled (err=%v)", postID, userID, err)
		return
	}

	actor := s.actorURL(username)
	note := map[string]any{
		"id":           fmt.Sprintf("%s/votes/%s/%s", actor, postID, optionID),
		"type":         "Note",
		"attributedTo": actor,
		"to":           []string{targetActorURL},
		"inReplyTo":    targetRemotePostID,
		"name":         optionText,
	}
	activity := map[string]any{
		"@context":  "https://www.w3.org/ns/activitystreams",
		"id":        fmt.Sprintf("%s/votes/%s/%s/activity", actor, postID, optionID),
		"type":      "Create",
		"actor":     actor,
		"published": time.Now().UTC().Format(time.RFC3339),
		"to":        []string{targetActorURL},
		"object":    note,
	}
	s.enqueueAPDelivery(userID, targetInboxURL, activity)
}

// handleInboundVote accepts a remote actor's vote on one of our own polls —
// the reverse of DeliverVote above. Returns true whenever objectURL/name
// were recognized as targeting one of our own local polls at all (a
// matching post + option text), regardless of whether the vote was actually
// recorded, so handleInboundCreate's caller knows not to also fall through
// and ingest this as a normal reply/comment; returns false for anything that
// isn't a vote on one of our polls, so it still gets a chance at the normal
// reply-handling path.
func (s *Service) handleInboundVote(verifiedActor, pollObjectURL, optionName string) bool {
	postID := localPostIDFromURL(pollObjectURL, s.cfg.InstanceDomain)
	if postID == "" {
		return false
	}
	var optionID, postAuthorID string
	var multipleChoice, isExpired bool
	err := s.db.QueryRow(`
		SELECT po.id, p.author_id, p.poll_multiple_choice, (p.poll_expires_at IS NOT NULL AND p.poll_expires_at < NOW())
		FROM poll_options po JOIN posts p ON p.id = po.post_id
		WHERE po.post_id = $1 AND po.text = $2 AND p.deleted_at IS NULL
	`, postID, optionName).Scan(&optionID, &postAuthorID, &multipleChoice, &isExpired)
	if err != nil {
		return false // not a vote on one of our own polls — let the caller try the normal reply path
	}
	if isExpired {
		log.Printf("federation: handleInboundVote %s: poll has ended, ignoring vote for %q", postID, optionName)
		return true
	}
	if s.isInstanceBlocked(domainFromURL(verifiedActor)) {
		return true
	}

	remoteUserID, err := s.getOrCreateRemoteAPUser(verifiedActor, postAuthorID)
	if err != nil || remoteUserID == "" {
		log.Printf("federation: handleInboundVote %s: could not resolve voter %s: %v", postID, verifiedActor, err)
		return true
	}

	if !multipleChoice {
		// Single choice: replayed/changed vote replaces this actor's previous
		// one, mirroring feed.PollVote's own single-choice handling.
		s.db.Exec(`
			DELETE FROM poll_votes
			WHERE user_id = $1 AND option_id IN (SELECT id FROM poll_options WHERE post_id = $2)
		`, remoteUserID, postID)
	}
	// poll_votes' (user_id, option_id) primary key already makes a redelivered
	// Vote idempotent — no separate dedup/replay tracking needed.
	s.db.Exec(`INSERT INTO poll_votes (user_id, option_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, remoteUserID, optionID)
	return true
}

// ── Outbound: broadcast page posts to page followers (AGORA-115) ─────────────
//
// Mirrors BroadcastPublicPost/BroadcastUpdatePost/BroadcastDeletePost, but
// attributed to the page's own actor rather than whichever member authored
// the post, and delivered via the page-specific queue/followers tables.

func (s *Service) BroadcastPagePost(pageID, postID string) {
	if !s.activityPubEnabled() {
		return
	}

	var slug, content, contentWarning string
	var apEnabled bool
	var privacy string
	var createdAt time.Time
	err := s.db.QueryRow(`
		SELECT pg.slug, pg.privacy, pg.activitypub_enabled, p.content, p.content_warning, p.created_at
		FROM posts p JOIN pages pg ON pg.id = p.page_id
		WHERE p.id = $1 AND p.page_id = $2 AND p.deleted_at IS NULL
	`, postID, pageID).Scan(&slug, &privacy, &apEnabled, &content, &contentWarning, &createdAt)
	if err != nil || privacy != "public" || !apEnabled {
		return
	}

	activity := s.buildCreateActivity(s.pageActorURL(slug), postID, content, createdAt, "", contentWarning)
	s.deliverToPageFollowers(pageID, activity)
}

func (s *Service) BroadcastPagePostUpdate(pageID, postID string) {
	if !s.activityPubEnabled() {
		return
	}

	var slug, content, contentWarning string
	var apEnabled bool
	var privacy string
	var createdAt time.Time
	err := s.db.QueryRow(`
		SELECT pg.slug, pg.privacy, pg.activitypub_enabled, p.content, p.content_warning, p.created_at
		FROM posts p JOIN pages pg ON pg.id = p.page_id
		WHERE p.id = $1 AND p.page_id = $2 AND p.deleted_at IS NULL
	`, postID, pageID).Scan(&slug, &privacy, &apEnabled, &content, &contentWarning, &createdAt)
	if err != nil || privacy != "public" || !apEnabled {
		return
	}

	activity := s.buildUpdateActivity(s.pageActorURL(slug), postID, content, createdAt, "", contentWarning)
	s.deliverToPageFollowers(pageID, activity)
}

func (s *Service) BroadcastPagePostDelete(pageID, postID string) {
	if !s.activityPubEnabled() {
		return
	}

	var slug string
	var apEnabled bool
	if err := s.db.QueryRow(`SELECT slug, activitypub_enabled FROM pages WHERE id = $1`, pageID).
		Scan(&slug, &apEnabled); err != nil || !apEnabled {
		return
	}

	actor := s.pageActorURL(slug)
	objID := actor + "/posts/" + postID
	activity := map[string]any{
		"@context": "https://www.w3.org/ns/activitystreams",
		"id":       objID + "/delete",
		"type":     "Delete",
		"actor":    actor,
		"object": map[string]any{
			"id":   objID,
			"type": "Tombstone",
		},
		"to": []string{"https://www.w3.org/ns/activitystreams#Public"},
	}
	s.deliverToPageFollowers(pageID, activity)
}

func (s *Service) deliverToPageFollowers(pageID string, activity map[string]any) {
	rows, err := s.db.Query(`SELECT follower_inbox_url FROM page_remote_subscribers WHERE page_id = $1`, pageID)
	if err != nil {
		return
	}
	defer rows.Close()

	var inboxes []string
	for rows.Next() {
		var inbox string
		if rows.Scan(&inbox) == nil {
			inboxes = append(inboxes, inbox)
		}
	}
	rows.Close()

	for _, inbox := range inboxes {
		s.enqueuePageAPDelivery(pageID, inbox, activity)
	}
}

func (s *Service) enqueuePageAPDelivery(pageID, inboxURL string, activity any) {
	payload, err := json.Marshal(activity)
	if err != nil {
		return
	}
	s.db.Exec(`
		INSERT INTO page_ap_delivery_queue (actor_page_id, inbox_url, activity, next_attempt)
		VALUES ($1, $2, $3, NOW())
	`, pageID, inboxURL, string(payload))
}

// drainPageAPQueue mirrors drainAPQueue for page-authored deliveries,
// including its AGORA-353 claiming/backoff/concurrency fix.
func (s *Service) drainPageAPQueue() {
	rows, err := s.db.Query(`
		UPDATE page_ap_delivery_queue
		SET next_attempt = NOW() + $1
		WHERE id IN (
			SELECT id FROM page_ap_delivery_queue
			WHERE dead_at IS NULL AND attempts < $2 AND next_attempt <= NOW()
			ORDER BY next_attempt ASC
			LIMIT 20
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, actor_page_id, inbox_url, activity, attempts
	`, apDeliveryClaimLease, maxDeliveryAttempts)
	if err != nil {
		return
	}
	defer rows.Close()

	type job struct {
		id, pageID, inboxURL string
		activity             []byte
		attempts             int
	}
	var jobs []job
	for rows.Next() {
		var j job
		if rows.Scan(&j.id, &j.pageID, &j.inboxURL, &j.activity, &j.attempts) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()

	sem := make(chan struct{}, apDeliveryConcurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()

			sendErr := s.deliverPageAPActivity(j.pageID, j.inboxURL, j.activity)
			if sendErr == nil {
				s.db.Exec(`DELETE FROM page_ap_delivery_queue WHERE id = $1`, j.id)
				return
			}
			givingUp := j.attempts+1 >= maxDeliveryAttempts
			s.db.Exec(`
				UPDATE page_ap_delivery_queue
				SET attempts = attempts + 1,
				    last_error = $1,
				    next_attempt = NOW() + (LEAST(POWER(2, attempts), $2) * INTERVAL '1 minute'),
				    dead_at = CASE WHEN $3 THEN NOW() ELSE dead_at END
				WHERE id = $4
			`, sendErr.Error(), deliveryBackoffCapMinutes, givingUp, j.id)
		}(j)
	}
	wg.Wait()
}

func (s *Service) deliverPageAPActivity(pageID, inboxURL string, activity []byte) error {
	var slug, pubPEM, privPEM string
	if err := s.db.QueryRow(`
		SELECT slug, federation_public_key, federation_private_key FROM pages WHERE id = $1
	`, pageID).Scan(&slug, &pubPEM, &privPEM); err != nil {
		return err
	}

	_, _, privKey, err := s.getOrCreatePageKeyPair(pageID, pubPEM, privPEM)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, inboxURL, bytes.NewReader(activity))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")

	if err := signRequest(req, s.pageActorKeyID(slug), privKey, activity); err != nil {
		return err
	}

	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("remote inbox returned %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) deliverToFollowers(userID string, activity map[string]any) {
	rows, err := s.db.Query(`SELECT follower_inbox_url FROM ap_followers WHERE followed_user_id = $1`, userID)
	if err != nil {
		return
	}
	defer rows.Close()

	var inboxes []string
	for rows.Next() {
		var inbox string
		if rows.Scan(&inbox) == nil {
			inboxes = append(inboxes, inbox)
		}
	}
	rows.Close()

	for _, inbox := range inboxes {
		s.enqueueAPDelivery(userID, inbox, activity)
	}
}

func (s *Service) enqueueAPDelivery(userID, inboxURL string, activity any) {
	// AGORA-170: a single central guard for every outbound delivery path
	// (followers broadcast, direct replies, mentions, likes, announces) —
	// skip an inbox belonging to an actor who has blocked this local user,
	// rather than needing the same check at each of this function's many
	// call sites.
	var blocked bool
	s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ap_blocked_by WHERE local_user_id = $1 AND blocker_inbox_url = $2 AND blocker_inbox_url != '')`,
		userID, inboxURL).Scan(&blocked)
	if blocked {
		return
	}

	payload, err := json.Marshal(activity)
	if err != nil {
		return
	}
	s.enqueueAPDeliveryRaw(userID, inboxURL, payload)
}

// enqueueAPDeliveryRaw queues an activity that is already serialized.
//
// AGORA-340 needs this: a forwarded reply must go out as the exact bytes that
// arrived, since re-marshaling through map[string]any would drop any field this
// version does not model and quietly rewrite somebody else's activity in the
// process. Shares enqueueAPDelivery's ap_blocked_by guard rather than
// duplicating it, since that is the one central check every outbound path
// depends on.
// maxDeliveryAttempts caps retries before an activity is abandoned. Shared by
// the drain query's own filter and its abandonment log so the two cannot drift.
// Defined here since AGORA-330: it used to live with the legacy queue, which was
// the last thing that needed it besides this one.
const maxDeliveryAttempts = 10

// deliveryBackoffCapMinutes bounds the wait between two delivery attempts.
// AGORA-353: this used to cap at 1440 (24h), and with maxDeliveryAttempts's
// doubling schedule (1, 2, 4, 8, 16, 32, ...) that meant a delivery stuck on
// its 7th-9th attempt wouldn't retry again for 2-8.5 hours — indistinguishable
// from "broken" to anyone waiting on it. 30 minutes keeps the same eventual
// give-up point (still maxDeliveryAttempts tries) without any single wait
// ballooning past what a transient outage should plausibly need.
const deliveryBackoffCapMinutes = 30

// apDeliveryConcurrency bounds how many outbound deliveries a single drain
// pass sends in parallel. AGORA-353: delivery used to run strictly
// sequentially, so one slow or dead inbox (held open up to fedHTTPClient's
// 10s timeout) stalled every other job behind it in the same batch and held
// this goroutine's DB connection open for the duration.
const apDeliveryConcurrency = 8

// apDeliveryClaimLease is how long a claimed row is protected from being
// picked up again before its real outcome (success/failure) is written back.
// AGORA-353: apQueueTicker fires every 20s regardless of whether the prior
// drainAPQueue call finished, and drainAPQueue itself had no row locking —
// an overrunning batch (plausible with several slow/dead inboxes in it) could
// have its still-in-flight rows picked up a second time by the next tick's
// goroutine, double-delivering them and doubling the DB connections held
// blocked on outbound HTTP. The claiming UPDATE below (FOR UPDATE SKIP
// LOCKED) prevents a literal concurrent double-claim; this lease additionally
// covers the case where a claimed batch just takes longer than one tick to
// finish. Comfortably above apDeliveryConcurrency's worst case (20 jobs /
// 8 concurrent * fedHTTPClient's 10s timeout ≈ 25s).
const apDeliveryClaimLease = 3 * time.Minute

func (s *Service) enqueueAPDeliveryRaw(userID, inboxURL string, payload []byte) {
	// AGORA-468: this is the one place every outbound activity is queued, so a
	// moved account goes quiet here and nowhere else needs to know about it.
	if s.movedAndNotAllowed(userID, payload) {
		return
	}
	var blocked bool
	s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ap_blocked_by WHERE local_user_id = $1 AND blocker_inbox_url = $2 AND blocker_inbox_url != '')`,
		userID, inboxURL).Scan(&blocked)
	if blocked {
		return
	}
	s.db.Exec(`
		INSERT INTO ap_delivery_queue (actor_user_id, inbox_url, activity, next_attempt)
		VALUES ($1, $2, $3, NOW())
	`, userID, inboxURL, string(payload))
}

// ── Outbound delivery worker ──────────────────────────────────────────────────

// drainAPQueue processes pending standard-ActivityPub deliveries. Kept
// separate from the legacy drainQueue (federation.go) because HTTP Signatures
// must be computed at send time (a fresh Date header each attempt), not once
// at enqueue time like the custom protocol's embedded-signature scheme.
// apDeliveryJob is one claimed row from ap_delivery_queue.
type apDeliveryJob struct {
	id, userID, inboxURL string
	activity             []byte
	attempts             int
}

// claimAPDeliveryJobs atomically claims up to 20 due rows from
// ap_delivery_queue for this drain pass. AGORA-353: FOR UPDATE SKIP LOCKED
// means an overlapping drain from a slow-running previous tick can't grab
// the same rows, and the next_attempt lease it writes (apDeliveryClaimLease)
// keeps a claimed-but-still-in-flight row from being picked up again by the
// next tick before this batch finishes. Split out from drainAPQueue so the
// exclusivity guarantee is directly testable without going through
// deliverAPActivity's network call.
func (s *Service) claimAPDeliveryJobs() ([]apDeliveryJob, error) {
	rows, err := s.db.Query(`
		UPDATE ap_delivery_queue
		SET next_attempt = NOW() + $1
		WHERE id IN (
			SELECT id FROM ap_delivery_queue
			WHERE dead_at IS NULL AND attempts < $2 AND next_attempt <= NOW()
			ORDER BY next_attempt ASC
			LIMIT 20
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, actor_user_id, inbox_url, activity, attempts
	`, apDeliveryClaimLease, maxDeliveryAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []apDeliveryJob
	for rows.Next() {
		var j apDeliveryJob
		if rows.Scan(&j.id, &j.userID, &j.inboxURL, &j.activity, &j.attempts) == nil {
			jobs = append(jobs, j)
		}
	}
	return jobs, rows.Err()
}

func (s *Service) drainAPQueue() {
	jobs, err := s.claimAPDeliveryJobs()
	if err != nil {
		return
	}

	sem := make(chan struct{}, apDeliveryConcurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j apDeliveryJob) {
			defer wg.Done()
			defer func() { <-sem }()

			sendErr := s.deliverAPActivity(j.userID, j.inboxURL, j.activity)
			if sendErr == nil {
				s.db.Exec(`DELETE FROM ap_delivery_queue WHERE id = $1`, j.id)
				return
			}
			givingUp := j.attempts+1 >= maxDeliveryAttempts
			s.db.Exec(`
				UPDATE ap_delivery_queue
				SET attempts = attempts + 1,
				    last_error = $1,
				    next_attempt = NOW() + (LEAST(POWER(2, attempts), $2) * INTERVAL '1 minute'),
				    dead_at = CASE WHEN $3 THEN NOW() ELSE dead_at END
				WHERE id = $4
			`, sendErr.Error(), deliveryBackoffCapMinutes, givingUp, j.id)

			// AGORA-338: this queue recorded failures to last_error and logged
			// nothing, so a delivery path failing every time looked exactly like
			// one with nothing to send. AGORA-325 closed that on the legacy queue;
			// this is the same gap on the queue that now carries everything,
			// including friend requests and friends-only posts.
			//
			// First failure and final abandonment only. A peer down for a day would
			// otherwise produce a line per activity per retry, and the noise is what
			// makes a log stop being read.
			switch {
			case j.attempts == 0:
				log.Printf("federation: ap delivery to %s failed (first attempt): %v", j.inboxURL, sendErr)
			case givingUp:
				log.Printf("federation: giving up on ap delivery to %s after %d attempts, last error: %v",
					j.inboxURL, j.attempts+1, sendErr)
			}
		}(j)
	}
	wg.Wait()
}

func (s *Service) deliverAPActivity(userID, inboxURL string, activity []byte) error {
	var username, pubPEM, privPEM string
	if err := s.db.QueryRow(`
		SELECT username, federation_public_key, federation_private_key FROM users WHERE id = $1
	`, userID).Scan(&username, &pubPEM, &privPEM); err != nil {
		return err
	}

	_, _, privKey, err := s.getOrCreateUserKeyPair(userID, pubPEM, privPEM)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, inboxURL, bytes.NewReader(activity))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")

	if err := signRequest(req, s.actorKeyID(username), privKey, activity); err != nil {
		return err
	}

	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("remote inbox returned %d", resp.StatusCode)
	}
	return nil
}

// ── Instance actor delivery queue (AGORA-220) ─────────────────────────────────
//
// Mirrors enqueuePageAPDelivery/drainPageAPQueue/deliverPageAPActivity —
// this codebase's established answer to "a second kind of actor needs its
// own delivery pipeline" is to duplicate the queue, not parameterize the
// existing one (see deliverAPActivity/deliverPageAPActivity above).

func (s *Service) enqueueInstanceAPDelivery(inboxURL string, activity any) {
	payload, err := json.Marshal(activity)
	if err != nil {
		return
	}
	s.db.Exec(`
		INSERT INTO instance_ap_delivery_queue (inbox_url, activity, next_attempt)
		VALUES ($1, $2, NOW())
	`, inboxURL, string(payload))
}

func (s *Service) drainInstanceAPQueue() {
	rows, err := s.db.Query(`
		UPDATE instance_ap_delivery_queue
		SET next_attempt = NOW() + $1
		WHERE id IN (
			SELECT id FROM instance_ap_delivery_queue
			WHERE dead_at IS NULL AND attempts < $2 AND next_attempt <= NOW()
			ORDER BY next_attempt ASC
			LIMIT 20
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, inbox_url, activity, attempts
	`, apDeliveryClaimLease, maxDeliveryAttempts)
	if err != nil {
		return
	}
	defer rows.Close()

	type instanceJob struct {
		id, inboxURL string
		activity     []byte
		attempts     int
	}
	var jobs []instanceJob
	for rows.Next() {
		var j instanceJob
		if rows.Scan(&j.id, &j.inboxURL, &j.activity, &j.attempts) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()

	sem := make(chan struct{}, apDeliveryConcurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j instanceJob) {
			defer wg.Done()
			defer func() { <-sem }()

			sendErr := s.deliverInstanceAPActivity(j.inboxURL, j.activity)
			if sendErr == nil {
				s.db.Exec(`DELETE FROM instance_ap_delivery_queue WHERE id = $1`, j.id)
				return
			}
			givingUp := j.attempts+1 >= maxDeliveryAttempts
			s.db.Exec(`
				UPDATE instance_ap_delivery_queue
				SET attempts = attempts + 1,
				    last_error = $1,
				    next_attempt = NOW() + (LEAST(POWER(2, attempts), $2) * INTERVAL '1 minute'),
				    dead_at = CASE WHEN $3 THEN NOW() ELSE dead_at END
				WHERE id = $4
			`, sendErr.Error(), deliveryBackoffCapMinutes, givingUp, j.id)
		}(j)
	}
	wg.Wait()
}

func (s *Service) deliverInstanceAPActivity(inboxURL string, activity []byte) error {
	_, _, privKey, err := s.getOrCreateInstanceKeyPair()
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, inboxURL, bytes.NewReader(activity))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")

	if err := signRequest(req, s.instanceActorKeyID(), privKey, activity); err != nil {
		return err
	}

	resp, err := fedHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("remote inbox returned %d", resp.StatusCode)
	}
	return nil
}
