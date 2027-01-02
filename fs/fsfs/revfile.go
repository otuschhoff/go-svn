package fsfs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxCachedRevFiles          = 16
	revEndToEOF          int64 = -1
	initialNodeRecordLen int64 = 512
	maxNodeRecordLen     int64 = 16 << 20
	maxLogicalFooterRead int64 = 256
	fnv32Basis                 = uint32(2166136261)
	fnv32Prime                 = uint32(0x01000193)
	fnvFourLaneBytes           = 16
	fnvMaxCombinedBytes        = fnvFourLaneBytes + 3
	p2lTypeMask                = 7
	p2lItemShift               = 3
	maxP2LInitialEntries       = 4096
	p2lIndexMarker             = "P2L-INDEX\n"
)

type cachedRevFile struct {
	key    string
	file   *os.File
	info   os.FileInfo
	size   int64
	first  svn.Revnum
	count  int64
	index  *l2pHeader
	refs   int
	closed bool
}

// revFileCache holds up to maxCachedRevFiles open immutable revision/pack file
// descriptors per *FS so repeated ReadAt/SectionReader lookups avoid thousands
// of redundant os.Open/fstat/Close syscalls. Reference counts keep evicted or
// Close()-invalidated descriptors valid until all active readers release them.
type revFileCache struct {
	mu      sync.Mutex
	closed  bool
	entries []*cachedRevFile // MRU at index 0
}

func revFileMatchesDisk(entry *cachedRevFile, diskInfo os.FileInfo, statErr error) bool {
	return statErr == nil && os.SameFile(entry.info, diskInfo) &&
		entry.size == diskInfo.Size() && entry.info.ModTime().Equal(diskInfo.ModTime())
}

func (c *revFileCache) hasKey(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if e.key == key {
			return true
		}
	}
	return false
}

func lstatRegularRevInRoot(dbRoot *os.Root, relPath string) (os.FileInfo, error) {
	for dir := filepath.Dir(relPath); dir != "." && dir != ""; dir = filepath.Dir(dir) {
		dInfo, dErr := dbRoot.Lstat(dir)
		if dErr != nil {
			return nil, dErr //nolint:wrapcheck // caller revFileMatchesDisk inspects statErr != nil
		}
		if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
			return nil, errNotRegularMetadataFile
		}
	}
	info, err := dbRoot.Lstat(relPath)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller revFileMatchesDisk inspects statErr != nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errNotRegularMetadataFile
	}
	return info, nil
}

func (c *revFileCache) get(dbDir, key string) *cachedRevFile {
	// Skip the os.OpenRoot + Lstat syscalls completely on cache misses.
	if !c.hasKey(key) {
		return nil
	}
	var (
		diskInfo os.FileInfo
		statErr  error
	)
	dbRoot, rootErr := os.OpenRoot(dbDir)
	if rootErr != nil {
		statErr = rootErr
	} else {
		diskInfo, statErr = lstatRegularRevInRoot(dbRoot, key)
		_ = dbRoot.Close()
	}
	var stale *os.File
	c.mu.Lock()
	for i, e := range c.entries {
		if e.key != key {
			continue
		}
		if !revFileMatchesDisk(e, diskInfo, statErr) {
			copy(c.entries[i:], c.entries[i+1:])
			c.entries[len(c.entries)-1] = nil
			c.entries = c.entries[:len(c.entries)-1]
			e.closed = true
			if e.refs == 0 {
				stale = e.file
			}
			break
		}
		if i > 0 {
			copy(c.entries[1:i+1], c.entries[:i])
			c.entries[0] = e
		}
		e.refs++
		c.mu.Unlock()
		return e
	}
	c.mu.Unlock()
	if stale != nil {
		_ = stale.Close()
	}
	return nil
}

func (c *revFileCache) put(entry *cachedRevFile) *cachedRevFile {
	var toClose *os.File
	c.mu.Lock()
	if c.closed {
		// Pool was closed concurrently before this late open finished: keep the
		// entry detached and mark it closed so release closes the descriptor.
		entry.refs = 1
		entry.closed = true
		c.mu.Unlock()
		return entry
	}
	for i, existing := range c.entries {
		if existing.key != entry.key {
			continue
		}
		if revFileMatchesDisk(existing, entry.info, nil) {
			if i > 0 {
				copy(c.entries[1:i+1], c.entries[:i])
				c.entries[0] = existing
			}
			existing.refs++
			c.mu.Unlock()
			_ = entry.file.Close()
			return existing
		}
		// Existing entry was replaced on disk while readers raced; evict it in
		// favor of the newly opened handle.
		existing.closed = true
		if existing.refs == 0 {
			toClose = existing.file
		}
		entry.refs = 1
		copy(c.entries[1:i+1], c.entries[:i])
		c.entries[0] = entry
		c.mu.Unlock()
		if toClose != nil {
			_ = toClose.Close()
		}
		return entry
	}
	entry.refs = 1
	c.entries = append(c.entries, nil)
	copy(c.entries[1:], c.entries[:len(c.entries)-1])
	c.entries[0] = entry
	if len(c.entries) > maxCachedRevFiles {
		victim := c.entries[len(c.entries)-1]
		c.entries[len(c.entries)-1] = nil
		c.entries = c.entries[:len(c.entries)-1]
		victim.closed = true
		if victim.refs == 0 {
			toClose = victim.file
		}
	}
	c.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
	return entry
}

func (c *revFileCache) release(entry *cachedRevFile) error {
	var toClose *os.File
	c.mu.Lock()
	entry.refs--
	if entry.closed && entry.refs == 0 {
		toClose = entry.file
	}
	c.mu.Unlock()
	if toClose != nil {
		if err := toClose.Close(); err != nil {
			return fmt.Errorf("close evicted revision file: %w", err)
		}
	}
	return nil
}

