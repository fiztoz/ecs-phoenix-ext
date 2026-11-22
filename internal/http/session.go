package http

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// sessionStore maps active UI session identifiers to their expiry times.
// The ecs_ui_session cookie carries only the opaque id, never the configured
// credential, so a leaked cookie is revocable by expiry and does not expose
// the long-lived UI_TOKEN.
//
// The store is in-memory on purpose: deployment is single-replica
// (deploy/manifests/deployment.yaml, replicas: 1) and auth must keep working
// when the database is down. Tradeoff: sessions are lost on restart — a
// cookie issued before a restart no longer validates and the user
// re-authenticates via the Phoenix iframe hand-off (which re-issues a
// session) or the Authorization header. Header auth is stateless and
// unaffected. Multi-replica or restart-persistent sessions would need a
// shared store; that is a separate design.
type sessionStore struct {
	mu  sync.Mutex
	ttl time.Duration
	now func() time.Time // injectable clock for tests
	ids map[string]time.Time
}

func newSessionStore(ttl time.Duration) *sessionStore {
	return &sessionStore{ttl: ttl, now: time.Now, ids: make(map[string]time.Time)}
}

// issue creates a fresh opaque identifier from the cryptographic random
// source, records its expiry, and returns it hex-rendered. Expired entries
// are purged opportunistically so the map cannot grow without bound.
func (st *sessionStore) issue() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	for k, exp := range st.ids {
		if !now.Before(exp) {
			delete(st.ids, k)
		}
	}
	st.ids[id] = now.Add(st.ttl)
	return id, nil
}

// valid reports whether id names an active session. Absent or expired ids
// return false; an expired entry is deleted.
func (st *sessionStore) valid(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	exp, ok := st.ids[id]
	if !ok {
		return false
	}
	if !st.now().Before(exp) {
		delete(st.ids, id)
		return false
	}
	return true
}
