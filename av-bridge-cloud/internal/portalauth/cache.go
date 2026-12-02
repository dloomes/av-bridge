package portalauth

import (
	"crypto/sha256"
	"sync"
	"time"
)

// CachingResolver remembers successful resolutions for a short time so
// high-volume read routes (map tiles: dozens of requests per pan) don't run
// the session → roles query, or a display link's lookup, on every request.
//
// Trade-off, by design: a session that is signed out, revoked or loses a
// role keeps working on the routes using this resolver for up to TTL. It is
// only wired onto routes that serve non-sensitive, read-only data (the
// /api/v1/maps routes); everything else resolves every request.
//
// Only successes are cached, keyed on SHA-256 of the token (the raw token
// is never held). The cache holds at most max entries; when full, expired
// entries are swept and, if still full, the entry closest to expiry goes.
type CachingResolver struct {
	inner Resolver
	ttl   time.Duration
	max   int
	now   func() time.Time

	mu      sync.Mutex
	entries map[[32]byte]resolverCacheEntry
}

type resolverCacheEntry struct {
	p       Principal
	expires time.Time
}

// NewCachingResolver wraps inner. ttl is the revocation lag the caller
// accepts; max bounds memory.
func NewCachingResolver(inner Resolver, ttl time.Duration, max int) *CachingResolver {
	if max < 1 {
		max = 1
	}
	return &CachingResolver{inner: inner, ttl: ttl, max: max, now: time.Now, entries: map[[32]byte]resolverCacheEntry{}}
}

func (c *CachingResolver) Resolve(token string) (Principal, bool) {
	key := sha256.Sum256([]byte(token))
	now := c.now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if now.Before(e.expires) {
			c.mu.Unlock()
			return e.p, true
		}
		delete(c.entries, key)
	}
	c.mu.Unlock()

	p, ok := c.inner.Resolve(token)
	if !ok {
		return Principal{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		c.evictLocked(now)
	}
	c.entries[key] = resolverCacheEntry{p: p, expires: now.Add(c.ttl)}
	return p, true
}

// evictLocked drops expired entries, then (if still full) the one that
// expires soonest. Called only when full, so the sweep is amortised.
func (c *CachingResolver) evictLocked(now time.Time) {
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	for len(c.entries) >= c.max {
		var oldest [32]byte
		var at time.Time
		first := true
		for k, e := range c.entries {
			if first || e.expires.Before(at) {
				oldest, at, first = k, e.expires, false
			}
		}
		delete(c.entries, oldest)
	}
}

// Len is the number of cached principals (tests).
func (c *CachingResolver) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