func (c *revFileCache) closeAll() {
	var toClose []*os.File
	c.mu.Lock()
	c.closed = true
	for _, e := range c.entries {
		e.closed = true
		if e.refs == 0 {
			toClose = append(toClose, e.file)
		}
	}
	c.entries = nil
	c.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

type revisionFile struct {
	reader    *os.File
	size      int64
	start     int64
	end       int64
	first     svn.Revnum
	count     int64
	index     *l2pHeader
	pages     *readCache[pageKey, []int64]
	blocks    *readCache[pageKey, []byte]
	blockSize int64
	pool      *revFileCache
	cached    *cachedRevFile
}

func (file *revisionFile) close() error {
	if file.pool != nil && file.cached != nil {
		cached := file.cached
		file.cached = nil
		return file.pool.release(cached)
	}
	if file.reader != nil {
		if err := file.reader.Close(); err != nil {
			return fmt.Errorf("close revision file: %w", err)
		}
	}
	return nil
}

type logicalFooter struct {
	l2pOffset int64
	p2lOffset int64
	endOffset int64
	l2pDigest string
	p2lDigest string
}

type p2lEntry struct {
	offset   int64
	size     int64
	kind     uint64
	checksum uint32
	revision svn.Revnum
	item     int64
}

func (file *revisionFile) readRange(ctx context.Context, start, end int64) ([]byte, error) {
	if start < 0 || end < start || end > file.size || end-start > int64(math.MaxInt) {
		return nil, corruptIndex("invalid revision file range")
	}
	if size := file.blockSize; size > 0 && file.blocks != nil && file.index != nil && start < end && start/size == (end-1)/size {
		base := start / size * size
		key := pageKey{file.index.generation, base}
		block, err := file.blocks.getOrLoad(ctx, key, func(context.Context) ([]byte, int, error) {
			loaded := make([]byte, min(size, file.size-base))
			if _, readErr := file.reader.ReadAt(loaded, base); readErr != nil {
				return nil, 0, fmt.Errorf("read revision block: %w", readErr)
			}
			return loaded, cachedSliceEntryOverhead + len(loaded), nil
		})
		if err != nil {
			return nil, err
		}
		return block[start-base : end-base : end-base], nil
	}
	data := make([]byte, int(end-start))
	if _, err := file.reader.ReadAt(data, start); err != nil {
		return nil, fmt.Errorf("read revision data at offset %d: %w", start, err)
	}
	return data, nil
}

func (file *revisionFile) recordData(ctx context.Context, offset int64) ([]byte, error) {
	end := file.end
	if file.index != nil {
		end = file.index.footer.l2pOffset
	}
	if offset < 0 || offset >= end {
		return nil, corruptIndex("invalid node-revision offset")
	}
	// cached_data.c:487 reads a single node record, not the rest of the revision.
	for size := initialNodeRecordLen; size <= maxNodeRecordLen; size *= 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		readEnd := end
		if size < end-offset {
			readEnd = offset + size
		}
		data, err := file.readRange(ctx, offset, readEnd)
		if err != nil {
			return nil, err
		}
		if n := bytes.Index(data, []byte("\n\n")); n >= 0 {
			return data[:n+2], nil
		}
		if int64(len(data)) < size {
			break
		}
	}
	return nil, corruptIndex("node-revision record is too large or incomplete")
}

func (filesystem *FS) ensureRevFileCache() *revFileCache {
	filesystem.cacheMu.Lock()
	defer filesystem.cacheMu.Unlock()
	if filesystem.revFiles == nil {
		pool := &revFileCache{}
		filesystem.revFiles = pool
		filesystem.revFileCleanup = runtime.AddCleanup(filesystem, func(c *revFileCache) {
			c.closeAll()
		}, pool)
	}
	return filesystem.revFiles
}

func (filesystem *FS) cachedRevisionFileAt(pool *revFileCache, relKey string, start, end int64) *revisionFile {
	entry := pool.get(filepath.Join(filesystem.path, "db"), relKey)
	if entry == nil {
		return nil
	}
	if end == revEndToEOF {
		end = entry.size
	}
	if start < 0 || end < start || end > entry.size {
		_ = pool.release(entry)
		return nil
	}
	file := &revisionFile{
		reader: entry.file,
		size:   entry.size,
		start:  start,
		end:    end,
		first:  entry.first,
		count:  entry.count,
		index:  entry.index,
		pages:  &filesystem.pages,
		pool:   pool,
		cached: entry,
	}
	filesystem.attachBlockCache(file)
	return file
}

func (filesystem *FS) attachBlockCache(file *revisionFile) {
	if filesystem.format.Addressing != AddressingLogical {
		return
	}
	if size := filesystem.config.BlockSize; size > 0 && size <= int64(filesystem.blocks.budget)-cachedSliceEntryOverhead {
		file.blocks = &filesystem.blocks
		file.blockSize = size
	}
}

