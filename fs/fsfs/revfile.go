package fsfs

import (
	"bytes"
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
	"sort"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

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

func (file *revisionFile) readRange(start, end int64) ([]byte, error) {
	if start < 0 || end < start || end > file.size || end-start > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("%w: invalid revision file range", svn.ErrFSCorrupt)
	}
	if size := file.blockSize; size > 0 && start < end && start/size == (end-1)/size {
		base := start / size * size
		key := pageKey{file.index.generation, base}
		block, err := file.blocks.getOrLoad(context.Background(), key, func(context.Context) ([]byte, int, error) {
			loaded := make([]byte, min(size, file.size-base))
			if _, readErr := file.reader.ReadAt(loaded, base); readErr != nil {
				return nil, 0, fmt.Errorf("read revision block: %w", readErr)
			}
			return loaded, 192 + len(loaded), nil
		})
		if err != nil {
			return nil, err
		}
		return block[start-base : end-base : end-base], nil
	}
	data := make([]byte, int(end-start))
	if _, err := file.reader.ReadAt(data, start); err != nil {
		return nil, errctx.Wrap("read revision data", err)
	}
	return data, nil
}

func (file *revisionFile) recordData(offset int64) ([]byte, error) {
	const maxRecordSize = 16 * 1024 * 1024
	end := file.end
	if file.index != nil {
		end = file.index.footer.l2pOffset
	}
	// cached_data.c:487 reads a single node record, not the rest of the revision.
	for size := int64(512); size <= maxRecordSize; size *= 2 {
		data, err := file.readRange(offset, min(end, offset+size))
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
	return nil, fmt.Errorf("%w: node-revision record is too large or incomplete", svn.ErrFSCorrupt)
}

func (filesystem *FS) openRevision(revision svn.Revnum) (*revisionFile, error) {
	file, info, err := filesystem.openRevisionData(revision)
	if err != nil {
		return nil, err
	}
	if filesystem.format.Addressing == AddressingLogical {
		if size := filesystem.config.BlockSize; size > 0 && size <= int64(filesystem.blocks.budget)-192 {
			file.blocks = &filesystem.blocks
			file.blockSize = size
		}
		if err := filesystem.readIndex(file, file.reader.Name(), info); err != nil {
			_ = file.reader.Close()
			return nil, err
		}
	}
	return file, nil
}

func (filesystem *FS) openRevisionData(revision svn.Revnum) (*revisionFile, os.FileInfo, error) {
	if revision < 0 {
		return nil, nil, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
	}
	for attempt := range 2 {
		minimum := filesystem.MinUnpackedRevision()
		path, start, end, err := filesystem.revisionPath(revision)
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
	return nil, nil, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
}

func (filesystem *FS) shouldRetryPackedOpen(revision, minimum svn.Revnum, attempt int, openErr error) (bool, error) {
	if !errors.Is(openErr, os.ErrNotExist) {
		return false, fmt.Errorf("open revision %d: %w", revision, openErr)
	}
	if attempt == 0 && revision >= minimum && filesystem.format.Layout == LayoutSharded && filesystem.format.Number >= 4 {
		n, readErr := readNumber(filepath.Join(filesystem.path, "db", "min-unpacked-rev"))
		if readErr != nil || n < 0 || n%filesystem.format.ShardSize != 0 {
			return false, fmt.Errorf("%w: invalid min-unpacked-rev", svn.ErrFSCorrupt)
		}
		if int64(revision) < n {
			filesystem.advanceMinUnpackedRev(n)
			return true, nil
		}
	}
	return false, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
}

func (filesystem *FS) advanceMinUnpackedRev(next int64) {
	for {
		cur := filesystem.minUnpackedRev.Load()
		if cur >= next || filesystem.minUnpackedRev.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (filesystem *FS) revisionPath(revision svn.Revnum) (string, int64, int64, error) {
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
	offsets, err := filesystem.loadPackManifest(shardText, filepath.Join(packDir, "manifest"))
	if err != nil {
		return "", 0, 0, err
	}
	index := int64(revision) % filesystem.format.ShardSize
	if index < 0 || index >= int64(len(offsets)) {
		return "", 0, 0, fmt.Errorf("%w: revision %d missing from pack manifest", svn.ErrFSCorrupt, revision)
	}
	var end int64
	if index+1 < int64(len(offsets)) {
		end = offsets[index+1]
	}
	return pack, offsets[index], end, nil
}

func (filesystem *FS) loadPackManifest(shardText, manifestPath string) ([]int64, error) {
	key := filesystem.cachePrefix + ":" + shardText
	return filesystem.manifests.getOrLoad(context.Background(), key, func(context.Context) ([]int64, int, error) {
		manifest, err := os.ReadFile(manifestPath) //nolint:gosec // repository-internal pack manifest path
		if err != nil {
			return nil, 0, fmt.Errorf("read pack manifest: %w", err)
		}
		fields := strings.Fields(string(manifest))
		offsets := make([]int64, len(fields))
		for i, field := range fields {
			parsed, parseErr := strconv.ParseInt(field, 10, 64)
			if parseErr != nil || parsed < 0 {
				return nil, 0, fmt.Errorf("%w: invalid pack manifest", svn.ErrFSCorrupt)
			}
			offsets[i] = parsed
		}
		return offsets, 128 + len(key) + 8*cap(offsets), nil
	})
}

func (file *revisionFile) physicalTrailer() (int64, int64, error) {
	data, err := file.readRange(max(file.start, file.end-4096), file.end)
	if err != nil {
		return 0, 0, err
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	lineStart := bytes.LastIndexByte(data, '\n') + 1
	fields := strings.Fields(string(data[lineStart:]))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("%w: invalid physical revision trailer", svn.ErrFSCorrupt)
	}
	root, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid root offset", svn.ErrFSCorrupt)
	}
	changes, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid changes offset", svn.ErrFSCorrupt)
	}
	return file.start + root, file.start + changes, nil
}

func readFooter(reader io.ReaderAt, size int64) (logicalFooter, error) {
	if size < 2 {
		return logicalFooter{}, fmt.Errorf("%w: empty logical revision file", svn.ErrFSCorrupt)
	}
	last := []byte{0}
	if _, err := reader.ReadAt(last, size-1); err != nil {
		return logicalFooter{}, errctx.Wrap("read revision footer length", err)
	}
	footerLength := int64(last[0])
	if footerLength == 0 || footerLength+1 > size {
		return logicalFooter{}, fmt.Errorf("%w: invalid logical revision footer", svn.ErrFSCorrupt)
	}
	footerData := make([]byte, footerLength+1)
	if _, err := reader.ReadAt(footerData, size-footerLength-1); err != nil {
		return logicalFooter{}, errctx.Wrap("read revision footer", err)
	}
	return parseLogicalFooterAt(footerData, size-footerLength-1)
}

func validateLogicalIndexesReader(ctx context.Context, reader io.ReaderAt, dataSize int64, locations map[svn.Revnum][]int64, entries []p2lEntry) error {
	var end int64
	buffer := make([]byte, 64*1024)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errctx.Wrap("verify P2L entries", err)
		}
		if err := entry.validate(reader, end, dataSize, locations, buffer); err != nil {
			return err
		}
		end = entry.offset + entry.size
	}
	if end < dataSize || len(entries) == 0 || entries[len(entries)-1].kind != 0 {
		return fmt.Errorf("%w: P2L index does not cover the final page", svn.ErrFSCorrupt)
	}
	for _, items := range locations {
		for _, offset := range items {
			if offset >= 0 {
				return fmt.Errorf("%w: L2P item missing from P2L", svn.ErrFSCorrupt)
			}
		}
	}
	return nil
}

