package server

import (
	"context"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	repoPoolShardCount    = 16
	maxPooledReposPerSlot = 2 // per-shard LRU cap
	maxTotalPooledRepos   = 8 // process-wide cap: <= 8 * 16 = 128 cached rev/pack FDs
)

//nolint:gochecknoglobals // process-wide lazy default read cache and bounded open-repository pool
var (
	defaultCacheOnce = sync.OnceValue(func() *fsfs.Cache {
		return fsfs.NewCache(fsfs.DefaultCacheConfig())
	})
	poolHashSeed    = maphash.MakeSeed()
	sharedRepos     [repoPoolShardCount]repoPoolShard
	idlePooledRepos atomic.Int32
)

// DefaultCache returns the process-wide shared FSFS read cache used when
// [Locator.Cache] or [dav.Handler.Cache] is nil, avoiding per-request cache
// map allocations and preserving hot L2P/directory/noderev/header entries
// across requests.
func DefaultCache() *fsfs.Cache {
	return defaultCacheOnce()
}

type repoPoolKey struct {
	absDir string
	cache  *fsfs.Cache
	driver string
}

type diskFileStamp struct {
	info    os.FileInfo
	mtimeNs int64
	size    int64
	exists  bool
}

func statDiskFile(path string, optional bool) (diskFileStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		if optional && os.IsNotExist(err) {
			return diskFileStamp{}, true
		}
		return diskFileStamp{}, false
	}
	if !info.Mode().IsRegular() {
		return diskFileStamp{}, false
	}
	return diskFileStamp{
		info:    info,
		mtimeNs: info.ModTime().UnixNano(),
		size:    info.Size(),
		exists:  true,
	}, true
}

func (a diskFileStamp) matches(b diskFileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.mtimeNs == b.mtimeNs && a.size == b.size && os.SameFile(a.info, b.info)
}

type repoDiskStamps struct {
	repoFormat diskFileStamp
	fsType     diskFileStamp
	dbFormat   diskFileStamp
	uuid       diskFileStamp
	fsfsConf   diskFileStamp
}

func readRepoDiskStamps(absDir string) (repoDiskStamps, bool) {
	var st repoDiskStamps
	var ok bool
	if st.repoFormat, ok = statDiskFile(filepath.Join(absDir, "format"), false); !ok {
		return repoDiskStamps{}, false
	}
	if st.fsType, ok = statDiskFile(filepath.Join(absDir, "db", "fs-type"), false); !ok {
		return repoDiskStamps{}, false
	}
	if st.dbFormat, ok = statDiskFile(filepath.Join(absDir, "db", "format"), false); !ok {
		return repoDiskStamps{}, false
	}
	if st.uuid, ok = statDiskFile(filepath.Join(absDir, "db", "uuid"), false); !ok {
		return repoDiskStamps{}, false
	}
	if st.fsfsConf, ok = statDiskFile(filepath.Join(absDir, "db", "fsfs.conf"), true); !ok {
		return repoDiskStamps{}, false
	}
	return st, true
}

func (a repoDiskStamps) matches(b repoDiskStamps) bool {
	return a.repoFormat.matches(b.repoFormat) &&
		a.fsType.matches(b.fsType) &&
		a.dbFormat.matches(b.dbFormat) &&
		a.uuid.matches(b.uuid) &&
		a.fsfsConf.matches(b.fsfsConf)
}

type pooledRepoEntry struct {
	key     repoPoolKey
	stamps  repoDiskStamps
	repo    *repos.Repository
	leases  int
	evicted bool
}

type repoPoolShard struct {
	mu      sync.Mutex
	entries []*pooledRepoEntry // MRU at index 0, capped at maxPooledReposPerSlot
}

func shardIndexForPath(absDir string) int {
	h := maphash.String(poolHashSeed, absDir)
	return int(h % repoPoolShardCount)
}

func shardForPath(absDir string) *repoPoolShard {
	return &sharedRepos[shardIndexForPath(absDir)]
}

func openUnpooledRepository(ctx context.Context, dir string, cache *fsfs.Cache, repCacheDriver string) (*repos.Repository, func() error, error) {
	r, err := repos.OpenWithOptions(ctx, dir, repos.OpenOptions{
		Cache:          cache,
		RepCacheDriver: repCacheDriver,
	})
	if err != nil {
		return nil, nil, err
	}
	var released atomic.Bool
	return r, func() error {
		if released.CompareAndSwap(false, true) {
			return r.Close()
		}
		return nil
	}, nil
}