func (filesystem *FS) openRevision(ctx context.Context, revision svn.Revnum) (*revisionFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if revision < 0 {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	minimum := filesystem.MinUnpackedRevision()
	relPath, start, end, err := filesystem.revisionRelPathWithMin(ctx, revision, minimum)
	if err != nil {
		return nil, err
	}
	// Windows forbids unlinking files with open handles, which breaks temp-dir
	// cleanup and external packing when callers omit FS.Close(). Keep revfile
	// handle caching enabled on POSIX platforms only.
	if runtime.GOOS == "windows" {
		file, _, _, openErr := filesystem.openRevisionUncachedAt(ctx, revision, minimum, relPath, start, end)
		return file, openErr
	}
	pool := filesystem.ensureRevFileCache()
	if cached := filesystem.cachedRevisionFileAt(pool, relPath, start, end); cached != nil {
		return cached, nil
	}
	file, info, actualRel, err := filesystem.openRevisionUncachedAt(ctx, revision, minimum, relPath, start, end)
	if err != nil {
		return nil, err
	}
	entry := pool.put(&cachedRevFile{
		key:   actualRel,
		file:  file.reader,
		info:  info,
		size:  file.size,
		first: file.first,
		count: file.count,
		index: file.index,
	})
	file.reader = entry.file
	file.size = entry.size
	file.index = entry.index
	file.pool = pool
	file.cached = entry
	return file, nil
}

func (filesystem *FS) openRevisionUncachedAt(ctx context.Context, revision, initialMin svn.Revnum, relPath string, start, end int64) (*revisionFile, os.FileInfo, string, error) {
	file, info, actualRel, err := filesystem.openRevisionDataRelAt(ctx, revision, initialMin, relPath, start, end)
	if err != nil {
		return nil, nil, "", err
	}
	if filesystem.format.Addressing == AddressingLogical {
		filesystem.attachBlockCache(file)
		fullPath := filepath.Join(filesystem.path, "db", actualRel)
		if err := filesystem.readIndex(ctx, file, fullPath, info); err != nil {
			_ = file.reader.Close()
			return nil, nil, "", err
		}
	}
	return file, info, actualRel, nil
}

func (filesystem *FS) openRevisionData(ctx context.Context, revision svn.Revnum) (*revisionFile, os.FileInfo, error) {
	if revision < 0 {
		return nil, nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	minimum := filesystem.MinUnpackedRevision()
	relPath, start, end, err := filesystem.revisionRelPathWithMin(ctx, revision, minimum)
	if err != nil {
		return nil, nil, err
	}
	file, info, _, err := filesystem.openRevisionDataRelAt(ctx, revision, minimum, relPath, start, end)
	return file, info, err
}

func (filesystem *FS) toDBRelRevPath(pathOrRel string) (string, error) {
	if !filepath.IsAbs(pathOrRel) {
		cleanRel := filepath.Clean(pathOrRel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
			return "", corruptIndex("revision path escapes repository db")
		}
		return cleanRel, nil
	}
	dbDir := filepath.Join(filesystem.path, "db")
	rel, err := filepath.Rel(dbDir, pathOrRel)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", corruptIndex("revision path escapes repository db")
	}
	return rel, nil
}

func (filesystem *FS) openRevisionDataAt(ctx context.Context, revision, initialMin svn.Revnum, initialPath string, initialStart, initialEnd int64) (*revisionFile, os.FileInfo, error) {
	initialRel, err := filesystem.toDBRelRevPath(initialPath)
	if err != nil {
		return nil, nil, err
	}
	file, info, _, err := filesystem.openRevisionDataRelAt(ctx, revision, initialMin, initialRel, initialStart, initialEnd)
	return file, info, err
}

func openVerifiedRegularRevInRoot(dbRoot *os.Root, relPath string, lstatInfo os.FileInfo, retries int) (*os.File, bool, error) {
	if aliasesDBLockFile(dbRoot, lstatInfo) {
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	f, openErr := dbRoot.OpenFile(relPath, os.O_RDONLY|openRevFileFlags, 0)
	if openErr != nil {
		if shouldRetryConfinedOpen(openErr, retries) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("open revision %s: %w", relPath, openErr)
	}
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, false, corruptIndex("revision file is not a regular file")
		}
		return nil, false, statErr
	}
	if !os.SameFile(lstatInfo, fInfo) || aliasesDBLockFile(dbRoot, fInfo) {
		_ = f.Close()
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	return f, false, nil
}

func openRevisionInDBRootOnce(dbRoot *os.Root, relPath string, retries int) (*os.File, bool, error) {
	lstatInfo, lErr := lstatRegularRevInRoot(dbRoot, relPath)
	if lErr == nil {
		return openVerifiedRegularRevInRoot(dbRoot, relPath, lstatInfo, retries)
	}
	if errors.Is(lErr, errNotRegularMetadataFile) {
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	if !errors.Is(lErr, os.ErrPermission) {
		if shouldRetryConfinedOpen(lErr, retries) {
			return nil, true, nil
		}
		return nil, false, lErr
	}
	// Fallback for search-only (mode 0111) shard directories on platforms where
	// os.Root.Lstat requires directory read permission while openNoFollowInRoot
	// traverses via O_SEARCH / O_PATH.
	f, openErr := openNoFollowInRoot(dbRoot, relPath, os.O_RDONLY)
	if openErr == nil {
		return f, false, nil
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	return nil, false, openErr
}

func (filesystem *FS) openRevisionHandleInDB(ctx context.Context, relPath string) (*os.File, error) {
	delay := time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for retries := 0; ; retries++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dbRoot, rootErr := filesystem.openDBRoot()
		if rootErr != nil {
			return nil, rootErr
		}
		f, retry, openErr := openRevisionInDBRootOnce(dbRoot, relPath, retries)
		_ = dbRoot.Close()
		if !retry {
			return f, openErr
		}
		if sleepErr := sleepMetadataRetry(ctx.Done(), ctx.Err, &timer, &delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (filesystem *FS) openRevisionDataRelAt(ctx context.Context, revision, initialMin svn.Revnum, initialRel string, initialStart, initialEnd int64) (*revisionFile, os.FileInfo, string, error) {
	minimum := initialMin
	relPath, start, end := initialRel, initialStart, initialEnd
	for attempt := range 2 {
		if attempt > 0 {
			minimum = filesystem.MinUnpackedRevision()
			var err error
			relPath, start, end, err = filesystem.revisionRelPathWithMin(ctx, revision, minimum)
			if err != nil {
				return nil, nil, "", err
			}
		}
		// Confine revision/pack opens under os.OpenRoot(<repo>/db) with O_NOFOLLOW
		// so escaping symlinks and in-root symlinks to lock/rep-cache files are
		// rejected before opening any target inode.
		reader, openErr := filesystem.openRevisionHandleInDB(ctx, relPath)
		if openErr != nil {
			if errors.Is(openErr, context.Canceled) || errors.Is(openErr, context.DeadlineExceeded) || errors.Is(openErr, svn.ErrFSCorrupt) {
				return nil, nil, "", openErr
			}
			retry, retryErr := filesystem.shouldRetryPackedOpen(ctx, revision, minimum, attempt, openErr)
			if retry {
				continue
			}
			return nil, nil, "", retryErr
		}
		file, info, valErr := validateOpenedRevisionHandle(reader, revision, relPath, filesystem.format.ShardSize, start, end)
		if valErr != nil {
			return nil, nil, "", valErr
		}
		return file, info, relPath, nil
	}
	return nil, nil, "", svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
}

func validateOpenedRevisionHandle(reader *os.File, revision svn.Revnum, relPath string, shardSize, start, end int64) (*revisionFile, os.FileInfo, error) {
	info, statErr := reader.Stat()
	if statErr != nil {
		_ = reader.Close()
		return nil, nil, fmt.Errorf("stat revision file: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		_ = reader.Close()
		return nil, nil, corruptIndex("revision file is not a regular file")
	}
	if end == revEndToEOF {
		end = info.Size()
	}
	if start < 0 || end < start || end > info.Size() {
		_ = reader.Close()
		return nil, nil, corruptIndex("invalid pack manifest offset")
	}
	file := &revisionFile{reader: reader, size: info.Size(), start: start, end: end, first: revision, count: 1}
	if filepath.Base(relPath) == "pack" {
		if shardSize <= 0 {
			_ = reader.Close()
			return nil, nil, corruptIndex("invalid pack shard size")
		}
		file.count = shardSize
		file.first = revision - revision%svn.Revnum(file.count)
	}
	return file, info, nil
}

func (filesystem *FS) shouldRetryPackedOpen(ctx context.Context, revision, minimum svn.Revnum, attempt int, openErr error) (bool, error) {
	if !errors.Is(openErr, os.ErrNotExist) {
		return false, fmt.Errorf("open revision %d: %w", revision, openErr)
	}
	if attempt == 0 && revision >= minimum && filesystem.format.Layout == LayoutSharded && filesystem.format.Number >= 4 {
		n, readErr := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
		if readErr != nil {
			return false, readErr
		}
		if int64(revision) < n {
			filesystem.advanceMinUnpackedRev(n)
			return true, nil
		}
	}
	return false, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
}

func (filesystem *FS) advanceMinUnpackedRev(next int64) {
	for {
		cur := filesystem.minUnpackedRev.Load()
		if cur >= next || filesystem.minUnpackedRev.CompareAndSwap(cur, next) {
			return
		}
	}
}

func formatRevisionRelPath(shard int64, revision svn.Revnum, sharded, packed bool) string {
	const sep = string(filepath.Separator)
	var b strings.Builder
	var numBuf [24]byte
	b.Grow(32)
	b.WriteString("revs" + sep)
	if !sharded {
		b.Write(strconv.AppendInt(numBuf[:0], int64(revision), 10))
		return b.String()
	}
	b.Write(strconv.AppendInt(numBuf[:0], shard, 10))
	if packed {
		b.WriteString(".pack" + sep + "pack")
		return b.String()
	}
	b.WriteByte(filepath.Separator)
	b.Write(strconv.AppendInt(numBuf[:0], int64(revision), 10))
	return b.String()
}

func formatRevisionFilePath(repoPath string, shard int64, revision svn.Revnum, sharded, packed bool) string {
	const sep = string(filepath.Separator)
	return repoPath + sep + "db" + sep + formatRevisionRelPath(shard, revision, sharded, packed)
}

func (filesystem *FS) revisionPath(ctx context.Context, revision svn.Revnum) (string, int64, int64, error) {
	return filesystem.revisionPathWithMin(ctx, revision, filesystem.MinUnpackedRevision())
}

func (filesystem *FS) revisionPathWithMin(ctx context.Context, revision, minimum svn.Revnum) (string, int64, int64, error) {
	relPath, start, end, err := filesystem.revisionRelPathWithMin(ctx, revision, minimum)
	if err != nil {
		return "", 0, 0, err
	}
	return filepath.Join(filesystem.path, "db", relPath), start, end, nil
}

func (filesystem *FS) revisionRelPathWithMin(ctx context.Context, revision, minimum svn.Revnum) (string, int64, int64, error) {
	if filesystem.format.Layout == LayoutLinear {
		return formatRevisionRelPath(0, revision, false, false), 0, revEndToEOF, nil
	}
	if filesystem.format.ShardSize <= 0 {
		return "", 0, 0, svn.NewError(svn.ErrFSCorrupt, "invalid FSFS shard size")
	}
	shard := int64(revision) / filesystem.format.ShardSize
	if revision >= minimum {
		return formatRevisionRelPath(shard, revision, true, false), 0, revEndToEOF, nil
	}
	packRel := formatRevisionRelPath(shard, revision, true, true)
	if filesystem.format.Addressing == AddressingLogical {
		return packRel, 0, revEndToEOF, nil
	}
	var shardBuf [24]byte
	shardText := string(strconv.AppendInt(shardBuf[:0], shard, 10))
	relManifest := filepath.Join("revs", shardText+".pack", "manifest")
	offsets, err := filesystem.loadPackManifest(ctx, shardText, relManifest)
	if err != nil {
		return "", 0, 0, err
	}
	index := int64(revision) % filesystem.format.ShardSize
	if index < 0 || index >= int64(len(offsets)) {
		return "", 0, 0, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("revision %d missing from pack manifest", revision))
	}
	end := revEndToEOF
	if index+1 < int64(len(offsets)) {
		end = offsets[index+1]
	}
	return packRel, offsets[index], end, nil
}

const (
	// maxPackManifestBytes caps repository pack manifest reads so a corrupt
	// manifest file cannot cause unbounded memory allocation.
	maxPackManifestBytes int64 = 16 << 20
	// physicalTrailerTailBytes matches Apache Subversion 1.15.0
	// libsvn_fs_fs/low_level.c:svn_fs_fs__parse_revision_trailer (char buf[64]):
	// the final line (including trailing '\n') must be preceded by '\n' within
	// the last 64 bytes (maximum 63-byte trailer line).
	physicalTrailerTailBytes int64 = 64
)

const (
	// Match internal/svnio/rename_windows.go transient sharing retry window (~12s).
	winMetadataOpenRetries = 100
	winMetadataMaxDelay    = 125 * time.Millisecond
)

var errNotRegularMetadataFile = errors.New("metadata file is not a regular file")

func sleepMetadataRetry(done <-chan struct{}, ctxErr func() error, timer **time.Timer, delay *time.Duration) error {
	if done == nil || ctxErr == nil {
		time.Sleep(*delay)
		*delay = min(2*(*delay), winMetadataMaxDelay)
		return nil
	}
	if err := ctxErr(); err != nil {
		return err
	}
	if *timer == nil {
		*timer = time.NewTimer(*delay)
	} else {
		(*timer).Reset(*delay)
	}
	select {
	case <-done:
		return ctxErr()
	case <-(*timer).C:
	}
	*delay = min(2*(*delay), winMetadataMaxDelay)
	return nil
}

func statRegularMetadataHandle(f *os.File) (os.FileInfo, error) {
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr //nolint:wrapcheck // callers classify ErrPermission directly
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errNotRegularMetadataFile
	}
	return info, nil
}

func openMetadataPath(p string) (*os.File, error) {
	return os.OpenFile(p, openRevFileFlags, 0) //nolint:gosec,wrapcheck // repository metadata path cleaned by openMetadataDescriptor
}

func openMetadataOnce(cleanName string) (*os.File, error) {
	if !strings.Contains(cleanName, "..") {
		return openMetadataPath(cleanName)
	}
	// Resolve symlinks before confining with os.OpenRoot so valid absolute or
	// "../" symlinks inside ".."-named directories (e.g. "repo..backup") never
	// fail with "path escapes from parent".
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		return nil, evalErr //nolint:wrapcheck // caller classifies ErrNotExist and non-regular entries
	}
	if !strings.Contains(resolved, "..") {
		return openMetadataPath(resolved)
	}
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(resolved))
	if rootErr != nil {
		return nil, rootErr //nolint:wrapcheck // caller classifies ErrNotExist and retries on Windows
	}
	f, openErr := dirRoot.OpenFile(filepath.Base(resolved), openRevFileFlags, 0)
	_ = dirRoot.Close()
	return f, openErr //nolint:wrapcheck // caller classifies ErrNotExist and retries on Windows
}

func metadataCandidateDBDir(cleanName string) string {
	parent := filepath.Dir(cleanName)
	if filepath.Base(parent) == "db" {
		return parent
	}
	if filepath.Base(cleanName) == "format" {
		return filepath.Join(parent, "db")
	}
	return ""
}

func aliasesMetadataLockOrCache(cleanName string, info os.FileInfo) bool {
	if info == nil {
		return false
	}
	dbDir := metadataCandidateDBDir(cleanName)
	if dbDir == "" {
		return false
	}
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		return false
	}
	aliased := aliasesDBLockFile(dbRoot, info)
	_ = dbRoot.Close()
	return aliased
}

func checkMetadataTargetBeforeOpen(cleanName string) error {
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(resolved))
	if rootErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	info, statErr := dirRoot.Stat(filepath.Base(resolved))
	_ = dirRoot.Close()
	if statErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	if !info.Mode().IsRegular() || aliasesMetadataLockOrCache(cleanName, info) {
		return errNotRegularMetadataFile
	}
	return nil
}

