package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxRepresentationDepth    = 1024
	maxCachedDeltaBytes       = 32 << 10
	defaultRepHeaderBufBytes  = 4 << 10
	maxRepHeaderLineBytes     = 64 << 10
	cachedDeltaHeaderSlack    = 128
	repBaseCacheEntryOverhead = 128
)

//nolint:gochecknoglobals // process-wide sync.Pool for 4 KiB FSFS representation bufio.Readers
var repBufReaders = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(bytes.NewReader(nil), defaultRepHeaderBufBytes)
	},
}

func acquireRepBufReader(r io.Reader) *bufio.Reader {
	if br, ok := repBufReaders.Get().(*bufio.Reader); ok && br != nil {
		br.Reset(r)
		return br
	}
	return bufio.NewReaderSize(r, defaultRepHeaderBufBytes)
}

func releaseRepBufReader(br *bufio.Reader) {
	if br == nil || br.Size() != defaultRepHeaderBufBytes {
		return
	}
	br.Reset(bytes.NewReader(nil))
	repBufReaders.Put(br)
}

type representationHeader struct {
	plain  bool
	base   *Representation
	data   io.Reader
	close  func() error
	finish func() error
}

func (filesystem *FS) writeRepresentation(ctx context.Context, representation *Representation, writer io.Writer) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("write representation", err)
	}
	if representation == nil {
		return nil
	}
	header, err := filesystem.readRepresentation(representation)
	if err != nil {
		return err
	}
	return filesystem.expand(ctx, representation, header, writer)
}

func (filesystem *FS) expand(ctx context.Context, rep *Representation, h representationHeader, writer io.Writer) error {
	stream, err := filesystem.openStream(ctx, h)
	if err != nil {
		return err
	}
	defer stream.close()
	stream.verify(rep)
	_, err = io.Copy(writer, stream)
	return err //nolint:wrapcheck // FileContents must pass through the caller's writer error.
}

func (filesystem *FS) recordRepBase(rep *Representation, base *Representation) {
	if rep == nil || !rep.Revision.IsValid() || filesystem.repBases.budget <= 0 {
		return
	}
	key := repBaseKey{repo: filesystem.cachePrefix, rev: rep.Revision, item: rep.Item, length: rep.Length}
	var entry cachedRepBase
	if base != nil {
		entry = cachedRepBase{hasBase: true, base: *base}
	}
	filesystem.repBases.put(key, entry, repBaseCacheEntryOverhead+len(filesystem.cachePrefix))
}

func (filesystem *FS) representationBase(rep *Representation) (*Representation, error) {
	if rep != nil && rep.Revision.IsValid() && filesystem.repBases.budget > 0 {
		key := repBaseKey{repo: filesystem.cachePrefix, rev: rep.Revision, item: rep.Item, length: rep.Length}
		if entry, ok := filesystem.repBases.get(key); ok {
			if !entry.hasBase {
				return nil, nil
			}
			copied := entry.base
			return &copied, nil
		}
	}
	h, err := filesystem.readRepresentation(rep)
	if err != nil {
		return nil, err
	}
	_ = h.close()
	return h.base, nil
}

func (filesystem *FS) readRepresentation(representation *Representation) (representationHeader, error) {
	file, err := filesystem.openRevision(representation.Revision)
	if err != nil {
		return representationHeader{}, err
	}
	reader := file.reader
	offset, err := file.itemOffset(representation.Revision, representation.Item)
	if err != nil {
		_ = reader.Close()
		return representationHeader{}, err
	}
	end := file.end
	if file.index != nil {
		end = file.index.footer.l2pOffset
		if h, ok, deltaErr := filesystem.tryReadCachedDelta(file, offset, end, representation); deltaErr != nil {
			_ = reader.Close()
			return representationHeader{}, deltaErr
		} else if ok {
			_ = reader.Close()
			filesystem.recordRepBase(representation, h.base)
			return h, nil
		}
	}
	h, err := headerAt(reader, offset, end, representation)
	if err == nil {
		filesystem.recordRepBase(representation, h.base)
	}
	return h, err
}

func (filesystem *FS) tryReadCachedDelta(file *revisionFile, offset, end int64, representation *Representation) (representationHeader, bool, error) {
	cache := &filesystem.deltas
	n := representation.Length
	if cache.budget <= 0 || n < 0 || n > maxCachedDeltaBytes || offset < 0 || offset >= end {
		return representationHeader{}, false, nil
	}
	key := pageKey{file.index.generation, offset}
	readEnd := offset + min(end-offset, n+cachedDeltaHeaderSlack)
	raw, err := loadCachedDeltaBytes(file, cache, key, offset, readEnd, int(n))
	if err != nil {
		return representationHeader{}, false, err
	}
	h, ok := cachedDelta(raw, int(n))
	return h, ok, nil
}