// OpenPooledRepository opens dir (sharing DefaultCache() when cache is nil) and
// returns a repository handle together with an idempotent release function.
//
// On POSIX platforms, open repositories (and their cached read-only revision/pack
// file descriptors) are retained in a sharded, lease-counted LRU bounded by a
// process-wide descriptor budget (maxTotalPooledRepos) and validated against
// format, db/fs-type, db/format, db/uuid, and db/fsfs.conf inode, mtime, and
// size. Idle handles are reclaimed before opening new repositories when at
// budget, and all idle handles are reclaimed and retried on EMFILE/ENFILE. On
// Windows, handles close on release so open revision files never block
// directory removal.
func OpenPooledRepository(ctx context.Context, dir string, cache *fsfs.Cache, repCacheDriver string) (*repos.Repository, func() error, error) {
	return openPooledRepositoryWith(ctx, dir, cache, repCacheDriver, repos.OpenWithOptions)
}

func openPooledRepositoryWith(
	ctx context.Context,
	dir string,
	cache *fsfs.Cache,
	repCacheDriver string,
	openFn func(context.Context, string, repos.OpenOptions) (*repos.Repository, error),
) (*repos.Repository, func() error, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if cache == nil {
		cache = DefaultCache()
	}
	if runtime.GOOS == "windows" {
		return openUnpooledRepository(ctx, dir, cache, repCacheDriver)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve repository path %q: %w", dir, err)
	}
	maxRepos := effectiveMaxPooledRepos()
	if maxRepos <= 0 {
		if idlePooledRepos.Load() > 0 {
			evictAllIdleAcrossShards()
		}
		return openUnpooledRepository(ctx, absDir, cache, repCacheDriver)
	}
	stamps, ok := readRepoDiskStamps(absDir)
	if !ok {
		return openUnpooledRepository(ctx, absDir, cache, repCacheDriver)
	}

	key := repoPoolKey{absDir: absDir, cache: cache, driver: repCacheDriver}
	shardIdx := shardIndexForPath(absDir)
	shard := &sharedRepos[shardIdx]
	entry, staleClose := shard.acquireHit(key, stamps)
	if staleClose != nil {
		// Always close an evicted idle repository immediately, including when
		// entry is nil and the subsequent reopen fails.
		_ = staleClose.Close()
	}
	if entry != nil {
		trimIdlePoolToBudget(shardIdx, maxRepos)
		return entry.repo, shard.makeRelease(shardIdx, entry), nil
	}

	// Proactively reclaim idle handles before opening new descriptors when the
	// target shard or process-wide pool budget is already full.
	if idle := shard.evictIdleIfFull(); idle != nil {
		_ = idle.Close()
	}
	trimIdlePoolToBudget(shardIdx, maxRepos-1)

	opts := repos.OpenOptions{
		Cache:          cache,
		RepCacheDriver: repCacheDriver,
	}
	opened, err := openFn(ctx, absDir, opts)
	if err != nil && isDescriptorExhaustion(err) && evictAllIdleAcrossShards() > 0 {
		opened, err = openFn(ctx, absDir, opts)
	}
	if err != nil {
		return nil, nil, err
	}
	entry, toClose := shard.insertOpened(key, stamps, opened)
	for _, old := range toClose {
		_ = old.Close()
	}
	if entry.repo != opened {
		// Another goroutine inserted an identical fresh entry concurrently; close ours.
		_ = opened.Close()
	}
	trimIdlePoolToBudget(shardIdx, maxRepos)
	return entry.repo, shard.makeRelease(shardIdx, entry), nil
}

func trimIdlePoolToBudget(startIdx, maxAllowed int) {
	for int(idlePooledRepos.Load()) > maxAllowed {
		if !evictOneIdleAcrossShards(startIdx) {
			return
		}
	}
}

func (s *repoPoolShard) removeEntryLocked(i int) *repos.Repository {
	e := s.entries[i]
	e.evicted = true
	copy(s.entries[i:], s.entries[i+1:])
	s.entries[len(s.entries)-1] = nil
	s.entries = s.entries[:len(s.entries)-1]
	if e.leases == 0 {
		idlePooledRepos.Add(-1)
		return e.repo
	}
	return nil
}

func (s *repoPoolShard) evictIdleIfFull() *repos.Repository {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) < maxPooledReposPerSlot {
		return nil
	}
	for i, e := range slices.Backward(s.entries) {
		if e.leases == 0 {
			return s.removeEntryLocked(i)
		}
	}
	return nil
}

func (s *repoPoolShard) evictOneIdle() *repos.Repository {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range slices.Backward(s.entries) {
		if e.leases == 0 {
			return s.removeEntryLocked(i)
		}
	}
	return nil
}