func openMetadataDescriptor(name string) (*os.File, os.FileInfo, error) {
	return openMetadataDescriptorWithCtx(nil, nil, name)
}

func tryOpenVerifiedMetadataOnce(cleanName string, retries int) (*os.File, os.FileInfo, bool, error) {
	if preErr := checkMetadataTargetBeforeOpen(cleanName); preErr != nil {
		return nil, nil, false, preErr
	}
	f, openErr := openMetadataOnce(cleanName)
	if openErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, false, statErr
	}
	if aliasesMetadataLockOrCache(cleanName, info) {
		_ = f.Close()
		return nil, nil, false, errNotRegularMetadataFile
	}
	return f, info, false, nil
}

// openMetadataDescriptorWithCtx opens name with openRevFileFlags (including
// O_NONBLOCK on Unix so writerless FIFOs cannot block open), preserving
// regular-file symlinks (e.g. "../shared-current") and repository directory
// names containing ".." (e.g. "repo..backup") while rejecting repository
// lock/rep-cache inode aliases before open(2) and respecting ctx on retries.
func openMetadataDescriptorWithCtx(done <-chan struct{}, ctxErr func() error, name string) (*os.File, os.FileInfo, error) {
	cleanName := filepath.Clean(name)
	delay := time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for retries := 0; ; retries++ {
		if ctxErr != nil {
			if cErr := ctxErr(); cErr != nil {
				return nil, nil, cErr
			}
		}
		f, info, retry, err := tryOpenVerifiedMetadataOnce(cleanName, retries)
		if !retry {
			return f, info, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, nil, sleepErr
		}
	}
}

