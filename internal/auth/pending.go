package auth

import (
	"sync"
	"time"
)

// A sign-in between an authorize/login request and the provider's callback.
type flow struct {
	// App OAuth flow fields (browser == false).
	redirectURI   string
	state         string
	codeChallenge string

	// Browser OIDC flow fields (browser == true).
	browser    bool
	returnTo   string
	loginState string

	// Shared upstream OIDC fields.
	nonce    string
	verifier string
}

// An authorization code issued to the app, waiting to be exchanged.
type authCode struct {
	redirectURI   string
	codeChallenge string
}

type expiring[T any] struct {
	value     T
	expiresAt time.Time
}

// expiringMap holds short-lived single-use values. It is bounded because
// unauthenticated requests fill it.
type expiringMap[T any] struct {
	mu      sync.Mutex
	entries map[string]expiring[T]
	limit   int
	ttl     time.Duration
}

func newExpiringMap[T any](limit int, ttl time.Duration) *expiringMap[T] {
	return &expiringMap[T]{
		entries: make(map[string]expiring[T]),
		limit:   limit,
		ttl:     ttl,
	}
}

// put stores value under key. It reports false when the map is full.
func (m *expiringMap[T]) put(key string, value T, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.entries) >= m.limit {
		for k, e := range m.entries {
			if !now.Before(e.expiresAt) {
				delete(m.entries, k)
			}
		}
		if len(m.entries) >= m.limit {
			return false
		}
	}
	m.entries[key] = expiring[T]{value: value, expiresAt: now.Add(m.ttl)}
	return true
}

// peek reports whether key holds a value that has not expired, without
// consuming it, so a rejected attempt can offer the same value again.
func (m *expiringMap[T]) peek(key string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.entries[key]
	return ok && now.Before(e.expiresAt)
}

// take removes and returns the value under key, if it has not expired.
func (m *expiringMap[T]) take(key string, now time.Time) (T, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.entries[key]
	delete(m.entries, key)
	if !ok || !now.Before(e.expiresAt) {
		var zero T
		return zero, false
	}
	return e.value, true
}
