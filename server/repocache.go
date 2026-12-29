package server

import (
	"context"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	repoPoolShardCount    = 16
	maxPooledReposPerSlot = 8 // 16 * 8 = 128 max open repositories across shards
)

//nolint:gochecknoglobals // process-wide lazy default read cache and bounded open-repository pool
var (
	defaultCacheOnce = sync.OnceValue(func() *fsfs.Cache {
		return fsfs.NewCache(fsfs.DefaultCacheConfig())
	})
	poolHashSeed = maphash.MakeSeed()
	sharedRepos  [repoPoolShardCount]repoPoolShard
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

func shardForPath(absDir string) *repoPoolShard {
	h := maphash.String(poolHashSeed, absDir)
	return &sharedRepos[h%repoPoolShardCount]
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
// file descriptors) are retained in a sharded, lease-counted LRU validated
// against format, db/fs-type, db/format, db/uuid, and db/fsfs.conf inode,
// mtime, and size so replaced repositories, format upgrades, or edited
// fsfs.conf files invalidate immediately. On Windows, handles close on release
// so open revision files never block directory removal.
func OpenPooledRepository(ctx context.Context, dir string, cache *fsfs.Cache, repCacheDriver string) (*repos.Repository, func() error, error) {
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
	stamps, ok := readRepoDiskStamps(absDir)
	if !ok {
		return openUnpooledRepository(ctx, absDir, cache, repCacheDriver)
	}

	key := repoPoolKey{absDir: absDir, cache: cache, driver: repCacheDriver}
	shard := shardForPath(absDir)
	entry, staleClose := shard.acquireHit(key, stamps)
	if staleClose != nil {
		// Always close an evicted idle repository immediately, including when
		// entry is nil and the subsequent reopen fails.
		_ = staleClose.Close()
	}
	if entry != nil {
		return entry.repo, shard.makeRelease(entry), nil
	}

	opened, err := repos.OpenWithOptions(ctx, absDir, repos.OpenOptions{
		Cache:          cache,
		RepCacheDriver: repCacheDriver,
	})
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
	return entry.repo, shard.makeRelease(entry), nil
}

func (s *repoPoolShard) acquireHit(key repoPoolKey, stamps repoDiskStamps) (*pooledRepoEntry, *repos.Repository) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.key != key {
			continue
		}
		if e.stamps.matches(stamps) {
			e.leases++
			if i > 0 {
				copy(s.entries[1:i+1], s.entries[0:i])
				s.entries[0] = e
			}
			return e, nil
		}
		// Stale (repo recreated or fsfs.conf modified): evict immediately.
		e.evicted = true
		s.entries = append(s.entries[:i], s.entries[i+1:]...)
		var closeNow *repos.Repository
		if e.leases == 0 {
			closeNow = e.repo
		}
		return nil, closeNow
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
			e.leases++
			if i > 0 {
				copy(s.entries[1:i+1], s.entries[0:i])
				s.entries[0] = e
			}
			return e, nil
		}
		e.evicted = true
		s.entries = append(s.entries[:i], s.entries[i+1:]...)
		if e.leases == 0 {
			toClose = append(toClose, e.repo)
		}
		break
	}
	for len(s.entries) >= maxPooledReposPerSlot {
		victim := s.entries[len(s.entries)-1]
		s.entries = s.entries[:len(s.entries)-1]
		victim.evicted = true
		if victim.leases == 0 {
			toClose = append(toClose, victim.repo)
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

func (s *repoPoolShard) makeRelease(entry *pooledRepoEntry) func() error {
	var released atomic.Bool
	return func() error {
		if !released.CompareAndSwap(false, true) {
			return nil
		}
		var closeNow *repos.Repository
		s.mu.Lock()
		entry.leases--
		if entry.evicted && entry.leases <= 0 {
			closeNow = entry.repo
		}
		s.mu.Unlock()
		if closeNow != nil {
			return closeNow.Close()
		}
		return nil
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