func readRegularFileBoundedWithCtx(done <-chan struct{}, ctxErr func() error, name string, limit int64) ([]byte, error) {
	f, info, err := openMetadataDescriptorWithCtx(done, ctxErr, name)
	if err != nil {
		return nil, err
	}
	if limit > 0 && info.Size() > limit {
		_ = f.Close()
		return nil, svnio.ErrFileTooLarge
	}
	var reader io.Reader = f
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(f, limit+1)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr //nolint:wrapcheck // callers wrap with operation and path context
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, svnio.ErrFileTooLarge
	}
	return data, nil
}

func readBoundedFile(name string, limit int64) ([]byte, error) {
	return readBoundedFileWithCtx(nil, nil, name, limit)
}

func readBoundedFileWithCtx(done <-chan struct{}, ctxErr func() error, name string, limit int64) ([]byte, error) {
	data, err := readRegularFileBoundedWithCtx(done, ctxErr, name, limit)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, corruptIndex("metadata file is not a regular file")
		}
		if errors.Is(err, svnio.ErrFileTooLarge) {
			return nil, corruptIndex("metadata file exceeds maximum size")
		}
		return nil, fmt.Errorf("read metadata file %q: %w", name, err)
	}
	return data, nil
}

func (filesystem *FS) loadPackManifest(ctx context.Context, shardText, relManifest string) ([]int64, error) {
	key := filesystem.cachePrefix + ":" + shardText
	return filesystem.manifests.getOrLoad(ctx, key, func(loadCtx context.Context) ([]int64, int, error) {
		manifest, _, err := filesystem.readDBRevpropBoundedWithInfo(loadCtx.Done(), loadCtx.Err, relManifest, maxPackManifestBytes)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, 0, err
			}
			if errors.Is(err, errNotRegularMetadataFile) {
				return nil, 0, corruptIndex("pack manifest is not a regular file")
			}
			if errors.Is(err, svnio.ErrFileTooLarge) {
				return nil, 0, corruptIndex("pack manifest exceeds maximum size")
			}
			return nil, 0, fmt.Errorf("read pack manifest: %w", err)
		}
		offsets, err := parsePackManifestOffsets(manifest, filesystem.format.ShardSize)
		if err != nil {
			return nil, 0, err
		}
		return offsets, manifestBaseCost + len(key) + manifestOffsetCost*cap(offsets), nil
	})
}

// parsePackManifestOffsets parses db/revs/<shard>.pack/manifest per Apache
// Subversion 1.15.0 libsvn_fs_fs/cached_data.c:read_manifest: each line must
// contain a single non-decreasing unsigned ASCII decimal byte offset, and a
// packed shard must record exactly shardSize entries so a truncated manifest
// can never extend an earlier revision's end offset to EOF.
func parsePackManifestOffsets(manifest []byte, shardSize int64) ([]int64, error) {
	if bytes.IndexByte(manifest, 0) >= 0 {
		return nil, corruptIndex("pack manifest contains NUL byte")
	}
	initCap := maxL2PInitialCap
	if shardSize > 0 && shardSize < int64(initCap) {
		initCap = int(shardSize)
	}
	offsets := make([]int64, 0, initCap)
	for rest := manifest; len(rest) > 0; {
		rawLine, after, _ := bytes.Cut(rest, []byte{'\n'})
		rest = after
		rawLine = bytes.TrimSuffix(rawLine, []byte{'\r'})
		if shardSize > 0 && int64(len(offsets)) >= shardSize {
			return nil, corruptIndex("pack manifest exceeds shard size")
		}
		parsed, ok := parseNonNegInt64(rawLine)
		if !ok || (len(offsets) > 0 && parsed < offsets[len(offsets)-1]) {
			return nil, corruptIndex("invalid pack manifest")
		}
		offsets = append(offsets, parsed)
	}
	if shardSize > 0 && int64(len(offsets)) != shardSize {
		return nil, corruptIndex("truncated pack manifest")
	}
	return offsets, nil
}

func (file *revisionFile) physicalTrailer(ctx context.Context) (int64, int64, error) {
	root, changes, _, err := file.physicalTrailerBounds(ctx)
	return root, changes, err
}

// physicalTrailerBounds parses the final "<root-offset> <changes-offset>\n"
// line of a physical-addressed revision (matching Apache Subversion 1.15.0
// libsvn_fs_fs/low_level.c:svn_fs_fs__parse_revision_trailer), requiring a
// preceding '\n' within the 64-byte tail window, a trailing '\n', and both
// offsets strictly before the trailer line.
func (file *revisionFile) physicalTrailerBounds(ctx context.Context) (int64, int64, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}
	if file.start < 0 || file.end <= file.start || file.end > file.size {
		return 0, 0, 0, corruptIndex("invalid physical revision range")
	}
	readStart := max(file.start, file.end-physicalTrailerTailBytes)
	var buf [physicalTrailerTailBytes]byte
	data := buf[:file.end-readStart]
	if _, err := file.reader.ReadAt(data, readStart); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, 0, 0, corruptIndex("truncated physical revision trailer")
		}
		return 0, 0, 0, fmt.Errorf("read physical revision trailer at offset %d: %w", readStart, err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return 0, 0, 0, corruptIndex("revision file lacks trailing newline")
	}
	withoutFinalLF := data[:len(data)-1]
	prevNL := bytes.LastIndexByte(withoutFinalLF, '\n')
	if prevNL < 0 {
		return 0, 0, 0, corruptIndex("invalid physical revision trailer")
	}
	lineStart := prevNL + 1
	trailerLine := bytes.TrimSuffix(withoutFinalLF[lineStart:], []byte{'\r'})
	first, second, ok := bytes.Cut(trailerLine, []byte{' '})
	if !ok {
		return 0, 0, 0, corruptIndex("invalid physical revision trailer")
	}
	trailerOffset := readStart + int64(lineStart)
	maxRelOffset := trailerOffset - file.start
	root, ok := parseNonNegInt64(first)
	if !ok || root >= maxRelOffset {
		return 0, 0, 0, corruptIndex("invalid root offset")
	}
	changes, ok := parseNonNegInt64(second)
	if !ok || changes >= maxRelOffset {
		return 0, 0, 0, corruptIndex("invalid changes offset")
	}
	return file.start + root, file.start + changes, trailerOffset, nil
}

