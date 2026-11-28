package egress

import (
	"context"
	"errors"
	"sync"
	"time"
)

// MemoryResolver is a GrantResolver backed by a map, for tests, local
// development and single-process installs. It is safe for concurrent use.
// The zero value is not usable; call NewMemoryResolver.
type MemoryResolver struct {
	mu     sync.RWMutex
	grants map[string]*Grant
}

// NewMemoryResolver returns an empty MemoryResolver.
func NewMemoryResolver() *MemoryResolver {
	return &MemoryResolver{grants: map[string]*Grant{}}
}

// Set stores the grant of a sandbox, replacing any previous one. The grant
// must not be modified afterwards.
func (m *MemoryResolver) Set(sandboxID string, g *Grant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants[sandboxID] = g
}

// Delete revokes the grant of a sandbox.
func (m *MemoryResolver) Delete(sandboxID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.grants, sandboxID)
}

// Resolve implements GrantResolver. Grants are keyed by sandbox ID alone.
func (m *MemoryResolver) Resolve(_ context.Context, sandbox Sandbox) (*Grant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.grants[sandbox.ID]
	if !ok {
		return nil, ErrNoGrant
	}
	return g, nil
}

const (
	// negativeCacheTTL bounds how long "no grant" is remembered, so a
	// sandbox that races its own grant creation recovers quickly.
	negativeCacheTTL = 5 * time.Second
	// maxCachedGrants bounds the cache.
	maxCachedGrants = 10000
)

// CachedResolver caches the answers of another GrantResolver for a short
// time. See NewCachedResolver.
type CachedResolver struct {
	inner GrantResolver
	ttl   time.Duration
	now   func() time.Time

	mu      sync.Mutex
	entries map[Sandbox]cacheEntry
}

type cacheEntry struct {
	grant   *Grant // nil means "no grant"
	expires time.Time
}

// NewCachedResolver wraps inner so that each sandbox's grant is fetched at
// most once per ttl. "No grant" answers are cached for the shorter of ttl
// and five seconds; other errors are never cached.
//
// The ttl is the revocation delay: a revoked grant keeps working for up to
// ttl after inner stops returning it. Seconds, not minutes, is the intended
// range. Because the same *Grant is handed out until it expires, its CA's
// leaf-certificate cache is reused across requests.
func NewCachedResolver(inner GrantResolver, ttl time.Duration) *CachedResolver {
	return &CachedResolver{inner: inner, ttl: ttl, now: time.Now, entries: map[Sandbox]cacheEntry{}}
}

// Resolve implements GrantResolver.
func (c *CachedResolver) Resolve(ctx context.Context, sandbox Sandbox) (*Grant, error) {
	now := c.now()
	c.mu.Lock()
	e, ok := c.entries[sandbox]
	c.mu.Unlock()
	if ok && now.Before(e.expires) {
		if e.grant == nil {
			return nil, ErrNoGrant
		}
		return e.grant, nil
	}
	g, err := c.inner.Resolve(ctx, sandbox)
	switch {
	case errors.Is(err, ErrNoGrant):
		c.store(sandbox, cacheEntry{expires: now.Add(min(c.ttl, negativeCacheTTL))}, now)
		return nil, err
	case err != nil:
		return nil, err
	case g == nil:
		return nil, errors.New("egress: resolver returned neither a grant nor an error")
	}
	c.store(sandbox, cacheEntry{grant: g, expires: now.Add(c.ttl)}, now)
	return g, nil
}

// Forget drops the cached answer for a sandbox, so the next Resolve asks the
// inner resolver. Call it when a grant is revoked in the same process.
func (c *CachedResolver) Forget(sandbox Sandbox) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, sandbox)
}

// ForgetAll drops every cached answer. A control plane in the same process
// calls it when a secret's value changes, so a rotation reaches running
// sandboxes at their next request instead of after the TTL.
func (c *CachedResolver) ForgetAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}

func (c *CachedResolver) store(sandbox Sandbox, e cacheEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[sandbox]; !exists && len(c.entries) >= maxCachedGrants {
		for k, old := range c.entries {
			if !now.Before(old.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxCachedGrants {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[sandbox] = e
}
