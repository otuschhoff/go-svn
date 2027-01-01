package fsfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_fs_fs/index.c:1561-1585. A new header gives every page a
// new identity, without keeping evicted headers alive through page keys.
type pageKey struct {
	generation *byte
	offset     int64
}

type l2pHeader struct {
	cachePrefix string
	info        os.FileInfo
	generation  *byte
	footer      logicalFooter
	first       svn.Revnum
	pageSize    uint64
	revisions   [][]l2pPage
}

type l2pPage struct{ offset, size, entries int64 }

func (filesystem *FS) readIndex(ctx context.Context, file *revisionFile, path string, info os.FileInfo) error {
	if cached, ok := filesystem.headers.get(path); ok {
		if cached.cachePrefix == filesystem.cachePrefix &&
			cached.info.Size() == info.Size() &&
			cached.info.ModTime().Equal(info.ModTime()) &&
			os.SameFile(cached.info, info) {
			file.index = cached
			file.pages = &filesystem.pages
			return nil
		}
		filesystem.headers.remove(path)
	}
	h, err := filesystem.headers.getOrLoad(ctx, path, func(loadCtx context.Context) (*l2pHeader, int, error) {
		loaded, loadErr := readHeader(loadCtx, file.reader, info.Size(), file.first, file.count)
		if loadErr != nil {
			return nil, 0, loadErr
		}
		loaded.cachePrefix = filesystem.cachePrefix
		loaded.info = info
		loaded.generation = new(byte)
		cost := l2pHeaderBaseCost + len(path) + len(filesystem.cachePrefix) + l2pHeaderSliceEntryCost*len(loaded.revisions)
		for _, pages := range loaded.revisions {
			cost += l2pHeaderSliceEntryCost * cap(pages)
		}
		return loaded, cost, nil
	})
	if err != nil {
		return err
	}
	file.index = h
	file.pages = &filesystem.pages
	return nil
}

func l2pReadOrCorruptError(err error, detail string) error {
	if err != nil && !errors.Is(err, svn.ErrFSCorrupt) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("read L2P index: %w", err)
	}
	return corruptIndex(detail)
}

func readHeader(ctx context.Context, reader io.ReaderAt, size int64, first svn.Revnum, count int64) (*l2pHeader, error) {
	if reader == nil {
		return nil, svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	footer, err := readFooter(reader, size)
	if err != nil {
		return nil, err
	}
	length := footer.p2lOffset - footer.l2pOffset
	if length < int64(len(l2pIndexMarker)) {
		return nil, corruptIndex("missing L2P index marker")
	}
	section := io.NewSectionReader(reader, footer.l2pOffset, length)
	r := acquireRepBufReader(section)
	defer releaseRepBufReader(r)
	var prefix [len(l2pIndexMarker)]byte
	if _, err = io.ReadFull(r, prefix[:]); err != nil || string(prefix[:]) != l2pIndexMarker {
		return nil, l2pReadOrCorruptError(err, "missing L2P index marker")
	}
	stream := varintReader{r: r, limit: length - int64(len(l2pIndexMarker))}
	start, err := stream.unsigned()
	if err != nil || first < 0 || start != uint64(first) {
		return nil, l2pReadOrCorruptError(err, "invalid L2P first revision")
	}
	pageSize, err := stream.unsigned()
	if err != nil || !powerOfTwoUnsigned(pageSize) || pageSize > uint64(math.MaxInt)/l2pEntrySizeBytes {
		return nil, l2pReadOrCorruptError(err, "invalid L2P page size")
	}
	counts, err := readL2PCounts(ctx, &stream, count, length)
	if err != nil {
		return nil, err
	}
	h := &l2pHeader{footer: footer, first: first, pageSize: pageSize}
	total, err := h.readPageTable(ctx, &stream, counts, length)
	if err != nil {
		return nil, err
	}
	if stream.remaining() != total {
		return nil, corruptIndex("incomplete L2P index")
	}
	for _, group := range h.revisions {
		for i := range group {
			group[i].offset += footer.p2lOffset - total
		}
	}
	return h, nil
}

const (
	l2pIndexMarker   = "L2P-INDEX\n"
	maxL2PInitialCap = 4096
)

func readL2PCounts(ctx context.Context, stream *varintReader, count, length int64) ([]uint64, error) {
	revisions, err := stream.unsigned()
	if err != nil || count <= 0 || count > length || revisions != uint64(count) {
		return nil, l2pReadOrCorruptError(err, "invalid L2P revision count")
	}
	pages, err := stream.unsigned()
	if err != nil || pages < revisions || pages > math.MaxInt64 || int64(pages) > length/2 {
		return nil, l2pReadOrCorruptError(err, "invalid L2P page count")
	}
	counts := make([]uint64, 0, min(revisions, maxL2PInitialCap))
	for range revisions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, readErr := stream.unsigned()
		if readErr != nil || n == 0 || n > pages {
			return nil, l2pReadOrCorruptError(readErr, "invalid L2P revision page count")
		}
		pages -= n
		counts = append(counts, n)
	}
	if pages != 0 {
		return nil, corruptIndex("incomplete L2P page table")
	}
	return counts, nil
}