func readFooter(reader io.ReaderAt, size int64) (logicalFooter, error) {
	if size < 2 {
		return logicalFooter{}, corruptIndex("empty logical revision file")
	}
	// A logical footer length fits in one trailing byte (1..255), so a single
	// stack-backed ReadAt of at most 256 bytes reads both length and payload.
	readLen := min(size, maxLogicalFooterRead)
	var buf [maxLogicalFooterRead]byte
	tail := buf[:readLen]
	if _, err := reader.ReadAt(tail, size-readLen); err != nil {
		return logicalFooter{}, err
	}
	footerLength := int64(tail[len(tail)-1])
	if footerLength == 0 || footerLength+1 > readLen {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	footerStart := int(readLen - footerLength - 1)
	return parseLogicalFooterAt(tail[footerStart:], size-footerLength-1)
}

func corruptIndex(detail string) error {
	return svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": "+detail)
}

func validateLogicalIndexesReader(ctx context.Context, reader io.ReaderAt, dataSize int64, locations map[svn.Revnum][]int64, entries []p2lEntry) error {
	var end int64
	bufPtr, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([fnvChecksumChunkSize]byte)
	}
	defer fnvChecksumBufferPool.Put(bufPtr)
	buffer := bufPtr[:]
	for _, items := range locations {
		if len(items) > 0 && items[0] >= 0 {
			return corruptIndex("L2P unused item 0 has non-empty offset")
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := entry.validate(ctx, reader, end, dataSize, locations, buffer); err != nil {
			return err
		}
		end = entry.offset + entry.size
	}
	if end < dataSize || len(entries) == 0 || entries[len(entries)-1].kind != 0 {
		return corruptIndex("P2L index does not cover the final page")
	}
	for _, items := range locations {
		for _, offset := range items {
			if offset >= 0 {
				return corruptIndex("L2P item missing from P2L")
			}
		}
	}
	return nil
}

func (entry p2lEntry) validate(ctx context.Context, reader io.ReaderAt, start, dataSize int64, locations map[svn.Revnum][]int64, buffer []byte) error {
	if (entry.kind == p2lChanges) != (entry.item == logicalChangesItem) {
		return corruptIndex("invalid changes item type")
	}
	if entry.item == logicalRootNodeItem && entry.kind != p2lNodeRevision {
		return corruptIndex("invalid root node item type")
	}
	if entry.offset != start {
		return corruptIndex("P2L entries do not cover the revision data")
	}
	if entry.size < 0 || entry.offset > math.MaxInt64-entry.size {
		return corruptIndex("invalid P2L item range")
	}
	if entry.kind == 0 {
		return entry.validateUnused(ctx, reader, dataSize, buffer)
	}
	if entry.item == 0 {
		return corruptIndex("invalid unused item number on P2L entry")
	}
	if entry.offset+entry.size > dataSize {
		return corruptIndex("P2L item extends beyond revision data")
	}
	items := locations[entry.revision]
	if entry.item < 0 || entry.item >= int64(len(items)) || items[entry.item] != entry.offset {
		return corruptIndex("L2P and P2L indexes disagree")
	}
	// Consume only verified mappings; any left over fail the reverse check.
	items[entry.item] = -1
	checksum, err := checksumRangeCheck(reader, entry.offset, entry.size, buffer, ctx.Err)
	if err != nil {
		return err
	}
	if checksum != entry.checksum {
		return corruptIndex("P2L item checksum mismatch")
	}
	return nil
}

func (entry p2lEntry) validateUnused(ctx context.Context, reader io.ReaderAt, dataSize int64, buffer []byte) error {
	valid := entry.item == 0 && entry.checksum == 0
	if valid && entry.offset < dataSize {
		var err error
		valid, err = readerRangeAllZero(ctx, reader, entry.offset, min(entry.size, dataSize-entry.offset), buffer)
		if err != nil {
			return err
		}
	}
	if !valid {
		return corruptIndex("invalid unused P2L entry")
	}
	return nil
}

func readerRangeAllZero(ctx context.Context, reader io.ReaderAt, offset, size int64, buffer []byte) (bool, error) {
	for size > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		length := int(min(size, int64(len(buffer))))
		if _, err := reader.ReadAt(buffer[:length], offset); err != nil {
			return false, err
		}
		if !allZero(buffer[:length]) {
			return false, nil
		}
		offset += int64(length)
		size -= int64(length)
	}
	return true, nil
}

const fnvChecksumChunkSize = 64 << 10

//nolint:gochecknoglobals // process-wide sync.Pool reusing 64 KiB FNV-1a-32x4 read buffers
var fnvChecksumBufferPool = sync.Pool{
	New: func() any { return new([fnvChecksumChunkSize]byte) },
}

func fnv1a32x4Reader(reader io.ReaderAt, offset, size int64) (uint32, error) {
	buf, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
	if !ok || buf == nil {
		buf = new([fnvChecksumChunkSize]byte)
	}
	defer fnvChecksumBufferPool.Put(buf)
	return checksumRangeCheck(reader, offset, size, buf[:], nil)
}

func fnvFourLaneStep(hashes *[4]uint32, chunk []byte) {
	for index := 0; index < len(chunk); index += 4 {
		for lane := range hashes {
			hashes[lane] = (hashes[lane] ^ uint32(chunk[index+lane])) * fnv32Prime
		}
	}
}

func fnvFinalize(hashes [4]uint32, tail []byte) uint32 {
	var combinedBuf [fnvMaxCombinedBytes]byte
	for index, hash := range hashes {
		binary.BigEndian.PutUint32(combinedBuf[index*4:], hash)
	}
	combinedLen := fnvFourLaneBytes + copy(combinedBuf[fnvFourLaneBytes:], tail)
	result := fnv32Basis
	for _, value := range combinedBuf[:combinedLen] {
		result = (result ^ uint32(value)) * fnv32Prime
	}
	return result
}

func checksumRangeCheck(reader io.ReaderAt, offset, size int64, buffer []byte, checkCancel func() error) (uint32, error) {
	if offset < 0 || size < 0 || offset > math.MaxInt64-size {
		return 0, corruptIndex("invalid checksum range")
	}
	hashes := [4]uint32{fnv32Basis, fnv32Basis, fnv32Basis, fnv32Basis}
	complete := size &^ 3
	for read := int64(0); read < complete; {
		if checkCancel != nil {
			if err := checkCancel(); err != nil {
				return 0, err
			}
		}
		length := int(min(complete-read, int64(len(buffer)))) &^ 3
		if _, err := reader.ReadAt(buffer[:length], offset+read); err != nil {
			return 0, err
		}
		fnvFourLaneStep(&hashes, buffer[:length])
		read += int64(length)
	}
	remainder := int(size - complete)
	if remainder == 0 {
		return fnvFinalize(hashes, nil), nil
	}
	if checkCancel != nil {
		if err := checkCancel(); err != nil {
			return 0, err
		}
	}
	var tailBuf [3]byte
	tail := tailBuf[:remainder]
	if _, err := reader.ReadAt(tail, offset+complete); err != nil {
		return 0, err
	}
	return fnvFinalize(hashes, tail), nil
}

