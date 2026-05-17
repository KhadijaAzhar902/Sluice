package auth

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// CachedStore keeps recent lookups in memory so that the database is not on the hot
// path. Found keys are cached for ttl, unknown keys for negTTL (to blunt brute force
// against the database). Concurrent lookups of the same key share one query.
// Revocation is pushed through Invalidate (wired to a Redis channel by the gateway).
type CachedStore struct {
	inner  Store
	ttl    time.Duration
	negTTL time.Duration
	max    int
	now    func() time.Time

	mu      sync.RWMutex
	entries map[string]entry
	group   singleflight.Group
}

type entry struct {
	key     *Key // nil for a negative entry
	expires time.Time
}

// NewCachedStore wraps inner. max bounds the number of cached entries.
func NewCachedStore(inner Store, ttl, negTTL time.Duration, max int) *CachedStore {
	return &CachedStore{inner: inner, ttl: ttl, negTTL: negTTL, max: max, now: time.Now, entries: map[string]entry{}}
}

// Lookup implements Store.
func (c *CachedStore) Lookup(ctx context.Context, hash string) (*Key, error) {
	now := c.now()
	c.mu.RLock()
	e, ok := c.entries[hash]
	c.mu.RUnlock()
	if ok && now.Before(e.expires) {
		if e.key == nil {
			return nil, ErrNotFound
		}
		return e.key, nil
	}
	v, err, _ := c.group.Do(hash, func() (any, error) {
		k, err := c.inner.Lookup(ctx, hash)
		switch {
		case err == nil:
			c.put(hash, entry{key: k, expires: c.now().Add(c.ttl)})
		case errors.Is(err, ErrNotFound):
			c.put(hash, entry{expires: c.now().Add(c.negTTL)})
		}
		return k, err
	})
	if err != nil {
		return nil, err
	}
	return v.(*Key), nil
}

func (c *CachedStore) put(hash string, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		// Drop expired entries first; if still full, drop an arbitrary half.
		now := c.now()
		for h, old := range c.entries {
			if !now.Before(old.expires) {
				delete(c.entries, h)
			}
		}
		if len(c.entries) >= c.max {
			n := 0
			for h := range c.entries {
				delete(c.entries, h)
				if n++; n >= c.max/2 {
					break
				}
			}
		}
	}
	c.entries[hash] = e
}

// Invalidate forgets one key, or every key when hash is empty.
func (c *CachedStore) Invalidate(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hash == "" {
		c.entries = map[string]entry{}
		return
	}
	delete(c.entries, hash)
}