func (entry p2lEntry) validate(reader io.ReaderAt, start, dataSize int64, locations map[svn.Revnum][]int64, buffer []byte) error {
	if (entry.kind == p2lChanges) != (entry.item == 1) {
		return fmt.Errorf("%w: invalid changes item type", svn.ErrFSCorrupt)
	}
	if entry.offset != start {
		return fmt.Errorf("%w: P2L entries do not cover the revision data", svn.ErrFSCorrupt)
	}
	if entry.size < 0 || entry.offset > math.MaxInt64-entry.size {
		return fmt.Errorf("%w: invalid P2L item range", svn.ErrFSCorrupt)
	}
	if entry.kind == 0 {
		return entry.validateUnused(reader, dataSize, buffer)
	}
	if entry.offset+entry.size > dataSize {
		return fmt.Errorf("%w: P2L item extends beyond revision data", svn.ErrFSCorrupt)
	}
	items := locations[entry.revision]
	if entry.item < 0 || entry.item >= int64(len(items)) || items[entry.item] != entry.offset {
		return fmt.Errorf("%w: L2P and P2L indexes disagree", svn.ErrFSCorrupt)
	}
	// Consume only verified mappings; any left over fail the reverse check.
	items[entry.item] = -1
	checksum, err := checksumRange(reader, entry.offset, entry.size, buffer)
	if err != nil {
		return err
	}
	if checksum != entry.checksum {
		return fmt.Errorf("%w: P2L item checksum mismatch", svn.ErrFSCorrupt)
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
		return fmt.Errorf("%w: invalid unused P2L entry", svn.ErrFSCorrupt)
	}
	return nil
}

