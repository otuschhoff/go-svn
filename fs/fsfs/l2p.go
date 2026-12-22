package fsfs

import (
	"bufio"
	"context"
	"encoding/binary"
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
	info       os.FileInfo
	generation *byte
	footer     logicalFooter
	first      svn.Revnum
	pageSize   uint64
	revisions  [][]l2pPage
}

type l2pPage struct{ offset, size, entries int64 }

func (filesystem *FS) readIndex(file *revisionFile, path string, info os.FileInfo) error {
	if cached, ok := filesystem.headers.get(path); ok {
		if cached.info.Size() == info.Size() && cached.info.ModTime().Equal(info.ModTime()) && os.SameFile(cached.info, info) {
			file.index = cached
			file.pages = &filesystem.pages
			return nil
		}
		filesystem.headers.remove(path)
	}
	h, err := filesystem.headers.getOrLoad(context.Background(), path, func(context.Context) (*l2pHeader, int, error) {
		loaded, loadErr := readHeader(file.reader, info.Size(), file.first, file.count)
		if loadErr != nil {
			return nil, 0, loadErr
		}
		loaded.info = info
		loaded.generation = new(byte)
		cost := 512 + len(path) + 24*len(loaded.revisions)
		for _, pages := range loaded.revisions {
			cost += 24 * cap(pages)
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

func readHeader(reader io.ReaderAt, size int64, first svn.Revnum, count int64) (*l2pHeader, error) {
	footer, err := readFooter(reader, size)
	if err != nil {
		return nil, err
	}
	length := footer.p2lOffset - footer.l2pOffset
	section := io.NewSectionReader(reader, footer.l2pOffset, length)
	r := bufio.NewReader(section)
	const marker = "L2P-INDEX\n"
	var prefix [len(marker)]byte
	if _, readFullErr := io.ReadFull(r, prefix[:]); readFullErr != nil || string(prefix[:]) != marker {
		return nil, fmt.Errorf("%w: missing L2P index marker", svn.ErrFSCorrupt)
	}
	start, err := binary.ReadUvarint(r)
	if err != nil || first < 0 || start != uint64(first) {
		return nil, fmt.Errorf("%w: invalid L2P first revision", svn.ErrFSCorrupt)
	}
	pageSize, err := binary.ReadUvarint(r)
	if err != nil || !powerOfTwoUnsigned(pageSize) {
		return nil, fmt.Errorf("%w: invalid L2P page size", svn.ErrFSCorrupt)
	}
	counts, err := readL2PCounts(r, count, length)
	if err != nil {
		return nil, err
	}
	h := &l2pHeader{footer: footer, first: first, pageSize: pageSize}
	total, err := h.readPageTable(r, counts, length)
	if err != nil {
		return nil, err
	}
	pos, err := section.Seek(0, io.SeekCurrent)
	if err != nil || pos-int64(r.Buffered()) != length-total {
		return nil, fmt.Errorf("%w: incomplete L2P index", svn.ErrFSCorrupt)
	}
	for _, group := range h.revisions {
		for i := range group {
			group[i].offset += footer.p2lOffset - total
		}
	}
	return h, nil
}

func readL2PCounts(r *bufio.Reader, count, length int64) ([]uint64, error) {
	revisions, err := binary.ReadUvarint(r)
	if err != nil || count <= 0 || count > length || revisions != uint64(count) {
		return nil, fmt.Errorf("%w: invalid L2P revision count", svn.ErrFSCorrupt)
	}
	pages, err := binary.ReadUvarint(r)
	if err != nil || pages < revisions || pages > math.MaxInt64 || int64(pages) > length/2 {
		return nil, fmt.Errorf("%w: invalid L2P page count", svn.ErrFSCorrupt)
	}
	var counts []uint64
	for range revisions {
		n, readErr := binary.ReadUvarint(r)
		if readErr != nil || n == 0 || n > pages {
			return nil, fmt.Errorf("%w: invalid L2P revision page count", svn.ErrFSCorrupt)
		}
		pages -= n
		counts = append(counts, n)
	}
	if pages != 0 {
		return nil, fmt.Errorf("%w: incomplete L2P page table", svn.ErrFSCorrupt)
	}
	return counts, nil
}

// The table stores sizes; offsets stay relative until the total payload size is known.
func (h *l2pHeader) readPageTable(r *bufio.Reader, counts []uint64, length int64) (int64, error) {
	var total int64
	for _, n := range counts {
		group := make([]l2pPage, 0, min(n, 4096))
		for i := range n {
			bytes, err := binary.ReadUvarint(r)
			if err != nil || bytes == 0 || bytes > math.MaxInt64 || int64(bytes) > length-total {
				return 0, fmt.Errorf("%w: invalid L2P page size", svn.ErrFSCorrupt)
			}
			entries, err := binary.ReadUvarint(r)
			if err != nil || entries == 0 || entries > math.MaxInt64 || entries > h.pageSize || entries > bytes || i < n-1 && entries != h.pageSize {
				return 0, fmt.Errorf("%w: invalid L2P page header", svn.ErrFSCorrupt)
			}
			group = append(group, l2pPage{total, int64(bytes), int64(entries)})
			total += int64(bytes)
		}
		h.revisions = append(h.revisions, group)
	}
	return total, nil
}

func (h *l2pHeader) readPage(reader io.ReaderAt, p l2pPage) ([]int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(reader, p.offset, p.size), int(min(4096, p.size)))
	offsets := make([]int64, 0, min(4096, p.entries))
	var offset int64
	for range p.entries {
		delta, err := binary.ReadVarint(r)
		if err != nil || delta < -offset || delta > h.footer.l2pOffset-offset {
			return nil, fmt.Errorf("%w: invalid L2P offset", svn.ErrFSCorrupt)
		}
		offset += delta
		offsets = append(offsets, offset-1)
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return nil, fmt.Errorf("%w: L2P page size mismatch", svn.ErrFSCorrupt)
	}
	return offsets, nil
}

func (file *revisionFile) itemOffset(revision svn.Revnum, item int64) (int64, error) {
	h := file.index
	if h == nil {
		return file.start + item, nil
	}
	rev := revision - h.first
	if item < 0 || rev < 0 || int64(rev) >= int64(len(h.revisions)) {
		return 0, fmt.Errorf("%w: item %d in revision %d", svn.ErrFSNoSuchRevision, item, revision)
	}
	page := uint64(item) / h.pageSize
	if page < uint64(len(h.revisions[rev])) {
		p := h.revisions[rev][page]
		key := pageKey{h.generation, p.offset}
		offsets, err := file.pages.getOrLoad(context.Background(), key, func(context.Context) ([]int64, int, error) {
			loaded, readErr := h.readPage(file.reader, p)
			if readErr != nil {
				return nil, 0, readErr
			}
			return loaded, 192 + 8*cap(loaded), nil
		})
		if err != nil {
			return 0, err
		}
		if n := uint64(item) % h.pageSize; n < uint64(len(offsets)) && offsets[n] >= 0 {
			return offsets[n], nil
		}
	}
	return 0, fmt.Errorf("%w: item %d in revision %d", svn.ErrFSNoSuchRevision, item, revision)
}