func evictOneIdleAcrossShards(startIdx int) bool {
	for offset := range repoPoolShardCount {
		sh := &sharedRepos[(startIdx+offset)%repoPoolShardCount]
		if victim := sh.evictOneIdle(); victim != nil {
			_ = victim.Close()
			return true
		}
	}
	return false
}

// CloseIdleRepositories evicts and closes all currently idle (unleased)
// repositories retained by [OpenPooledRepository], releasing their cached
// revision/pack file descriptors immediately while leaving active leases intact.
func CloseIdleRepositories() {
	evictAllIdleAcrossShards()
}

func evictAllIdleAcrossShards() int {
	var toClose []*repos.Repository
	for i := range sharedRepos {
		sh := &sharedRepos[i]
		sh.mu.Lock()
		kept := sh.entries[:0]
		for _, e := range sh.entries {
			if e.leases == 0 {
				e.evicted = true
				idlePooledRepos.Add(-1)
				toClose = append(toClose, e.repo)
				continue
			}
			kept = append(kept, e)
		}
		clear(sh.entries[len(kept):])
		sh.entries = kept
		sh.mu.Unlock()
	}
	for _, r := range toClose {
		_ = r.Close()
	}
	return len(toClose)
}

func (s *repoPoolShard) acquireHit(key repoPoolKey, stamps repoDiskStamps) (*pooledRepoEntry, *repos.Repository) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.key != key {
			continue
		}
		if e.stamps.matches(stamps) {
			if e.leases == 0 {
				idlePooledRepos.Add(-1)
			}
			e.leases++
			if i > 0 {
				copy(s.entries[1:i+1], s.entries[0:i])
				s.entries[0] = e
			}
			return e, nil
		}
		// Stale (repo recreated or fsfs.conf modified): evict immediately.
		return nil, s.removeEntryLocked(i)
	}
	return nil, nil
}

func (s *repoPoolShard) insertOpened(key repoPoolKey, stamps repoDiskStamps, opened *repos.Repository) (*pooledRepoEntry, []*repos.Repository) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var toClose []*repos.Repository
	for i, e := range s.entries {
		if e.key != key {
			continue
		}
		if e.stamps.matches(stamps) {
			if e.leases == 0 {
				idlePooledRepos.Add(-1)
			}
			e.leases++
			if i > 0 {
				copy(s.entries[1:i+1], s.entries[0:i])
				s.entries[0] = e
			}
			return e, nil
		}
		if r := s.removeEntryLocked(i); r != nil {
			toClose = append(toClose, r)
		}
		break
	}
	for len(s.entries) >= maxPooledReposPerSlot {
		if r := s.removeEntryLocked(len(s.entries) - 1); r != nil {
			toClose = append(toClose, r)
		}
	}
	fresh := &pooledRepoEntry{
		key:    key,
		stamps: stamps,
		repo:   opened,
		leases: 1,
	}
	s.entries = append(s.entries, nil)
	copy(s.entries[1:], s.entries[:len(s.entries)-1])
	s.entries[0] = fresh
	return fresh, toClose
}

func (s *repoPoolShard) makeRelease(shardIdx int, entry *pooledRepoEntry) func() error {
	var released atomic.Bool
	return func() error {
		if !released.CompareAndSwap(false, true) {
			return nil
		}
		var closeNow *repos.Repository
		s.mu.Lock()
		entry.leases--
		if entry.evicted {
			if entry.leases <= 0 {
				closeNow = entry.repo
			}
		} else if entry.leases == 0 {
			idlePooledRepos.Add(1)
		}
		s.mu.Unlock()
		var closeErr error
		if closeNow != nil {
			closeErr = closeNow.Close()
		}
		if maxRepos := effectiveMaxPooledRepos(); int(idlePooledRepos.Load()) > maxRepos {
			trimIdlePoolToBudget(shardIdx, maxRepos)
		}
		return closeErr
	}
}

// RevisionProps delegates to l.Repository.RevisionProps so *Location satisfies
// raw revision-property reader interfaces when stored as a session closer.
func (l *Location) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if l == nil || l.Repository == nil {
		return nil, svn.ErrIncorrectParams
	}
	return l.Repository.RevisionProps(ctx, revision)
}

// Close releases the pooled repository lease held by l (or closes l.Repository
// directly when unpooled).
func (l *Location) Close() error {
	if l == nil {
		return nil
	}
	if l.release != nil {
		return l.release()
	}
	if l.Repository != nil {
		return l.Repository.Close()
	}
	return nil
}