func readerRangeAllZero(reader io.ReaderAt, offset, size int64, buffer []byte) (bool, error) {
	for size > 0 {
		length := int(min(size, int64(len(buffer))))
		if _, err := reader.ReadAt(buffer[:length], offset); err != nil {
			return false, errctx.Wrap("read unused P2L data", err)
		}
		if !allZero(buffer[:length]) {
			return false, nil
		}
		offset += int64(length)
		size -= int64(length)
	}
	return true, nil
}

func fnv1a32x4Reader(reader io.ReaderAt, offset, size int64) (uint32, error) {
	return checksumRange(reader, offset, size, make([]byte, 64*1024))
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
			return 0, errctx.Wrap("read P2L item for checksum", err)
		}
		for index := 0; index < length; index += 4 {
			for lane := range hashes {
				hashes[lane] = (hashes[lane] ^ uint32(buffer[index+lane])) * prime
			}
		}
		read += int64(length)
	}
	combined := make([]byte, 16, 19)
	for index, hash := range hashes {
		binary.BigEndian.PutUint32(combined[index*4:], hash)
	}
	if remainder := size - complete; remainder != 0 {
		trailing := buffer[:remainder]
		if _, err := reader.ReadAt(trailing, offset+complete); err != nil {
			return 0, errctx.Wrap("read P2L item checksum tail", err)
		}
		combined = append(combined, trailing...)
	}
	result := basis
	for _, value := range combined {
		result = (result ^ uint32(value)) * prime
	}
	return result, nil
}

func parseLogicalFooterAt(data []byte, base int64) (logicalFooter, error) {
	fields := strings.Fields(string(data[:len(data)-1]))
	if len(fields) != 4 || len(fields[1]) != md5.Size*2 || len(fields[3]) != md5.Size*2 {
		return logicalFooter{}, fmt.Errorf("%w: invalid logical revision footer", svn.ErrFSCorrupt)
	}
	l2pOffset, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || l2pOffset < 0 || l2pOffset >= base {
		return logicalFooter{}, fmt.Errorf("%w: invalid L2P offset", svn.ErrFSCorrupt)
	}
	p2lOffset, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || p2lOffset <= l2pOffset || p2lOffset >= base {
		return logicalFooter{}, fmt.Errorf("%w: invalid P2L offset", svn.ErrFSCorrupt)
	}
	if _, err := hex.DecodeString(fields[1]); err != nil {
		return logicalFooter{}, fmt.Errorf("%w: invalid L2P checksum", svn.ErrFSCorrupt)
	}
	if _, err := hex.DecodeString(fields[3]); err != nil {
		return logicalFooter{}, fmt.Errorf("%w: invalid P2L checksum", svn.ErrFSCorrupt)
	}
	return logicalFooter{l2pOffset: l2pOffset, p2lOffset: p2lOffset, endOffset: base, l2pDigest: fields[1], p2lDigest: fields[3]}, nil
}

func parseLogicalFooter(data []byte) (logicalFooter, error) {
	if len(data) == 0 {
		return logicalFooter{}, fmt.Errorf("%w: empty logical revision file", svn.ErrFSCorrupt)
	}
	footerLength := int(data[len(data)-1])
	if footerLength == 0 || footerLength+1 > len(data) {
		return logicalFooter{}, fmt.Errorf("%w: invalid logical revision footer", svn.ErrFSCorrupt)
	}
	return parseLogicalFooterAt(data[len(data)-footerLength-1:], int64(len(data)-footerLength-1))
}

func checkMD5(reader io.Reader, want, name string) error {
	digest := md5.New()
	if _, err := io.Copy(digest, reader); err != nil {
		return errctx.Wrap("checksum "+name+" index", err)
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), want) {
		return fmt.Errorf("%w: %s checksum mismatch", svn.ErrFSCorrupt, name)
	}
	return nil
}

func parseP2L(index []byte, fileSize int64, first svn.Revnum) ([]p2lEntry, error) {
	if !bytes.HasPrefix(index, []byte("P2L-INDEX\n")) {
		return nil, fmt.Errorf("%w: missing P2L index marker", svn.ErrFSCorrupt)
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
			return nil, fmt.Errorf("%w: truncated P2L page", svn.ErrFSCorrupt)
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
		return nil, fmt.Errorf("%w: P2L page size mismatch", svn.ErrFSCorrupt)
	}
	result := make([]p2lEntry, 0, len(byOffset))
	for _, entry := range byOffset {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].offset < result[j].offset })
	if len(result) == 0 || indexedSize > math.MaxInt64 || result[len(result)-1].offset+result[len(result)-1].size != int64(indexedSize) {
		return nil, fmt.Errorf("%w: incomplete P2L page coverage", svn.ErrFSCorrupt)
	}
	return result, nil
}