// The table stores sizes; offsets stay relative until the total payload size is known.
func (h *l2pHeader) readPageTable(ctx context.Context, stream *varintReader, counts []uint64, length int64) (int64, error) {
	h.revisions = make([][]l2pPage, 0, len(counts))
	var total int64
	for _, n := range counts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		group := make([]l2pPage, 0, min(n, maxL2PInitialCap))
		for i := range n {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			bytes, err := stream.unsigned()
			if err != nil || bytes == 0 || bytes > math.MaxInt64 || int64(bytes) > length-total {
				return 0, l2pReadOrCorruptError(err, "invalid L2P page size")
			}
			entries, err := stream.unsigned()
			if err != nil || entries == 0 || entries > math.MaxInt64 || entries > h.pageSize || entries > bytes || i < n-1 && entries != h.pageSize {
				return 0, l2pReadOrCorruptError(err, "invalid L2P page header")
			}
			group = append(group, l2pPage{total, int64(bytes), int64(entries)})
			total += int64(bytes)
		}
		h.revisions = append(h.revisions, group)
	}
	return total, nil
}

func (h *l2pHeader) readPage(ctx context.Context, reader io.ReaderAt, p l2pPage) ([]int64, error) {
	r := acquireRepBufReader(io.NewSectionReader(reader, p.offset, p.size))
	defer releaseRepBufReader(r)
	stream := varintReader{r: r, limit: p.size}
	offsets := make([]int64, 0, min(maxL2PInitialCap, p.entries))
	var offset int64
	for range p.entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		delta, err := stream.signed()
		if err != nil || delta < -offset || delta > h.footer.l2pOffset-offset {
			return nil, l2pReadOrCorruptError(err, "invalid L2P offset")
		}
		offset += delta
		offsets = append(offsets, offset-1)
	}
	if stream.remaining() != 0 {
		return nil, corruptIndex("L2P page size mismatch")
	}
	return offsets, nil
}

func missingItemError(revision svn.Revnum, item int64) error {
	return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: item %d in revision %d", svn.ErrFSNoSuchRevision, item, revision))
}

func (file *revisionFile) itemOffset(ctx context.Context, revision svn.Revnum, item int64) (int64, error) {
	h := file.index
	if h == nil {
		if item < 0 || file.start < 0 || item > math.MaxInt64-file.start {
			return 0, missingItemError(revision, item)
		}
		return file.start + item, nil
	}
	rev := revision - h.first
	// Logical item 0 is SVN_FS_FS__ITEM_INDEX_UNUSED (libsvn_fs_fs/index.h) and
	// is never a valid addressed item.
	if item <= 0 || rev < 0 || int64(rev) >= int64(len(h.revisions)) {
		return 0, missingItemError(revision, item)
	}
	page := uint64(item) / h.pageSize
	if page >= uint64(len(h.revisions[rev])) {
		return 0, missingItemError(revision, item)
	}
	p := h.revisions[rev][page]
	key := pageKey{h.generation, p.offset}
	offsets, err := file.pages.getOrLoad(ctx, key, func(loadCtx context.Context) ([]int64, int, error) {
		loaded, readErr := h.readPage(loadCtx, file.reader, p)
		if readErr != nil {
			return nil, 0, readErr
		}
		return loaded, cachedSliceEntryOverhead + manifestOffsetCost*cap(loaded), nil
	})
	if err != nil {
		return 0, err
	}
	if n := uint64(item) % h.pageSize; n < uint64(len(offsets)) && offsets[n] >= 0 {
		return offsets[n], nil
	}
	return 0, missingItemError(revision, item)
}
