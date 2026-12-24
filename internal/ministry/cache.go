package ministry

import (
	"context"
	"sync"
	"time"
)

// defaultCacheMaxEntries triggers an expired-entry sweep on Set once the cache
// grows beyond this size, keeping long-running processes bounded.
const defaultCacheMaxEntries = 4096

// ttlEntry is a single cached value with an expiry timestamp.
type ttlEntry struct {
	value   any
	expires time.Time
}

// TTLCache is a goroutine-safe map with per-key TTL expiry.
// Values are stored as `any` so a single instance can host different return types.
type TTLCache struct {
	mu   sync.RWMutex
	data map[string]ttlEntry
	now  func() time.Time
}

// NewTTLCache returns an empty cache that uses time.Now as its clock.
func NewTTLCache() *TTLCache {
	return &TTLCache{
		data: make(map[string]ttlEntry),
		now:  time.Now,
	}
}

// Get returns the cached value if present and not expired. Expired entries are
// removed lazily so the map does not grow unbounded over time.
func (c *TTLCache) Get(key string) (any, bool) {
	c.mu.RLock()
	e, ok := c.data[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if c.now().After(e.expires) {
		c.mu.Lock()
		// Re-check under the write lock — another goroutine may have refreshed it.
		if e2, ok := c.data[key]; ok && c.now().After(e2.expires) {
			delete(c.data, key)
		}
		c.mu.Unlock()
		return nil, false
	}
	return e.value, true
}

// Set stores a value with the given TTL.
func (c *TTLCache) Set(key string, value any, ttl time.Duration) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.data) >= defaultCacheMaxEntries {
		for k, e := range c.data {
			if now.After(e.expires) {
				delete(c.data, k)
			}
		}
	}
	// The sweep may leave every entry live: evict the soonest-expiring one so the
	// cache never grows past its bound.
	if _, exists := c.data[key]; !exists {
		for len(c.data) >= defaultCacheMaxEntries {
			var victim string
			var victimExp time.Time
			first := true
			for k, e := range c.data {
				if first || e.expires.Before(victimExp) {
					victim, victimExp, first = k, e.expires, false
				}
			}
			if first {
				break
			}
			delete(c.data, victim)
		}
	}
	c.data[key] = ttlEntry{value: value, expires: now.Add(ttl)}
}

// Invalidate removes a single key (used by /admin/cache/flush).
func (c *TTLCache) Invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
}

// Flush clears every entry.
func (c *TTLCache) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = make(map[string]ttlEntry)
}

// singleflight collapses concurrent identical fetches into one upstream call.
type sfCall struct {
	wg  sync.WaitGroup
	val any
	err error
}

type singleflight struct {
	mu    sync.Mutex
	calls map[string]*sfCall
}

func newSingleflight() *singleflight {
	return &singleflight{calls: make(map[string]*sfCall)}
}

// Do runs fn at most once per concurrent key. Other callers wait for the
// in-flight result.
func (s *singleflight) Do(key string, fn func() (any, error)) (any, error) {
	s.mu.Lock()
	if c, ok := s.calls[key]; ok {
		s.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &sfCall{}
	c.wg.Add(1)
	s.calls[key] = c
	s.mu.Unlock()

	// Defer cleanup so a panic in fn() can't leave the WaitGroup held or the
	// key stuck in s.calls, which would deadlock every future caller for it.
	defer func() {
		s.mu.Lock()
		delete(s.calls, key)
		s.mu.Unlock()
		c.wg.Done()
	}()

	c.val, c.err = fn()

	return c.val, c.err
}

// ctxSFCall is a ref-counted, context-aware singleflight call. Each waiter can
// cancel independently without poisoning other waiters; the shared upstream
// call is cancelled only when the last waiter leaves.
type ctxSFCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	val     any
	err     error
}

type ctxSingleflight struct {
	mu    sync.Mutex
	calls map[string]*ctxSFCall
}

func newCtxSingleflight() *ctxSingleflight {
	return &ctxSingleflight{calls: make(map[string]*ctxSFCall)}
}

func (s *ctxSingleflight) Do(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	c, leader := s.calls[key]
	var runCtx context.Context
	if !leader {
		// Propagate request priority from the leader, detached from its cancel.
		base := context.Background()
		if p := PriorityFromContext(ctx); p != PriorityInteractive {
			base = WithPriority(base, p)
		}
		var cancel context.CancelFunc
		runCtx, cancel = context.WithCancel(base)
		c = &ctxSFCall{done: make(chan struct{}), cancel: cancel, waiters: 1}
		s.calls[key] = c
	} else {
		c.waiters++
	}
	s.mu.Unlock()

	if !leader {
		go func() {
			defer func() {
				c.cancel()
				s.mu.Lock()
				if s.calls[key] == c {
					delete(s.calls, key)
				}
				s.mu.Unlock()
				close(c.done)
			}()
			c.val, c.err = fn(runCtx)
		}()
	}

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		s.mu.Lock()
		c.waiters--
		last := c.waiters == 0
		if last {
			if s.calls[key] == c {
				delete(s.calls, key)
			}
		}
		s.mu.Unlock()
		if last {
			c.cancel()
		}
		return nil, ctx.Err()
	}
}