func (reader *varintReader) readP2LHeader(fileSize int64, first svn.Revnum) ([]uint64, uint64, error) {
	firstRevision, err := reader.unsigned()
	if err != nil || first < 0 || firstRevision != uint64(first) {
		return nil, 0, fmt.Errorf("%w: invalid P2L first revision", svn.ErrFSCorrupt)
	}
	declaredSize, err := reader.unsigned()
	if err != nil || fileSize < 0 || declaredSize != uint64(fileSize) {
		return nil, 0, fmt.Errorf("%w: P2L file size mismatch", svn.ErrFSCorrupt)
	}
	pageSize, err := reader.unsigned()
	if err != nil || !powerOfTwoUnsigned(pageSize) {
		return nil, 0, fmt.Errorf("%w: invalid P2L page size", svn.ErrFSCorrupt)
	}
	pageCount, err := reader.unsigned()
	wantPages := (declaredSize-1)/pageSize + 1
	if err != nil || declaredSize == 0 || pageCount != wantPages || pageCount > uint64(len(reader.data[reader.index:])) {
		return nil, 0, fmt.Errorf("%w: invalid P2L page count", svn.ErrFSCorrupt)
	}
	pageSizes := make([]uint64, pageCount)
	for page := range pageSizes {
		pageSizes[page], err = reader.unsigned()
		if err != nil {
			return nil, 0, err
		}
	}
	if pageCount > math.MaxUint64/pageSize {
		return nil, 0, fmt.Errorf("%w: overflowing P2L index size", svn.ErrFSCorrupt)
	}
	return pageSizes, pageCount * pageSize, nil
}

// Both deltas restart on each page, even for entries spanning multiple pages.
type p2lPageReader struct {
	varintReader
	compound int64
	revision int64
}

func (page *p2lPageReader) readEntries(fileSize int64, indexedSize uint64, byOffset map[int64]p2lEntry) error {
	start, err := page.unsigned()
	if err != nil || start > math.MaxInt64 || int64(start) > fileSize {
		return fmt.Errorf("%w: invalid P2L item offset", svn.ErrFSCorrupt)
	}
	offset := int64(start)
	for page.index < len(page.data) {
		entry, readErr := page.readEntry(offset, indexedSize)
		if readErr != nil {
			return readErr
		}
		// index.c:2023-2032 emits a zero-length filler on exact page boundaries.
		if entry.size == 0 && (entry.kind != 0 || offset != fileSize || indexedSize > math.MaxInt64 || offset != int64(indexedSize)) {
			return fmt.Errorf("%w: invalid zero-sized P2L item", svn.ErrFSCorrupt)
		}
		if previous, exists := byOffset[offset]; exists && previous != entry {
			return fmt.Errorf("%w: inconsistent duplicate P2L entry", svn.ErrFSCorrupt)
		}
		byOffset[offset] = entry
		offset += entry.size
	}
	return nil
}

func (page *p2lPageReader) readEntry(offset int64, indexedSize uint64) (p2lEntry, error) {
	size, err := page.unsigned()
	if err != nil || offset < 0 || uint64(offset) > indexedSize || size > indexedSize-uint64(offset) {
		return p2lEntry{}, fmt.Errorf("%w: invalid P2L item size", svn.ErrFSCorrupt)
	}
	page.compound, err = page.readDelta(page.compound, "item")
	if err != nil {
		return p2lEntry{}, err
	}
	if page.compound < 0 || page.compound&7 > 6 {
		return p2lEntry{}, fmt.Errorf("%w: invalid P2L item type", svn.ErrFSCorrupt)
	}
	page.revision, err = page.readDelta(page.revision, "revision")
	if err != nil {
		return p2lEntry{}, err
	}
	checksum, err := page.unsigned()
	if err != nil || checksum > math.MaxUint32 || page.revision < 0 {
		return p2lEntry{}, fmt.Errorf("%w: invalid P2L entry", svn.ErrFSCorrupt)
	}
	if size > math.MaxInt64 || offset > math.MaxInt64-int64(size) {
		return p2lEntry{}, fmt.Errorf("%w: overflowing P2L item range", svn.ErrFSCorrupt)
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
		return 0, fmt.Errorf("%w: overflowing P2L %s", svn.ErrFSCorrupt, field)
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
			return 0, fmt.Errorf("%w: truncated index integer", svn.ErrFSCorrupt)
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
	return 0, fmt.Errorf("%w: overflowing index integer", svn.ErrFSCorrupt)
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
