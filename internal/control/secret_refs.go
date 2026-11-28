package control

import (
	"context"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/keyring"
	"farstar.sh/farstar/internal/secretstore"
)

const (
	// defaultRefTTL is how long a value read from a secret store is used
	// before it is read again, when the store sets no TTL of its own. It
	// bounds how long a change in the store takes to reach sandboxes.
	defaultRefTTL = 60 * time.Second
	// maxRefTTL bounds a store's own TTL.
	maxRefTTL = time.Hour
	// refFetchTimeout bounds one read from a store on the proxy's request
	// path.
	refFetchTimeout = 5 * time.Second
	// maxCachedRefs and maxCachedStores bound the caches.
	maxCachedRefs   = 10000
	maxCachedStores = 4096
)

// sealerFor builds the sealer from a configured keyring, or from the single
// legacy key.
func sealerFor(ring *keyring.Keyring, legacyKey []byte) (*sealer, error) {
	if ring != nil {
		return &sealer{ring: ring}, nil
	}
	return newSealer(legacyKey)
}

// refCache holds values read from external secret stores, in memory only,
// and the opened stores (an AppRole store keeps its login token). Each
// value is read at most once per TTL; when it changes, the old value is kept
// for rotationGrace so the proxy can still scrub it.
type refCache struct {
	opts secretstore.Options
	now  func() time.Time
	open func(kind string, config, credentials []byte, opts secretstore.Options) (secretstore.Store, error)

	mu     sync.Mutex
	stores map[string]cachedStore
	values map[refKey]*refEntry
}

type cachedStore struct {
	updatedAt time.Time
	store     secretstore.Store
}

type refKey struct {
	store, path, key string
	version          int32
}

type refEntry struct {
	mu        sync.Mutex // one read per value at a time
	value     string
	version   string
	expires   time.Time
	prev      string
	prevUntil time.Time
}

func newRefCache(opts secretstore.Options) *refCache {
	return &refCache{
		opts: opts, now: time.Now, open: secretstore.Open,
		stores: map[string]cachedStore{}, values: map[refKey]*refEntry{},
	}
}

// storeFor returns the opened store for a row, reopening it when the row
// changed. creds decrypts the stored credentials.
func (c *refCache) storeFor(row storeRow, creds func() ([]byte, error)) (secretstore.Store, error) {
	c.mu.Lock()
	cs, ok := c.stores[row.ID]
	c.mu.Unlock()
	if ok && cs.updatedAt.Equal(row.UpdatedAt) {
		return cs.store, nil
	}
	plain, err := creds()
	if err != nil {
		return nil, err
	}
	st, err := c.open(row.Kind, row.Config, plain, c.opts)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.stores) >= maxCachedStores {
		clear(c.stores)
	}
	c.stores[row.ID] = cachedStore{updatedAt: row.UpdatedAt, store: st}
	return st, nil
}

// forgetStore drops a store and its values, after it was changed or deleted
// in this process.
func (c *refCache) forgetStore(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.stores, id)
	for k := range c.values {
		if k.store == id {
			delete(c.values, k)
		}
	}
}

// refValue is a value for the proxy.
type refValue struct {
	value   string
	version string
	retired []string
}

// get returns the value at ref in store row, from the cache while it is
// fresh. It fails closed: when the store cannot be read and the cached
// value has expired, the error is returned and no value.
func (c *refCache) get(ctx context.Context, row storeRow, ref secretstore.Ref, creds func() ([]byte, error)) (refValue, error) {
	ttl := row.CacheTTL
	if ttl <= 0 {
		ttl = defaultRefTTL
	}
	ttl = min(ttl, maxRefTTL)
	k := refKey{store: row.ID, path: ref.Path, key: ref.Key, version: int32(ref.Version)}

	c.mu.Lock()
	e := c.values[k]
	if e == nil {
		if len(c.values) >= maxCachedRefs {
			clear(c.values)
		}
		e = &refEntry{}
		c.values[k] = e
	}
	c.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	now := c.now()
	if e.value == "" || !now.Before(e.expires) {
		st, err := c.storeFor(row, creds)
		if err != nil {
			return refValue{}, err
		}
		rctx, cancel := context.WithTimeout(ctx, refFetchTimeout)
		v, err := st.Read(rctx, ref)
		cancel()
		if err != nil {
			// Fail closed: an expired value is not used, even if the
			// store is only briefly down.
			e.value, e.version = "", ""
			return refValue{}, err
		}
		if err := checkRefValue(v.Data); err != nil {
			e.value, e.version = "", ""
			return refValue{}, err
		}
		if e.value != "" && e.value != v.Data {
			e.prev, e.prevUntil = e.value, now.Add(rotationGrace)
		}
		e.value, e.version, e.expires = v.Data, v.Version, now.Add(ttl)
	}
	out := refValue{value: e.value, version: e.version}
	if e.prev != "" && now.Before(e.prevUntil) && e.prev != e.value {
		out.retired = []string{e.prev}
	}
	return out, nil
}

// checkRefValue applies the same rules to a value read from a store as to
// an inline one: it travels in a request header.
func checkRefValue(v string) error {
	switch {
	case v == "":
		return &secretstore.Error{Code: secretstore.CodeInvalid, Msg: "the value in the store is empty"}
	case len(v) > maxSecretValue:
		return &secretstore.Error{Code: secretstore.CodeInvalid, Msg: "the value in the store is longer than 64 KiB"}
	case strings.ContainsAny(v, "\r\n\x00"):
		return &secretstore.Error{Code: secretstore.CodeInvalid, Msg: "the value in the store contains CR, LF or NUL and cannot be sent in a header"}
	}
	return nil
}
