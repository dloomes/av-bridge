package maps

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// refresher holds a value loaded from storage (the tile archive header, the
// postcode index) and keeps it current without making requests wait on a
// lock or on storage:
//
//   - the first load runs once (singleflight) under its own timeout;
//     callers wait for it with their own context;
//   - once loaded, a stale value is served while a background reload runs;
//   - a failed reload keeps the last good value (never an error because a
//     refresh failed), and is retried after retry.
type refresher[T any] struct {
	ttl, retry, timeout time.Duration
	load                func(ctx context.Context, prev T) (T, error)

	sf singleflight.Group

	mu      sync.Mutex
	val     T
	have    bool
	at      time.Time // last successful load
	tried   time.Time // last attempt
	lastErr error
}

func newRefresher[T any](ttl, retry, timeout time.Duration, load func(context.Context, T) (T, error)) *refresher[T] {
	return &refresher[T]{ttl: ttl, retry: retry, timeout: timeout, load: load}
}

func (r *refresher[T]) get(ctx context.Context) (T, error) {
	now := time.Now()
	r.mu.Lock()
	val, have, at, tried, lastErr := r.val, r.have, r.at, r.tried, r.lastErr
	background := have && now.Sub(at) >= r.ttl && now.Sub(tried) >= r.retry
	if background {
		r.tried = now // one background reload at a time
	}
	r.mu.Unlock()

	if have {
		if background {
			go func() { _, _, _ = r.sf.Do("load", r.doLoad) }()
		}
		return val, nil
	}
	if !tried.IsZero() && now.Sub(tried) < r.retry && lastErr != nil {
		var zero T
		return zero, lastErr
	}
	return r.wait(ctx)
}

// reload forces a load (the stored value is known to be out of date) and
// waits for it with ctx. On failure the last good value stays in place.
func (r *refresher[T]) reload(ctx context.Context) (T, error) {
	return r.wait(ctx)
}

func (r *refresher[T]) wait(ctx context.Context) (T, error) {
	ch := r.sf.DoChan("load", r.doLoad)
	select {
	case res := <-ch:
		if res.Err != nil {
			var zero T
			return zero, res.Err
		}
		return res.Val.(T), nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (r *refresher[T]) doLoad() (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	r.mu.Lock()
	prev := r.val
	r.tried = time.Now()
	r.mu.Unlock()

	v, err := r.safeLoad(ctx, prev)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.lastErr = err
		return nil, err
	}
	r.val, r.have, r.at, r.lastErr = v, true, time.Now(), nil
	return v, nil
}

// safeLoad runs load, turning a panic (a corrupt file tripping a parser)
// into an error so a background reload can't take the process down.
func (r *refresher[T]) safeLoad(ctx context.Context, prev T) (v T, err error) {
	defer func() {
		if p := recover(); p != nil {
			var zero T
			v, err = zero, fmt.Errorf("maps: load panicked: %v", p)
		}
	}()
	return r.load(ctx, prev)
}

// lru is a size-bounded least-recently-used cache. Cost is caller-defined
// (directory entries here).
type lru[V any] struct {
	mu      sync.Mutex
	max     int
	cost    int
	order   *list.List // front = most recent
	entries map[string]*list.Element
}

type lruItem[V any] struct {
	key  string
	val  V
	cost int
}

func newLRU[V any](maxCost int) *lru[V] {
	return &lru[V]{max: maxCost, order: list.New(), entries: map[string]*list.Element{}}
}

func (c *lru[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.order.MoveToFront(el)
		return el.Value.(*lruItem[V]).val, true
	}
	var zero V
	return zero, false
}

func (c *lru[V]) put(key string, val V, cost int) {
	if cost < 1 {
		cost = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		it := el.Value.(*lruItem[V])
		c.cost += cost - it.cost
		it.val, it.cost = val, cost
		c.order.MoveToFront(el)
	} else {
		c.entries[key] = c.order.PushFront(&lruItem[V]{key: key, val: val, cost: cost})
		c.cost += cost
	}
	for c.cost > c.max && c.order.Len() > 1 {
		el := c.order.Back()
		it := el.Value.(*lruItem[V])
		c.order.Remove(el)
		delete(c.entries, it.key)
		c.cost -= it.cost
	}
}

func (c *lru[V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}
