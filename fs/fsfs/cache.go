package fsfs

import (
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

// Cache is a bounded, concurrency-safe set of FSFS read caches that may be
// shared across multiple *FS handles opened with OpenWithCache.
type Cache struct {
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

// Charge immutable entries by estimated retained bytes, including fixed
// overhead so even tiny revisions have a bounded entry count.
type readCache[K comparable, V any] struct {
	mu           sync.Mutex
	head, tail   *cacheEntry[K, V]
	entries      map[K]*cacheEntry[K, V]
	used, budget int
}

type cacheEntry[K comparable, V any] struct {
	prev, next *cacheEntry[K, V]
	key        K
	value      V
	cost       int
}

func (c *readCache[K, V]) pushFront(e *cacheEntry[K, V]) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *readCache[K, V]) unlink(e *cacheEntry[K, V]) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (c *readCache[K, V]) get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		if e != c.head {
			c.unlink(e)
			c.pushFront(e)
		}
		return e.value, true
	}
	var zero V
	return zero, false
}

func (c *readCache[K, V]) put(key K, value V, cost int) {
	if cost <= 0 || cost > c.budget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[K]*cacheEntry[K, V])
	}
	if e := c.entries[key]; e != nil {
		c.used -= e.cost
		c.unlink(e)
	}
	entry := &cacheEntry[K, V]{key: key, value: value, cost: cost}
	c.pushFront(entry)
	c.entries[key] = entry
	c.used += cost
	for c.used > c.budget && c.tail != nil {
		old := c.tail
		c.unlink(old)
		delete(c.entries, old.key)
		c.used -= old.cost
	}
}