func nextSpaceField(data []byte) ([]byte, []byte) {
	i := 0
	for i < len(data) && data[i] == ' ' {
		i++
	}
	start := i
	for i < len(data) && data[i] != ' ' {
		i++
	}
	return data[start:i], data[i:]
}

// parseLogicalFooterAt ports Apache Subversion 1.15.0
// subversion/libsvn_fs_fs/footer.c:svn_fs_fs__parse_footer, which splits
// strictly on ASCII space (' ') via svn_cstring_split(footer, " ", FALSE, pool)
// and rejects tabs, CR/LF, and NUL bytes inside the footer tokens.
func parseLogicalFooterAt(data []byte, base int64) (logicalFooter, error) {
	body := data[:len(data)-1]
	if bytes.IndexByte(body, 0) >= 0 {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	f0, rest := nextSpaceField(body)
	f1, rest := nextSpaceField(rest)
	f2, rest := nextSpaceField(rest)
	f3, rest := nextSpaceField(rest)
	extra, _ := nextSpaceField(rest)
	if len(f0) == 0 || len(f1) != md5.Size*2 || len(f2) == 0 || len(f3) != md5.Size*2 || len(extra) != 0 {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	l2pOffset, ok := parseNonNegInt64(f0)
	if !ok || l2pOffset >= base {
		return logicalFooter{}, corruptIndex("invalid L2P offset")
	}
	p2lOffset, ok := parseNonNegInt64(f2)
	if !ok || p2lOffset <= l2pOffset || p2lOffset >= base {
		return logicalFooter{}, corruptIndex("invalid P2L offset")
	}
	if !validHexDigest(f1, md5.Size) {
		return logicalFooter{}, corruptIndex("invalid L2P checksum")
	}
	if !validHexDigest(f3, md5.Size) {
		return logicalFooter{}, corruptIndex("invalid P2L checksum")
	}
	return logicalFooter{
		l2pOffset: l2pOffset,
		p2lOffset: p2lOffset,
		endOffset: base,
		l2pDigest: canonicalLowerHexBytes(f1),
		p2lDigest: canonicalLowerHexBytes(f3),
	}, nil
}

func parseLogicalFooter(data []byte) (logicalFooter, error) {
	if len(data) == 0 {
		return logicalFooter{}, corruptIndex("empty logical revision file")
	}
	footerLength := int(data[len(data)-1])
	if footerLength == 0 || footerLength+1 > len(data) {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	return parseLogicalFooterAt(data[len(data)-footerLength-1:], int64(len(data)-footerLength-1))
}

func checkMD5(ctx context.Context, reader io.Reader, want, name string) error {
	digest := acquireRepHash(&repMD5Pool, md5.New)
	defer releasePooledMD5(digest)
	bufPtr, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([fnvChecksumChunkSize]byte)
	}
	defer fnvChecksumBufferPool.Put(bufPtr)
	buf := bufPtr[:]
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := reader.Read(buf)
		if n < 0 || n > len(buf) {
			return errInvalidReaderCount
		}
		if n > 0 {
			_, _ = digest.Write(buf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	var sum [md5.Size]byte
	return verifyMD5Digest(digest.Sum(sum[:0]), want, name)
}

func verifyMD5Digest(sum []byte, want, name string) error {
	var got [md5.Size * 2]byte
	hex.Encode(got[:], sum)
	if !equalLowerHexFold(got[:], want) {
		return svn.NewError(svn.ErrFSCorrupt, name+" checksum mismatch")
	}
	return nil
}

func parseP2LSection(ctx context.Context, section io.Reader, sectionLen, fileSize int64, first svn.Revnum) ([]p2lEntry, error) {
	if sectionLen < int64(len(p2lIndexMarker)) {
		return nil, corruptIndex("missing P2L index marker")
	}
	br := acquireRepBufReader(section)
	defer releaseRepBufReader(br)
	var prefix [len(p2lIndexMarker)]byte
	if _, err := io.ReadFull(br, prefix[:]); err != nil {
		return nil, p2lReadOrCorruptError(err, "missing P2L index marker")
	}
	if string(prefix[:]) != p2lIndexMarker {
		return nil, corruptIndex("missing P2L index marker")
	}
	stream := varintReader{r: br, limit: sectionLen - int64(len(p2lIndexMarker))}
	pageSizes, indexedSize, err := stream.readP2LHeader(ctx, fileSize, first)
	if err != nil {
		return nil, err
	}
	if err = checkP2LPageSpan(pageSizes, stream.remaining()); err != nil {
		return nil, err
	}
	entries, ordered, err := readP2LPages(ctx, br, pageSizes, fileSize, indexedSize, first)
	if err != nil {
		return nil, err
	}
	if !ordered {
		entries, err = sortAndDeduplicateP2L(entries)
		if err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 || entries[len(entries)-1].offset+entries[len(entries)-1].size != indexedSize {
		return nil, corruptIndex("incomplete P2L page coverage")
	}
	return entries, nil
}

func checkP2LPageSpan(pageSizes []int64, payloadLeft int64) error {
	var sumPages int64
	for _, encodedSize := range pageSizes {
		if encodedSize < 0 || encodedSize > payloadLeft-sumPages {
			return corruptIndex("truncated P2L page")
		}
		sumPages += encodedSize
	}
	if sumPages != payloadLeft {
		return corruptIndex("P2L page size mismatch")
	}
	return nil
}

func readP2LPages(ctx context.Context, br io.ByteReader, pageSizes []int64, fileSize, indexedSize int64, first svn.Revnum) ([]p2lEntry, bool, error) {
	entries := make([]p2lEntry, 0, min(len(pageSizes)*8, maxP2LInitialEntries))
	ordered := true
	for _, encodedSize := range pageSizes {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		if encodedSize == 0 {
			continue
		}
		page := p2lPageReader{varintReader: varintReader{r: br, limit: encodedSize}, revision: int64(first)}
		var pageOrdered bool
		var err error
		entries, pageOrdered, err = page.readEntries(ctx, fileSize, indexedSize, entries)
		if err != nil {
			return nil, false, err
		}
		ordered = ordered && pageOrdered
	}
	return entries, ordered, nil
}

func sortAndDeduplicateP2L(entries []p2lEntry) ([]p2lEntry, error) {
	slices.SortFunc(entries, func(i, j p2lEntry) int { return cmp.Compare(i.offset, j.offset) })
	out := entries[:0]
	for _, e := range entries {
		if len(out) > 0 && out[len(out)-1].offset == e.offset {
			if out[len(out)-1] != e {
				return nil, corruptIndex("inconsistent duplicate P2L entry")
			}
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func p2lReadOrCorruptError(err error, detail string) error {
	if err != nil && !errors.Is(err, svn.ErrFSCorrupt) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	return corruptIndex(detail)
}

func (reader *varintReader) readP2LHeader(ctx context.Context, fileSize int64, first svn.Revnum) ([]int64, int64, error) {
	firstRevision, err := reader.unsigned()
	if err != nil || first < 0 || firstRevision != uint64(first) {
		return nil, 0, p2lReadOrCorruptError(err, "invalid P2L first revision")
	}
	declaredSize, err := reader.unsigned()
	if err != nil || fileSize <= 0 || declaredSize == 0 || declaredSize != uint64(fileSize) {
		return nil, 0, p2lReadOrCorruptError(err, "P2L file size mismatch")
	}
	pageSize, err := reader.unsigned()
	if err != nil || !powerOfTwoUnsigned(pageSize) || pageSize > uint64(math.MaxInt) {
		return nil, 0, p2lReadOrCorruptError(err, "invalid P2L page size")
	}
	pageCount, err := reader.unsigned()
	wantPages := (declaredSize-1)/pageSize + 1
	maxPageSlices := uint64(math.MaxInt) / 8
	rem := reader.remaining()
	if err != nil || pageCount != wantPages || pageCount > maxPageSlices || int64(pageCount) > rem {
		return nil, 0, p2lReadOrCorruptError(err, "invalid P2L page count")
	}
	pageSizes := make([]int64, 0, min(pageCount, maxP2LInitialEntries))
	for range pageCount {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		sz, readErr := reader.unsigned()
		if readErr != nil || sz > math.MaxInt64 {
			return nil, 0, p2lReadOrCorruptError(readErr, "invalid P2L page size")
		}
		pageSizes = append(pageSizes, int64(sz))
	}
	indexedSize := pageCount * pageSize
	if pageCount > math.MaxUint64/pageSize || indexedSize > math.MaxInt64 {
		return nil, 0, corruptIndex("overflowing P2L index size")
	}
	return pageSizes, int64(indexedSize), nil
}

// Both deltas restart on each page, even for entries spanning multiple pages.
type p2lPageReader struct {
	varintReader
	compound int64
	revision int64
}

func appendP2LEntry(entries []p2lEntry, entry p2lEntry) ([]p2lEntry, bool, error) {
	if len(entries) == 0 {
		return append(entries, entry), true, nil
	}
	last := entries[len(entries)-1]
	if entry.offset == last.offset {
		if last != entry {
			return nil, false, corruptIndex("inconsistent duplicate P2L entry")
		}
		return entries, true, nil
	}
	return append(entries, entry), entry.offset > last.offset, nil
}

func (page *p2lPageReader) readEntries(ctx context.Context, fileSize, indexedSize int64, entries []p2lEntry) ([]p2lEntry, bool, error) {
	start, err := page.unsigned()
	if err != nil || start > math.MaxInt64 || int64(start) > fileSize {
		return nil, false, p2lReadOrCorruptError(err, "invalid P2L item offset")
	}
	offset := int64(start)
	ordered := true
	for page.remaining() > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		entry, readErr := page.readEntry(offset, indexedSize)
		if readErr != nil {
			return nil, false, readErr
		}
		// index.c:2023-2032 emits a zero-length filler on exact page boundaries.
		if entry.size == 0 && (entry.kind != 0 || offset != fileSize || offset != indexedSize) {
			return nil, false, corruptIndex("invalid zero-sized P2L item")
		}
		var stepOrdered bool
		entries, stepOrdered, err = appendP2LEntry(entries, entry)
		if err != nil {
			return nil, false, err
		}
		ordered = ordered && stepOrdered
		offset += entry.size
	}
	return entries, ordered, nil
}

func (page *p2lPageReader) readEntry(offset, indexedSize int64) (p2lEntry, error) {
	size, err := page.unsigned()
	if err != nil || size > math.MaxInt64 || offset > indexedSize-int64(size) {
		return p2lEntry{}, p2lReadOrCorruptError(err, "invalid P2L item size")
	}
	page.compound, err = page.readDelta(page.compound, "item")
	if err != nil {
		return p2lEntry{}, err
	}
	if page.compound < 0 || page.compound&p2lTypeMask > p2lChanges {
		return p2lEntry{}, corruptIndex("invalid P2L item type")
	}
	page.revision, err = page.readDelta(page.revision, "revision")
	if err != nil {
		return p2lEntry{}, err
	}
	checksum, err := page.unsigned()
	if err != nil || checksum > math.MaxUint32 || page.revision < 0 {
		return p2lEntry{}, p2lReadOrCorruptError(err, "invalid P2L entry")
	}
	return p2lEntry{
		offset: offset, size: int64(size), kind: uint64(page.compound & p2lTypeMask),
		checksum: uint32(checksum), revision: svn.Revnum(page.revision), item: page.compound >> p2lItemShift,
	}, nil
}

func (page *p2lPageReader) readDelta(previous int64, field string) (int64, error) {
	delta, err := page.signed()
	if err != nil {
		return 0, err
	}
	if delta > 0 && previous > math.MaxInt64-delta || delta < 0 && previous < math.MinInt64-delta {
		return 0, corruptIndex("overflowing P2L " + field)
	}
	return previous + delta, nil
}

func allZero(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}

func fnv1a32x4(data []byte) uint32 {
	hashes := [4]uint32{fnv32Basis, fnv32Basis, fnv32Basis, fnv32Basis}
	complete := len(data) &^ 3
	fnvFourLaneStep(&hashes, data[:complete])
	return fnvFinalize(hashes, data[complete:])
}

func powerOfTwoUnsigned(value uint64) bool { return value != 0 && value&(value-1) == 0 }

type varintReader struct {
	r     io.ByteReader
	read  int64
	limit int64
}

func newSliceVarintReader(data []byte) varintReader {
	return varintReader{r: bytes.NewReader(data), limit: int64(len(data))}
}

func (reader *varintReader) remaining() int64 {
	return max(reader.limit-reader.read, 0)
}

func (reader *varintReader) unsigned() (uint64, error) {
	var value uint64
	for shift := uint(0); shift < 64; shift += 7 {
		if reader.read >= reader.limit {
			return 0, corruptIndex("truncated index integer")
		}
		current, err := reader.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return 0, corruptIndex("truncated index integer")
			}
			return 0, fmt.Errorf("read index byte: %w", err)
		}
		reader.read++
		if shift == 63 && current > 1 {
			break
		}
		value |= uint64(current&0x7f) << shift
		if current&0x80 == 0 {
			return value, nil
		}
	}
	return 0, corruptIndex("overflowing index integer")
}

func (reader *varintReader) signed() (int64, error) {
	value, err := reader.unsigned()
	if err != nil {
		return 0, err
	}
	return int64(value>>1) ^ -int64(value&1), nil
}
