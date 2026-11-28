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

	mu       sync.Mutex
	entries  map[Sandbox]cacheEntry
	inflight map[Sandbox]*resolveCall
	// epoch counts Forget and ForgetAll calls. A lookup that started
	// before one does not store its answer: it may predate a revocation.
	epoch uint64
}

type cacheEntry struct {
	grant   *Grant // nil means "no grant"
	expires time.Time
}

// resolveCall is a lookup in flight, shared by everyone asking for the same
// sandbox meanwhile.
type resolveCall struct {
	done  chan struct{}
	grant *Grant
	err   error
}

// NewCachedResolver wraps inner so that each sandbox's grant is fetched at
// most once per ttl. "No grant" answers are cached for the shorter of ttl
// and five seconds; other errors are never cached. Concurrent misses for the
// same sandbox share one lookup. A ttl of zero or less turns caching off.
//
// The ttl is the revocation delay: a revoked grant keeps working for up to
// ttl after inner stops returning it. Seconds, not minutes, is the intended
// range. Because the same *Grant is handed out until it expires, its CA's
// leaf-certificate cache is reused across requests.
func NewCachedResolver(inner GrantResolver, ttl time.Duration) *CachedResolver {
	return &CachedResolver{inner: inner, ttl: ttl, now: time.Now, entries: map[Sandbox]cacheEntry{}, inflight: map[Sandbox]*resolveCall{}}
}

// Resolve implements GrantResolver.
func (c *CachedResolver) Resolve(ctx context.Context, sandbox Sandbox) (*Grant, error) {
	if c.ttl <= 0 {
		return c.fetch(ctx, sandbox)
	}
	for {
		c.mu.Lock()
		if e, ok := c.entries[sandbox]; ok && c.now().Before(e.expires) {
			c.mu.Unlock()
			if e.grant == nil {
				return nil, ErrNoGrant
			}
			return e.grant, nil
		}
		if call, ok := c.inflight[sandbox]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// The leader's own cancellation is not an answer for us.
			if call.err != nil && ctx.Err() == nil && (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) {
				continue
			}
			return call.grant, call.err
		}
		call := &resolveCall{done: make(chan struct{})}
		c.inflight[sandbox] = call
		epoch := c.epoch
		c.mu.Unlock()

		call.grant, call.err = c.fetch(ctx, sandbox)
		now := c.now()
		c.mu.Lock()
		if c.inflight[sandbox] == call {
			delete(c.inflight, sandbox)
		}
		if c.epoch == epoch {
			switch {
			case call.err == nil:
				c.store(sandbox, cacheEntry{grant: call.grant, expires: now.Add(c.ttl)}, now)
			case errors.Is(call.err, ErrNoGrant):
				c.store(sandbox, cacheEntry{expires: now.Add(min(c.ttl, negativeCacheTTL))}, now)
			}
		}
		c.mu.Unlock()
		close(call.done)
		return call.grant, call.err
	}
}

func (c *CachedResolver) fetch(ctx context.Context, sandbox Sandbox) (*Grant, error) {
	g, err := c.inner.Resolve(ctx, sandbox)
	switch {
	case err != nil:
		return nil, err
	case g == nil:
		return nil, errors.New("egress: resolver returned neither a grant nor an error")
	}
	return g, nil
}

// Forget drops the cached answer for a sandbox, so the next Resolve asks the
// inner resolver. Call it when a grant is revoked in the same process. A
// lookup already in flight does not put its possibly stale answer back.
func (c *CachedResolver) Forget(sandbox Sandbox) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	delete(c.entries, sandbox)
	// Callers waiting on a lookup that started before the revocation get
	// a fresh one of their own.
	delete(c.inflight, sandbox)
}

// ForgetAll drops every cached answer. A control plane in the same process
// calls it when a secret's value changes, so a rotation reaches running
// sandboxes at their next request instead of after the TTL.
func (c *CachedResolver) ForgetAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	clear(c.entries)
	clear(c.inflight)
}

// store adds an entry, keeping the cache bounded. The caller holds c.mu.
func (c *CachedResolver) store(sandbox Sandbox, e cacheEntry, now time.Time) {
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