func loadCachedDeltaBytes(file *revisionFile, cache *readCache[pageKey, []byte], key pageKey, offset, readEnd int64, length int) ([]byte, error) {
	if file.blocks != nil {
		if raw, hit := cache.get(key); hit {
			return raw, nil
		}
		return file.readRange(offset, readEnd)
	}
	return cache.getOrLoad(context.Background(), key, func(context.Context) ([]byte, int, error) {
		loaded, readErr := file.readRange(offset, readEnd)
		if readErr != nil {
			return nil, 0, readErr
		}
		if _, valid := cachedDelta(loaded, length); !valid {
			return loaded, 0, nil
		}
		return loaded, 192 + len(loaded), nil
	})
}

// Fall back to the streaming parser for unusual headers and diagnostics.
func cachedDelta(raw []byte, n int) (representationHeader, bool) {
	line, rest, ok := bytes.Cut(raw, []byte("\n"))
	if !ok || len(rest) < n || !bytes.HasPrefix(rest[n:], []byte("ENDREP\n")) {
		return representationHeader{}, false
	}
	h, err := parseRepresentationHeader(line)
	if err != nil || h.plain {
		return representationHeader{}, false
	}
	r := bytes.NewReader(rest[:n])
	h.data = r
	h.close = func() error { return nil }
	h.finish = func() error {
		if r.Len() != 0 {
			return fmt.Errorf("%w: representation payload was not fully consumed", svn.ErrFSCorrupt)
		}
		return nil
	}
	return h, true
}

func headerAt(reader *os.File, offset, size int64, representation *Representation) (representationHeader, error) {
	if offset < 0 || offset >= size {
		_ = reader.Close()
		return representationHeader{}, fmt.Errorf("%w: representation offset is outside revision file", svn.ErrFSCorrupt)
	}
	section := io.NewSectionReader(reader, offset, size-offset)
	buffered := acquireRepBufReader(section)
	line, err := buffered.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		releaseRepBufReader(buffered)
		// Preserve the 64 KiB header limit without paying for it per small file.
		if _, seekErr := section.Seek(0, io.SeekStart); seekErr == nil {
			buffered = bufio.NewReaderSize(section, maxRepHeaderLineBytes)
			line, err = buffered.ReadSlice('\n')
		}
	}
	if err != nil {
		releaseRepBufReader(buffered)
		_ = reader.Close()
		return representationHeader{}, fmt.Errorf("%w: representation header is incomplete", svn.ErrFSCorrupt)
	}
	if representation.Length < 0 || offset+int64(len(line)) > size || representation.Length > size-offset-int64(len(line)) {
		releaseRepBufReader(buffered)
		_ = reader.Close()
		return representationHeader{}, fmt.Errorf("%w: representation data is truncated", svn.ErrFSCorrupt)
	}
	parsed, err := parseRepresentationHeader(bytes.TrimSuffix(line, []byte("\n")))
	if err != nil {
		releaseRepBufReader(buffered)
		_ = reader.Close()
		return representationHeader{}, err
	}
	payload := &io.LimitedReader{R: buffered, N: representation.Length}
	parsed.data = payload
	parsed.close = sync.OnceValue(func() error {
		releaseRepBufReader(buffered)
		return reader.Close()
	})
	parsed.finish = func() error {
		if payload.N != 0 {
			return fmt.Errorf("%w: representation payload was not fully consumed", svn.ErrFSCorrupt)
		}
		var trailer [len("ENDREP\n")]byte
		if _, err := io.ReadFull(buffered, trailer[:]); err != nil || !bytes.Equal(trailer[:], []byte("ENDREP\n")) {
			return fmt.Errorf("%w: representation trailer is missing", svn.ErrFSCorrupt)
		}
		return nil
	}
	return parsed, nil
}

func parseRepresentationHeader(data []byte) (representationHeader, error) {
	header := representationHeader{}
	fields := strings.Fields(string(data))
	if len(fields) == 1 && fields[0] == "PLAIN" {
		header.plain = true
		return header, nil
	}
	if len(fields) == 1 && fields[0] == "DELTA" {
		return header, nil
	}
	if len(fields) != 4 || fields[0] != "DELTA" {
		return representationHeader{}, fmt.Errorf("%w: invalid representation header %q", svn.ErrFSCorrupt, data)
	}
	revision, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || revision < 0 {
		return representationHeader{}, fmt.Errorf("%w: invalid delta base revision", svn.ErrFSCorrupt)
	}
	item, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || item < 0 {
		return representationHeader{}, fmt.Errorf("%w: invalid delta base item", svn.ErrFSCorrupt)
	}
	length, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || length < 0 {
		return representationHeader{}, fmt.Errorf("%w: invalid delta base length", svn.ErrFSCorrupt)
	}
	header.base = &Representation{Revision: svn.Revnum(revision), Item: item, Length: length, ExpandedSize: -1}
	return header, nil
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

func (writer *contextWriter) Write(data []byte) (int, error) {
	if err := writer.ctx.Err(); err != nil {
		return 0, errctx.Wrap("write representation digest", err)
	}
	return writer.writer.Write(data) //nolint:wrapcheck // The context guard must not change the underlying writer error.
}

type countingWriter struct {
	writer io.Writer
	count  int64
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	written, err := writer.writer.Write(data)
	writer.count += int64(written)
	return written, err //nolint:wrapcheck // Counting bytes must preserve the writer's partial-write error.
}
