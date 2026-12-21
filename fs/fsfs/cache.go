package fsfs

import (
	"hash/maphash"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

// CacheConfig controls an FSFS read cache. Size is in MiB.
type CacheConfig struct {
	Size                                                int
	TxDeltas, Fulltexts, NodeProps, RevProps, BlockRead bool
}

// DefaultCacheConfig matches svnserve.c:292-341,746-750 and cache_config.c:43.
func DefaultCacheConfig() CacheConfig {
	return CacheConfig{Size: 16, TxDeltas: true, Fulltexts: true, NodeProps: true}
}

const repoMetaCacheBudget = 64 << 10

// Cache is a bounded, concurrency-safe set of FSFS read caches that may be
// shared across multiple *FS handles opened with OpenWithCache.
type Cache struct {
	repos       readCache[string, cachedRepoMeta]
	headers     readCache[string, *l2pHeader]
	pages       readCache[pageKey, []int64]
	directories readCache[repKey, map[string]directoryEntry]
	nodes       readCache[pageKey, NodeRevision]
	deltas      readCache[pageKey, []byte]
	texts       readCache[repKey, []byte]
	props       readCache[repKey, svn.Props]
	revprops    readCache[string, propPack]
	blocks      readCache[pageKey, []byte]
}

type repKey struct {
	repo string
	rep  Representation
}

func (k repKey) cost() int { return 512 + len(k.repo) + len(k.rep.Uniquifier) }

// NewCache allocates a bounded FSFS cache for cfg. Zero Size selects smaller
// on-demand caches.
func NewCache(cfg CacheConfig) *Cache {
	size := cfg.Size
	if size <= 0 {
		size = 4
	}
	// Separate LRUs keep sequential text reads from evicting indexes and nodes
	// (libsvn_fs_fs/caching.c:442,474,519,534,628,681).
	c := new(Cache)
	c.repos.budget = repoMetaCacheBudget
	unit := min(size, int(^uint(0)>>1)>>20) << 20 / 16
	c.headers.budget = 2 * unit
	c.pages.budget = unit
	c.directories.budget = 3 * unit

	if cfg.TxDeltas {
		c.deltas.budget = 3 * unit
	}
	if cfg.Fulltexts {
		c.texts.budget = 2 * unit
	}
	if cfg.NodeProps {
		c.props.budget = unit
	}
	if cfg.RevProps {
		c.revprops.budget = unit
	}
	if cfg.BlockRead {
		c.blocks.budget = unit
	}
	c.nodes.budget = 10*unit - c.deltas.budget - c.texts.budget - c.props.budget - c.revprops.budget - c.blocks.budget
	return c
}

const (
	cacheShards        = 16
	cacheMediumShards  = 4
	minShardBudgetSize = 256 << 10
)

// Charge immutable entries by estimated retained bytes, including fixed
// overhead so even tiny revisions have a bounded entry count. Sharded across
// cacheShards buckets to avoid mutex contention under concurrent checkouts.
type readCache[K comparable, V any] struct {
	budget   int
	seedOnce sync.Once
	seed     maphash.Seed
	shards   [cacheShards]cacheShard[K, V]
}

type cacheShard[K comparable, V any] struct {
	mu         sync.Mutex
	head, tail *cacheEntry[K, V]
	entries    map[K]*cacheEntry[K, V]
	used       int
}

type cacheEntry[K comparable, V any] struct {
	prev, next *cacheEntry[K, V]
	key        K
	value      V
	cost       int
}

func (c *readCache[K, V]) shardSpec() (uint64, int) {
	switch {
	case c.budget >= cacheShards*minShardBudgetSize:
		return cacheShards - 1, c.budget / cacheShards
	case c.budget >= cacheMediumShards*minShardBudgetSize:
		return cacheMediumShards - 1, c.budget / cacheMediumShards
	default:
		return 0, c.budget
	}
}

func (c *readCache[K, V]) shardFor(key K) (*cacheShard[K, V], int) {
	mask, shardBudget := c.shardSpec()
	if mask == 0 {
		return &c.shards[0], shardBudget
	}
	c.seedOnce.Do(func() { c.seed = maphash.MakeSeed() })
	idx := maphash.Comparable(c.seed, key) & mask
	return &c.shards[idx], shardBudget
}

func (c *readCache[K, V]) usedBytes() int {
	total := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		total += s.used
		s.mu.Unlock()
	}
	return total
}

func (c *readCache[K, V]) entryCount() int {
	total := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		total += len(s.entries)
		s.mu.Unlock()
	}
	return total
}

func (s *cacheShard[K, V]) pushFront(e *cacheEntry[K, V]) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

func (s *cacheShard[K, V]) unlink(e *cacheEntry[K, V]) {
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

func (c *readCache[K, V]) get(key K) (V, bool) {
	s, _ := c.shardFor(key)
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

func (c *readCache[K, V]) put(key K, value V, cost int) {
	s, shardBudget := c.shardFor(key)
	if cost <= 0 || cost > shardBudget {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[K]*cacheEntry[K, V])
	}
	if e := s.entries[key]; e != nil {
		s.used -= e.cost
		s.unlink(e)
	}
	entry := &cacheEntry[K, V]{key: key, value: value, cost: cost}
	s.pushFront(entry)
	s.entries[key] = entry
	s.used += cost
	for s.used > shardBudget && s.tail != nil {
		old := s.tail
		s.unlink(old)
		delete(s.entries, old.key)
		s.used -= old.cost
	}
}

func (c *readCache[K, V]) remove(key K) {
	if c.budget <= 0 {
		return
	}
	s, _ := c.shardFor(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil {
		s.unlink(e)
		delete(s.entries, key)
		s.used -= e.cost
	}
}
