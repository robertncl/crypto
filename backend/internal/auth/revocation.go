package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RevocationStore persists revoked sessions so a logout survives a restart.
type RevocationStore interface {
	// RevokeSession records a session as revoked until expires (unix seconds),
	// after which its token is dead anyway and the record may be dropped.
	RevokeSession(key string, expires int64) error
	// RevokedSessions returns the sessions still revoked at now, with their expiry.
	RevokedSessions(now int64) (map[string]int64, error)
}

// revocations is the in-memory copy every token check consults.
type revocations struct {
	mu    sync.RWMutex
	byKey map[string]int64 // session key -> token expiry, unix seconds
	store RevocationStore  // nil keeps revocations in memory only
}

// UseRevocations loads the sessions revoked earlier and persists new ones to st.
// Call it once, before serving requests.
func (m *Manager) UseRevocations(st RevocationStore) error {
	revoked, err := st.RevokedSessions(time.Now().Unix())
	if err != nil {
		return err
	}
	m.revoked.mu.Lock()
	defer m.revoked.mu.Unlock()
	m.revoked.store, m.revoked.byKey = st, revoked
	return nil
}

// SessionKey identifies the session a token belongs to without revealing the
// token. It covers only the signed part: the signature's base64 has spare bits,
// so the same token can be written in more than one way and a hash of the whole
// string could be dodged.
func SessionKey(token string) string {
	signed := token
	if i := strings.LastIndexByte(token, '.'); i >= 0 {
		signed = token[:i]
	}
	sum := sha256.Sum256([]byte(signed))
	return hex.EncodeToString(sum[:])
}

// Revoke ends the session of a valid token: every later check of it fails. The
// revocation is saved first, so a reported success also holds after a restart.
func (m *Manager) Revoke(token string) error {
	_, _, expires, err := m.ParseWithExpiry(token)
	if err != nil {
		return err
	}
	key, exp := SessionKey(token), expires.Unix()
	r := &m.revoked
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.store != nil {
		if err := r.store.RevokeSession(key, exp); err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	for k, e := range r.byKey { // forget sessions that have expired by themselves
		if e < now {
			delete(r.byKey, k)
		}
	}
	r.byKey[key] = exp
	return nil
}

// Revoked reports whether the session with this key has been revoked.
func (m *Manager) Revoked(key string) bool {
	m.revoked.mu.RLock()
	defer m.revoked.mu.RUnlock()
	_, ok := m.revoked.byKey[key]
	return ok
}

// BearerToken returns the token from the Authorization header, or "".
func BearerToken(r *http.Request) string { return bearer(r) }
