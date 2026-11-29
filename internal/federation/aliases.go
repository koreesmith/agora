package federation

import (
	"log"
	"strings"
)

// AGORA-465: account aliases, the first half of a Fediverse move. A member
// lists the accounts that are also theirs (a Mastodon account they are moving
// in from, say), Agora publishes them as alsoKnownAs on the actor, and a
// server will only move its followers to an account that names the old one.

// AliasError is a reason an alias was refused that is safe to show the member
// as it stands. Anything else that goes wrong (a network failure, say) is not,
// and callers should log it and show a generic message.
type AliasError struct{ Msg string }

func (e *AliasError) Error() string { return e.Msg }

// aliasURLs returns the actor URLs a local user has listed as their own, oldest
// first. A failed read yields nothing rather than an error: the actor document
// is served to every remote server and must not break over an optional field.
func (s *Service) aliasURLs(userID string) []string {
	rows, err := s.db.Query(`SELECT actor_url FROM user_aliases WHERE user_id = $1 ORDER BY created_at, actor_url`, userID)
	if err != nil {
		log.Printf("federation: reading aliases for %s: %v", userID, err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			log.Printf("federation: scanning an alias for %s: %v", userID, err)
			return nil
		}
		out = append(out, u)
	}
	return out
}

// LookupAliasTarget turns a handle the member typed (@name@host or name@host)
// into the actor URL it points at, and checks that it really is a person's
// account. It returns the actor URL and the handle in its canonical form.
//
// Every request goes through fedHTTPClient, so a host that resolves to a
// private address is refused, and the actor fetch is signed as the member so a
// server that requires authorized fetch still answers.
func (s *Service) LookupAliasTarget(userID, typed string) (actorURL, handle string, err error) {
	name, host, ok := splitAliasHandle(typed)
	if !ok {
		return "", "", &AliasError{"Enter the account as name@server, for example you@mastodon.social."}
	}

	actorURL, err = resolveActorURLViaWebFinger(name, host)
	if err != nil {
		log.Printf("federation: alias lookup of %s@%s: %v", name, host, err)
		return "", "", &AliasError{"Could not find " + name + "@" + host + ". Check the spelling and that the server is online."}
	}

	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		return "", "", err
	}
	if actorURL == s.actorURL(username) {
		return "", "", &AliasError{"That is this account. Enter the other account you are moving from."}
	}

	profile, err := s.fetchActorProfileSigned(userID, actorURL)
	if err != nil {
		log.Printf("federation: alias actor fetch %s: %v", actorURL, err)
		return "", "", &AliasError{"Found " + name + "@" + host + " but could not read its profile."}
	}
	if profile.Type != "Person" {
		return "", "", &AliasError{name + "@" + host + " is not a person's account, so it cannot be an alias."}
	}

	if profile.PreferredUsername != "" {
		name = profile.PreferredUsername
	}
	return actorURL, name + "@" + host, nil
}

// splitAliasHandle accepts "@name@host" or "name@host" and returns the parts,
// lower-casing the host. It is strict about shape so nothing the member types
// can reach the URL the lookup builds; the name is escaped by the WebFinger
// call and the host is checked there too.
func splitAliasHandle(typed string) (name, host string, ok bool) {
	h := strings.TrimPrefix(strings.TrimSpace(typed), "@")
	parts := strings.Split(h, "@")
	if len(parts) != 2 {
		return "", "", false
	}
	name, host = parts[0], strings.ToLower(parts[1])
	if name == "" || host == "" || len(name) > 256 || strings.ContainsAny(name, " \t\r\n/\\?#") {
		return "", "", false
	}
	if !isValidInstanceHost(host) || (!strings.Contains(host, ".") && !strings.Contains(host, ":")) {
		return "", "", false
	}
	return name, host, true
}
