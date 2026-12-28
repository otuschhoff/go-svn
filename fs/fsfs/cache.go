package fsfs

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash/maphash"
	"sync"

	"github.com/otuschhoff/go-svn/internal/flightlru"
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

const (
	repoMetaCacheBudget      = 64 << 10
	cachedEntryBaseCost      = 512
	l2pHeaderBaseCost        = 512
	l2pHeaderSliceEntryCost  = 24
	cachedSliceEntryOverhead = 192
	manifestBaseCost         = 128
	manifestOffsetCost       = 8
	dirEntryCost             = 160
	maxLargeDirEntries       = 2
)

// Cache is a bounded, concurrency-safe set of FSFS read caches that may be
// shared across multiple *FS handles opened with OpenWithCache.
type Cache struct {
	repos       readCache[string, cachedRepoMeta]
	manifests   readCache[string, []int64]
	repBases    readCache[repBaseKey, cachedRepBase]
	headers     readCache[string, *l2pHeader]
	pages       readCache[pageKey, []int64]
	directories readCache[repKey, map[string]directoryEntry]
	largeDirs   flightlru.Shard[repKey, map[string]directoryEntry]
	nodes       readCache[pageKey, NodeRevision]
	deltas      readCache[pageKey, []byte]
	texts       readCache[repKey, []byte]
	props       readCache[repKey, svn.Props]
	revprops    readCache[[sha256.Size]byte, propPack]
	blocks      readCache[pageKey, []byte]
}

type repBaseKey struct {
	repo   string
	rev    svn.Revnum
	item   int64
	length int64
}

type cachedRepBase struct {
	hasBase bool
	base    Representation
}

type repKey struct {
	repo string
	rep  Representation
}

func (k repKey) cost() int { return cachedEntryBaseCost + len(k.repo) + len(k.rep.Uniquifier) }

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
	c.manifests.budget = repoMetaCacheBudget
	c.repBases.budget = repoMetaCacheBudget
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
	cacheShards              = 16
	cacheMediumShards        = 4
	minShardBudgetSize       = 256 << 10
	maxCanceledLeaderRetries = 2
)

// Charge immutable entries by estimated retained bytes, including fixed
// overhead so even tiny revisions have a bounded entry count. Sharded across
// cacheShards buckets to avoid mutex contention under concurrent checkouts.
type readCache[K comparable, V any] struct {
	budget   int
	seedOnce sync.Once
	seed     maphash.Seed
	shards   [cacheShards]flightlru.Shard[K, V]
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

func (c *readCache[K, V]) shardFor(key K) (*flightlru.Shard[K, V], int) {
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
		total += c.shards[i].Used()
	}
	return total
}

func (c *readCache[K, V]) entryCount() int {
	total := 0
	for i := range c.shards {
		total += c.shards[i].Len()
	}
	return total
}

func (c *readCache[K, V]) get(key K) (V, bool) {
	if c.budget <= 0 {
		var zero V
		return zero, false
	}
	s, _ := c.shardFor(key)
	return s.Get(key)
}

func (c *readCache[K, V]) put(key K, value V, cost int) {
	if c.budget <= 0 {
		return
	}
	s, shardBudget := c.shardFor(key)
	s.Put(key, value, cost, shardBudget)
}

func (c *readCache[K, V]) getOrLoad(ctx context.Context, key K, load func(context.Context) (V, int, error)) (V, error) {
	ctx = nonNilContext(ctx)
	if c.budget <= 0 {
		val, _, err := load(ctx)
		return val, err
	}
	s, shardBudget := c.shardFor(key)
	var val V
	var err error
	for range maxCanceledLeaderRetries + 1 {
		val, err = s.DoContext(ctx, key, shardBudget, func() (V, int, error) {
			return load(ctx)
		})
		if err == nil || ctx.Err() != nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
			return val, err
		}
	}
	// Final uncoalesced fallback if repeated replacement leaders were also canceled.
	retryVal, cost, retryErr := load(ctx)
	if retryErr == nil && cost > 0 && cost <= shardBudget {
		s.Put(key, retryVal, cost, shardBudget)
	}
	return retryVal, retryErr
}

func (c *readCache[K, V]) remove(key K) {
	if c.budget <= 0 {
		return
	}
	s, _ := c.shardFor(key)
	s.Remove(key)
}
