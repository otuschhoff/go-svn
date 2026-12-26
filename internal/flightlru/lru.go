// Package flightlru provides a concurrency-safe, cost-bounded generic LRU shard
// with singleflight cache-miss coalescing.
package flightlru

import (
	"context"
	"errors"
	"sync"
)

// ErrAborted is returned to coalesced waiters when the leader goroutine panics or exits early.
var ErrAborted = errors.New("cache load aborted")

type entry[K comparable, V any] struct {
	prev, next *entry[K, V]
	key        K
	value      V
	cost       int
}

type inflightCall[V any] struct {
	done chan struct{}
	val  V
	err  error
}

// Shard is a mutex-guarded LRU cache with singleflight miss coalescing.
// Its zero value is ready for concurrent use.
type Shard[K comparable, V any] struct {
	mu         sync.Mutex
	head, tail *entry[K, V]
	entries    map[K]*entry[K, V]
	inflight   map[K]*inflightCall[V]
	used       int
}

// Get looks up key and promotes it to most-recently-used on a hit.
func (s *Shard[K, V]) Get(key K) (V, bool) {
	if s == nil {
		var zero V
		return zero, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil {
		if e != s.head {
			s.unlink(e)
			s.pushFront(e)
		}
		return e.value, true
	}
	var zero V
	return zero, false
}

// Put inserts or updates key when 0 < cost <= budget and evicts tail entries to stay within budget.
func (s *Shard[K, V]) Put(key K, val V, cost, budget int) {
	if s == nil || cost <= 0 || cost > budget {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeLocked(key, val, cost, budget)
}

// Remove deletes key if present.
func (s *Shard[K, V]) Remove(key K) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil {
		s.unlink(e)
		delete(s.entries, key)
		s.used -= e.cost
	}
}

// Used returns total retained cost in this shard.
func (s *Shard[K, V]) Used() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Len returns the number of cached entries in this shard.
func (s *Shard[K, V]) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Do returns a cached value or coalesces concurrent misses for key into one load call.
func (s *Shard[K, V]) Do(key K, budget int, load func() (V, int, error)) (V, error) {
	return s.DoContext(context.Background(), key, budget, load)
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// DoContext returns a cached value or coalesces concurrent misses while allowing waiters to respect ctx cancellation.
func (s *Shard[K, V]) DoContext(ctx context.Context, key K, budget int, load func() (V, int, error)) (V, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}
	if s == nil {
		if load == nil {
			var zero V
			return zero, ErrAborted
		}
		val, _, err := load()
		return val, err
	}
	s.mu.Lock()
	if e := s.entries[key]; e != nil {
		if e != s.head {
			s.unlink(e)
			s.pushFront(e)
		}
		val := e.value
		s.mu.Unlock()
		return val, nil
	}
	if call := s.inflight[key]; call != nil {
		s.mu.Unlock()
		return waitInflight(ctx, call)
	}
	if load == nil {
		s.mu.Unlock()
		var zero V
		return zero, ErrAborted
	}
	if s.inflight == nil {
		s.inflight = make(map[K]*inflightCall[V])
	}
	call := &inflightCall[V]{done: make(chan struct{})}
	s.inflight[key] = call
	s.mu.Unlock()

	var cost int
	completed := false
	defer func() {
		s.mu.Lock()
		delete(s.inflight, key)
		if !completed {
			var zero V
			call.val = zero
			call.err = ErrAborted
		} else if call.err == nil && cost > 0 && cost <= budget {
			s.storeLocked(key, call.val, cost, budget)
		}
		s.mu.Unlock()
		close(call.done)
	}()

	call.val, cost, call.err = load()
	completed = true
	return call.val, call.err
}

func waitInflight[V any](ctx context.Context, call *inflightCall[V]) (V, error) {
	if ctx.Done() == nil {
		<-call.done
		return call.val, call.err
	}
	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}
}

func (s *Shard[K, V]) storeLocked(key K, val V, cost, budget int) {
	if s.entries == nil {
		s.entries = make(map[K]*entry[K, V])
	}
	existing := s.entries[key]
	if existing != nil {
		s.used -= existing.cost
		s.unlink(existing)
	}
	// Compare via subtraction to avoid signed integer overflow when budget is near math.MaxInt.
	for cost > budget-s.used && s.tail != nil {
		old := s.tail
		s.unlink(old)
		delete(s.entries, old.key)
		s.used -= old.cost
	}
	if existing != nil {
		existing.value = val
		existing.cost = cost
		s.pushFront(existing)
		s.used += cost
		return
	}
	e := &entry[K, V]{key: key, value: val, cost: cost}
	s.pushFront(e)
	s.entries[key] = e
	s.used += cost
}

func (s *Shard[K, V]) pushFront(e *entry[K, V]) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

func (s *Shard[K, V]) unlink(e *entry[K, V]) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev, e.next = nil, nil
}
