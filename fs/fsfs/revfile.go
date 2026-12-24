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

	"github.com/otuschhoff/go-svn/svn"
)

const maxCachedRevFiles = 16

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
	entries []*cachedRevFile // MRU at index 0
}

func revFileMatchesDisk(entry *cachedRevFile, diskInfo os.FileInfo, statErr error) bool {
	return statErr == nil && os.SameFile(entry.info, diskInfo) &&
		entry.size == diskInfo.Size() && entry.info.ModTime().Equal(diskInfo.ModTime())
}

func (c *revFileCache) get(key string) *cachedRevFile {
	diskInfo, statErr := os.Stat(key)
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
	var evict *os.File
	c.mu.Lock()
	for i, existing := range c.entries {
		if existing.key == entry.key {
			if i > 0 {
				copy(c.entries[1:i+1], c.entries[:i])
				c.entries[0] = existing
			}
			existing.refs++
			c.mu.Unlock()
			_ = entry.file.Close()
			return existing
		}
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
			evict = victim.file
		}
	}
	c.mu.Unlock()
	if evict != nil {
		_ = evict.Close()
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
	if start < 0 || end < start || end > file.size || end-start > int64(^uint(0)>>1) {
		return nil, corruptIndex("invalid revision file range")
	}
	if size := file.blockSize; size > 0 && start < end && start/size == (end-1)/size {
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
	const maxRecordSize = 16 * 1024 * 1024
	end := file.end
	if file.index != nil {
		end = file.index.footer.l2pOffset
	}
	// cached_data.c:487 reads a single node record, not the rest of the revision.
	for size := int64(512); size <= maxRecordSize; size *= 2 {
		data, err := file.readRange(ctx, offset, min(end, offset+size))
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

func (filesystem *FS) cachedRevisionFile(ctx context.Context, pool *revFileCache, revision svn.Revnum) *revisionFile {
	path, start, end, err := filesystem.revisionPath(ctx, revision)
	if err != nil {
		return nil
	}
	entry := pool.get(path)
	if entry == nil {
		return nil
	}
	if end == 0 {
		end = entry.size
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
	if revision < 0 {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	// Windows forbids unlinking files with open handles, which breaks temp-dir
	// cleanup and external packing when callers omit FS.Close(). Keep revfile
	// handle caching enabled on POSIX platforms only.
	if runtime.GOOS == "windows" {
		file, _, err := filesystem.openRevisionUncached(ctx, revision)
		return file, err
	}
	pool := filesystem.ensureRevFileCache()
	if cached := filesystem.cachedRevisionFile(ctx, pool, revision); cached != nil {
		return cached, nil
	}
	file, info, err := filesystem.openRevisionUncached(ctx, revision)
	if err != nil {
		return nil, err
	}
	entry := pool.put(&cachedRevFile{
		key:   file.reader.Name(),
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

func (filesystem *FS) openRevisionUncached(ctx context.Context, revision svn.Revnum) (*revisionFile, os.FileInfo, error) {
	file, info, err := filesystem.openRevisionData(ctx, revision)
	if err != nil {
		return nil, nil, err
	}
	if filesystem.format.Addressing == AddressingLogical {
		filesystem.attachBlockCache(file)
		if err := filesystem.readIndex(ctx, file, file.reader.Name(), info); err != nil {
			_ = file.reader.Close()
			return nil, nil, err
		}
	}
	return file, info, nil
}

func (filesystem *FS) openRevisionData(ctx context.Context, revision svn.Revnum) (*revisionFile, os.FileInfo, error) {
	if revision < 0 {
		return nil, nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	for attempt := range 2 {
		minimum := filesystem.MinUnpackedRevision()
		path, start, end, err := filesystem.revisionPath(ctx, revision)
		if err != nil {
			return nil, nil, err
		}
		// Keep this descriptor through index and payload reads: pack may unlink path.
		reader, openErr := os.Open(path) //nolint:gosec // repository-internal revision file path
		if openErr != nil {
			retry, retryErr := filesystem.shouldRetryPackedOpen(revision, minimum, attempt, openErr)
			if retry {
				continue
			}
			return nil, nil, retryErr
		}
		info, statErr := reader.Stat()
		if statErr != nil {
			_ = reader.Close()
			return nil, nil, fmt.Errorf("stat revision file: %w", statErr)
		}
		if end == 0 {
			end = info.Size()
		}
		file := &revisionFile{reader: reader, size: info.Size(), start: start, end: end, first: revision, count: 1}
		if filepath.Base(path) == "pack" {
			file.count = filesystem.format.ShardSize
			file.first = revision - revision%svn.Revnum(file.count)
		}
		return file, info, nil
	}
	return nil, nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
}

func (filesystem *FS) shouldRetryPackedOpen(revision, minimum svn.Revnum, attempt int, openErr error) (bool, error) {
	if !errors.Is(openErr, os.ErrNotExist) {
		return false, fmt.Errorf("open revision %d: %w", revision, openErr)
	}
	if attempt == 0 && revision >= minimum && filesystem.format.Layout == LayoutSharded && filesystem.format.Number >= 4 {
		n, readErr := readNumber(filepath.Join(filesystem.path, "db", "min-unpacked-rev"))
		if readErr != nil || n < 0 || n%filesystem.format.ShardSize != 0 {
			return false, svn.NewError(svn.ErrFSCorrupt, "invalid min-unpacked-rev")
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

func (filesystem *FS) revisionPath(ctx context.Context, revision svn.Revnum) (string, int64, int64, error) {
	base := filepath.Join(filesystem.path, "db", "revs")
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join(base, strconv.FormatInt(int64(revision), 10)), 0, 0, nil
	}
	shard := int64(revision) / filesystem.format.ShardSize
	shardText := strconv.FormatInt(shard, 10)
	if revision >= filesystem.MinUnpackedRevision() {
		return filepath.Join(base, shardText, strconv.FormatInt(int64(revision), 10)), 0, 0, nil
	}
	packDir := filepath.Join(base, shardText+".pack")
	pack := filepath.Join(packDir, "pack")
	if filesystem.format.Addressing == AddressingLogical {
		return pack, 0, 0, nil
	}
	offsets, err := filesystem.loadPackManifest(ctx, shardText, filepath.Join(packDir, "manifest"))
	if err != nil {
		return "", 0, 0, err
	}
	index := int64(revision) % filesystem.format.ShardSize
	if index < 0 || index >= int64(len(offsets)) {
		return "", 0, 0, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("revision %d missing from pack manifest", revision))
	}
	var end int64
	if index+1 < int64(len(offsets)) {
		end = offsets[index+1]
	}
	return pack, offsets[index], end, nil
}

const (
	// maxPackManifestBytes caps repository pack manifest reads so a corrupt
	// manifest file cannot cause unbounded memory allocation.
	maxPackManifestBytes int64 = 16 << 20
	// physicalTrailerTailBytes is the tail window scanned for the physical
	// revision file trailer line ("<root-offset> <changes-offset>\n").
	physicalTrailerTailBytes int64 = 4096
)

func readBoundedFile(name string, limit int64) ([]byte, error) {
	file, err := os.Open(name) //nolint:gosec // repository-internal metadata path
	if err != nil {
		return nil, fmt.Errorf("open metadata file %q: %w", name, err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read metadata file %q: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, corruptIndex("metadata file exceeds maximum size")
	}
	return data, nil
}

func (filesystem *FS) loadPackManifest(ctx context.Context, shardText, manifestPath string) ([]int64, error) {
	key := filesystem.cachePrefix + ":" + shardText
	return filesystem.manifests.getOrLoad(ctx, key, func(context.Context) ([]int64, int, error) {
		manifest, err := readBoundedFile(manifestPath, maxPackManifestBytes)
		if err != nil {
			if errors.Is(err, svn.ErrFSCorrupt) {
				return nil, 0, err
			}
			return nil, 0, fmt.Errorf("read pack manifest: %w", err)
		}
		fields := strings.Fields(string(manifest))
		if filesystem.format.ShardSize > 0 && int64(len(fields)) > filesystem.format.ShardSize {
			return nil, 0, corruptIndex("pack manifest exceeds shard size")
		}
		offsets := make([]int64, len(fields))
		for i, field := range fields {
			parsed, parseErr := strconv.ParseInt(field, 10, 64)
			if parseErr != nil || parsed < 0 {
				return nil, 0, corruptIndex("invalid pack manifest")
			}
			offsets[i] = parsed
		}
		return offsets, manifestBaseCost + len(key) + manifestOffsetCost*cap(offsets), nil
	})
}

func (file *revisionFile) physicalTrailer(ctx context.Context) (int64, int64, error) {
	data, err := file.readRange(ctx, max(file.start, file.end-physicalTrailerTailBytes), file.end)
	if err != nil {
		return 0, 0, err
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	lineStart := bytes.LastIndexByte(data, '\n') + 1
	fields := strings.Fields(string(data[lineStart:]))
	if len(fields) != 2 {
		return 0, 0, corruptIndex("invalid physical revision trailer")
	}
	root, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, 0, corruptIndex("invalid root offset")
	}
	changes, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, 0, corruptIndex("invalid changes offset")
	}
	return file.start + root, file.start + changes, nil
}

func readFooter(reader io.ReaderAt, size int64) (logicalFooter, error) {
	if size < 2 {
		return logicalFooter{}, corruptIndex("empty logical revision file")
	}
	last := []byte{0}
	if _, err := reader.ReadAt(last, size-1); err != nil {
		return logicalFooter{}, err
	}
	footerLength := int64(last[0])
	if footerLength == 0 || footerLength+1 > size {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	footerData := make([]byte, footerLength+1)
	if _, err := reader.ReadAt(footerData, size-footerLength-1); err != nil {
		return logicalFooter{}, err
	}
	return parseLogicalFooterAt(footerData, size-footerLength-1)
}

func corruptIndex(detail string) error {
	return svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": "+detail)
}

func validateLogicalIndexesReader(ctx context.Context, reader io.ReaderAt, dataSize int64, locations map[svn.Revnum][]int64, entries []p2lEntry) error {
	var end int64
	buffer := make([]byte, 64*1024)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := entry.validate(reader, end, dataSize, locations, buffer); err != nil {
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

func (entry p2lEntry) validate(reader io.ReaderAt, start, dataSize int64, locations map[svn.Revnum][]int64, buffer []byte) error {
	if (entry.kind == p2lChanges) != (entry.item == 1) {
		return corruptIndex("invalid changes item type")
	}
	if entry.offset != start {
		return corruptIndex("P2L entries do not cover the revision data")
	}
	if entry.size < 0 || entry.offset > math.MaxInt64-entry.size {
		return corruptIndex("invalid P2L item range")
	}
	if entry.kind == 0 {
		return entry.validateUnused(reader, dataSize, buffer)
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
	checksum, err := checksumRange(reader, entry.offset, entry.size, buffer)
	if err != nil {
		return err
	}
	if checksum != entry.checksum {
		return corruptIndex("P2L item checksum mismatch")
	}
	return nil
}

func (entry p2lEntry) validateUnused(reader io.ReaderAt, dataSize int64, buffer []byte) error {
	valid := entry.item == 0 && entry.checksum == 0
	if valid && entry.offset < dataSize {
		var err error
		valid, err = readerRangeAllZero(reader, entry.offset, min(entry.size, dataSize-entry.offset), buffer)
		if err != nil {
			return err
		}
	}
	if !valid {
		return corruptIndex("invalid unused P2L entry")
	}
	return nil
}

func readerRangeAllZero(reader io.ReaderAt, offset, size int64, buffer []byte) (bool, error) {
	for size > 0 {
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
	return checksumRange(reader, offset, size, buf[:])
}

func checksumRange(reader io.ReaderAt, offset, size int64, buffer []byte) (uint32, error) {
	const (
		basis = uint32(2166136261)
		prime = uint32(0x01000193)
	)
	hashes := [4]uint32{basis, basis, basis, basis}
	complete := size &^ 3
	for read := int64(0); read < complete; {
		length := int(min(complete-read, int64(len(buffer))))
		length &^= 3
		if _, err := reader.ReadAt(buffer[:length], offset+read); err != nil {
			return 0, err
		}
		for index := 0; index < length; index += 4 {
			for lane := range hashes {
				hashes[lane] = (hashes[lane] ^ uint32(buffer[index+lane])) * prime
			}
		}
		read += int64(length)
	}
	var combinedBuf [19]byte
	for index, hash := range hashes {
		binary.BigEndian.PutUint32(combinedBuf[index*4:], hash)
	}
	combinedLen := 16
	if remainder := size - complete; remainder != 0 {
		trailing := combinedBuf[combinedLen : combinedLen+int(remainder)]
		if _, err := reader.ReadAt(trailing, offset+complete); err != nil {
			return 0, err
		}
		combinedLen += int(remainder)
	}
	result := basis
	for _, value := range combinedBuf[:combinedLen] {
		result = (result ^ uint32(value)) * prime
	}
	return result, nil
}

func parseLogicalFooterAt(data []byte, base int64) (logicalFooter, error) {
	fields := strings.Fields(string(data[:len(data)-1]))
	if len(fields) != 4 || len(fields[1]) != md5.Size*2 || len(fields[3]) != md5.Size*2 {
		return logicalFooter{}, corruptIndex("invalid logical revision footer")
	}
	l2pOffset, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || l2pOffset < 0 || l2pOffset >= base {
		return logicalFooter{}, corruptIndex("invalid L2P offset")
	}
	p2lOffset, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || p2lOffset <= l2pOffset || p2lOffset >= base {
		return logicalFooter{}, corruptIndex("invalid P2L offset")
	}
	if _, err := hex.DecodeString(fields[1]); err != nil {
		return logicalFooter{}, corruptIndex("invalid L2P checksum")
	}
	if _, err := hex.DecodeString(fields[3]); err != nil {
		return logicalFooter{}, corruptIndex("invalid P2L checksum")
	}
	return logicalFooter{l2pOffset: l2pOffset, p2lOffset: p2lOffset, endOffset: base, l2pDigest: fields[1], p2lDigest: fields[3]}, nil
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

func checkMD5(reader io.Reader, want, name string) error {
	digest := md5.New()
	if _, err := io.Copy(digest, reader); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), want) {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("%s checksum mismatch", name))
	}
	return nil
}

func parseP2L(index []byte, fileSize int64, first svn.Revnum) ([]p2lEntry, error) {
	if !bytes.HasPrefix(index, []byte("P2L-INDEX\n")) {
		return nil, corruptIndex("missing P2L index marker")
	}
	reader := varintReader{data: index[len("P2L-INDEX\n"):]}
	pageSizes, indexedSize, err := reader.readP2LHeader(fileSize, first)
	if err != nil {
		return nil, err
	}
	data := reader.data[reader.index:]
	byOffset := make(map[int64]p2lEntry)
	for _, encodedSize := range pageSizes {
		if encodedSize > uint64(len(data)) {
			return nil, corruptIndex("truncated P2L page")
		}
		if encodedSize == 0 {
			continue
		}
		page := p2lPageReader{varintReader: varintReader{data: data[:encodedSize]}, revision: int64(first)}
		if pageErr := page.readEntries(fileSize, indexedSize, byOffset); pageErr != nil {
			return nil, pageErr
		}
		data = data[encodedSize:]
	}
	if len(data) != 0 {
		return nil, corruptIndex("P2L page size mismatch")
	}
	result := make([]p2lEntry, 0, len(byOffset))
	for _, entry := range byOffset {
		result = append(result, entry)
	}
	slices.SortFunc(result, func(i, j p2lEntry) int { return cmp.Compare(i.offset, j.offset) })
	if len(result) == 0 || result[len(result)-1].offset+result[len(result)-1].size != indexedSize {
		return nil, corruptIndex("incomplete P2L page coverage")
	}
	return result, nil
}

func (reader *varintReader) readP2LHeader(fileSize int64, first svn.Revnum) ([]uint64, int64, error) {
	firstRevision, err := reader.unsigned()
	if err != nil || first < 0 || firstRevision != uint64(first) {
		return nil, 0, corruptIndex("invalid P2L first revision")
	}
	declaredSize, err := reader.unsigned()
	if err != nil || fileSize < 0 || declaredSize != uint64(fileSize) {
		return nil, 0, corruptIndex("P2L file size mismatch")
	}
	pageSize, err := reader.unsigned()
	if err != nil || !powerOfTwoUnsigned(pageSize) {
		return nil, 0, corruptIndex("invalid P2L page size")
	}
	pageCount, err := reader.unsigned()
	wantPages := (declaredSize-1)/pageSize + 1
	if err != nil || declaredSize == 0 || pageCount != wantPages || pageCount > uint64(len(reader.data[reader.index:])) {
		return nil, 0, corruptIndex("invalid P2L page count")
	}
	pageSizes := make([]uint64, pageCount)
	for page := range pageSizes {
		pageSizes[page], err = reader.unsigned()
		if err != nil {
			return nil, 0, err
		}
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

func (page *p2lPageReader) readEntries(fileSize, indexedSize int64, byOffset map[int64]p2lEntry) error {
	start, err := page.unsigned()
	if err != nil || start > math.MaxInt64 || int64(start) > fileSize {
		return corruptIndex("invalid P2L item offset")
	}
	offset := int64(start)
	for page.index < len(page.data) {
		entry, readErr := page.readEntry(offset, indexedSize)
		if readErr != nil {
			return readErr
		}
		// index.c:2023-2032 emits a zero-length filler on exact page boundaries.
		if entry.size == 0 && (entry.kind != 0 || offset != fileSize || offset != indexedSize) {
			return corruptIndex("invalid zero-sized P2L item")
		}
		if previous, exists := byOffset[offset]; exists && previous != entry {
			return corruptIndex("inconsistent duplicate P2L entry")
		}
		byOffset[offset] = entry
		offset += entry.size
	}
	return nil
}

func (page *p2lPageReader) readEntry(offset, indexedSize int64) (p2lEntry, error) {
	size, err := page.unsigned()
	if err != nil || size > math.MaxInt64 || offset > indexedSize-int64(size) {
		return p2lEntry{}, corruptIndex("invalid P2L item size")
	}
	page.compound, err = page.readDelta(page.compound, "item")
	if err != nil {
		return p2lEntry{}, err
	}
	if page.compound < 0 || page.compound&7 > 6 {
		return p2lEntry{}, corruptIndex("invalid P2L item type")
	}
	page.revision, err = page.readDelta(page.revision, "revision")
	if err != nil {
		return p2lEntry{}, err
	}
	checksum, err := page.unsigned()
	if err != nil || checksum > math.MaxUint32 || page.revision < 0 {
		return p2lEntry{}, corruptIndex("invalid P2L entry")
	}
	return p2lEntry{
		offset: offset, size: int64(size), kind: uint64(page.compound & 7),
		checksum: uint32(checksum), revision: svn.Revnum(page.revision), item: page.compound / 8,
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
	const (
		basis = uint32(2166136261)
		prime = uint32(0x01000193)
	)
	hashes := [4]uint32{basis, basis, basis, basis}
	complete := len(data) &^ 3
	for index := 0; index < complete; index += 4 {
		for lane := range hashes {
			hashes[lane] = (hashes[lane] ^ uint32(data[index+lane])) * prime
		}
	}
	combined := make([]byte, 16, 19)
	for index, hash := range hashes {
		binary.BigEndian.PutUint32(combined[index*4:], hash)
	}
	combined = append(combined, data[complete:]...)
	result := basis
	for _, value := range combined {
		result = (result ^ uint32(value)) * prime
	}
	return result
}

func powerOfTwoUnsigned(value uint64) bool { return value != 0 && value&(value-1) == 0 }

type varintReader struct {
	data  []byte
	index int
}

func (reader *varintReader) unsigned() (uint64, error) {
	var value uint64
	for shift := uint(0); shift < 64; shift += 7 {
		if reader.index >= len(reader.data) {
			return 0, corruptIndex("truncated index integer")
		}
		current := reader.data[reader.index]
		reader.index++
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
	if value&1 == 0 {
		return int64(value >> 1), nil
	}
	return -int64(value>>1) - 1, nil
}
