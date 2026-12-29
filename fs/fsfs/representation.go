package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxRepresentationDepth    = 1024
	maxCachedDeltaBytes       = 32 << 10
	defaultRepHeaderBufBytes  = 4 << 10
	maxRepHeaderLineBytes     = 64 << 10
	cachedDeltaHeaderSlack    = 128
	repBaseCacheEntryOverhead = 128
	repTrailer                = "ENDREP\n"
)

//nolint:gochecknoglobals // immutable zero-length io.Reader used to detach pooled bufio.Readers
var emptyRepReader = bytes.NewReader(nil)

//nolint:gochecknoglobals // process-wide sync.Pool for 4 KiB FSFS representation bufio.Readers
var repBufReaders = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(emptyRepReader, defaultRepHeaderBufBytes)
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
	br.Reset(emptyRepReader)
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
		return err
	}
	if representation == nil {
		return nil
	}
	header, err := filesystem.readRepresentation(ctx, representation)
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
	return err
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

func (filesystem *FS) representationBase(ctx context.Context, rep *Representation) (*Representation, error) {
	if rep == nil {
		return nil, nil
	}
	if rep.Revision.IsValid() && filesystem.repBases.budget > 0 {
		key := repBaseKey{repo: filesystem.cachePrefix, rev: rep.Revision, item: rep.Item, length: rep.Length}
		if entry, ok := filesystem.repBases.get(key); ok {
			if !entry.hasBase {
				return nil, nil
			}
			copied := entry.base
			return &copied, nil
		}
	}
	h, err := filesystem.readRepresentation(ctx, rep)
	if err != nil {
		return nil, err
	}
	_ = h.close()
	return h.base, nil
}

func (filesystem *FS) readRepresentation(ctx context.Context, representation *Representation) (representationHeader, error) {
	if representation == nil {
		return representationHeader{}, svn.ErrIncorrectParams
	}
	file, err := filesystem.openRevision(ctx, representation.Revision)
	if err != nil {
		return representationHeader{}, err
	}
	offset, err := file.itemOffset(ctx, representation.Revision, representation.Item)
	if err != nil {
		_ = file.close()
		return representationHeader{}, err
	}
	end := file.end
	if file.index != nil {
		end = file.index.footer.l2pOffset
		if h, ok, deltaErr := filesystem.tryReadCachedDelta(ctx, file, offset, end, representation); deltaErr != nil {
			_ = file.close()
			return representationHeader{}, deltaErr
		} else if ok {
			_ = file.close()
			filesystem.recordRepBase(representation, h.base)
			return h, nil
		}
	}
	h, err := headerAt(file.reader, file.close, offset, end, representation)
	if err == nil {
		filesystem.recordRepBase(representation, h.base)
	}
	return h, err
}

func (filesystem *FS) tryReadCachedDelta(ctx context.Context, file *revisionFile, offset, end int64, representation *Representation) (representationHeader, bool, error) {
	cache := &filesystem.deltas
	n := representation.Length
	if cache.budget <= 0 || n < 0 || n > maxCachedDeltaBytes || offset < 0 || offset >= end {
		return representationHeader{}, false, nil
	}
	key := pageKey{file.index.generation, offset}
	readEnd := offset + min(end-offset, n+cachedDeltaHeaderSlack)
	raw, err := loadCachedDeltaBytes(ctx, file, cache, key, offset, readEnd, int(n))
	if err != nil {
		return representationHeader{}, false, err
	}
	h, ok := cachedDelta(raw, int(n))
	return h, ok, nil
}

func loadCachedDeltaBytes(ctx context.Context, file *revisionFile, cache *readCache[pageKey, []byte], key pageKey, offset, readEnd int64, length int) ([]byte, error) {
	if file.blocks != nil {
		if raw, hit := cache.get(key); hit {
			return raw, nil
		}
		return file.readRange(ctx, offset, readEnd)
	}
	return cache.getOrLoad(ctx, key, func(loadCtx context.Context) ([]byte, int, error) {
		loaded, readErr := file.readRange(loadCtx, offset, readEnd)
		if readErr != nil {
			return nil, 0, readErr
		}
		if _, valid := cachedDelta(loaded, length); !valid {
			return loaded, 0, nil
		}
		return loaded, cachedSliceEntryOverhead + len(loaded), nil
	})
}

// Fall back to the streaming parser for unusual headers and diagnostics.
func cachedDelta(raw []byte, n int) (representationHeader, bool) {
	line, rest, ok := bytes.Cut(raw, []byte("\n"))
	if !ok || len(rest) < n+len(repTrailer) || string(rest[n:n+len(repTrailer)]) != repTrailer {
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
			return corruptIndex("representation payload was not fully consumed")
		}
		return nil
	}
	return h, true
}

func headerAt(reader *os.File, closeFn func() error, offset, size int64, representation *Representation) (representationHeader, error) {
	if offset < 0 || offset >= size {
		_ = closeFn()
		return representationHeader{}, corruptIndex("representation offset is outside revision file")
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
		_ = closeFn()
		return representationHeader{}, corruptIndex("representation header is incomplete")
	}
	if representation.Length < 0 || offset+int64(len(line)) > size || representation.Length > size-offset-int64(len(line)) {
		releaseRepBufReader(buffered)
		_ = closeFn()
		return representationHeader{}, corruptIndex("representation data is truncated")
	}
	parsed, err := parseRepresentationHeader(bytes.TrimSuffix(line, []byte("\n")))
	if err != nil {
		releaseRepBufReader(buffered)
		_ = closeFn()
		return representationHeader{}, err
	}
	payload := &io.LimitedReader{R: buffered, N: representation.Length}
	parsed.data = payload
	parsed.close = sync.OnceValue(func() error {
		releaseRepBufReader(buffered)
		return closeFn()
	})
	parsed.finish = func() error {
		if payload.N != 0 {
			return corruptIndex("representation payload was not fully consumed")
		}
		var trailer [len(repTrailer)]byte
		if _, err := io.ReadFull(buffered, trailer[:]); err != nil || string(trailer[:]) != repTrailer {
			return corruptIndex("representation trailer is missing")
		}
		return nil
	}
	return parsed, nil
}

func nextASCIIField(data []byte) ([]byte, []byte) {
	i := 0
	for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
		i++
	}
	start := i
	for i < len(data) && data[i] != ' ' && data[i] != '\t' && data[i] != '\r' && data[i] != '\n' {
		i++
	}
	return data[start:i], data[i:]
}

func parseNonNegInt64Bytes(field []byte) (int64, bool) {
	if len(field) == 0 {
		return 0, false
	}
	var n uint64
	for _, b := range field {
		if b < '0' || b > '9' {
			return 0, false
		}
		digit := uint64(b - '0')
		if n > (uint64(math.MaxInt64)-digit)/10 {
			return 0, false
		}
		n = n*10 + digit
	}
	return int64(n), true
}

func parseRepresentationHeader(data []byte) (representationHeader, error) {
	first, rest := nextASCIIField(data)
	second, rest := nextASCIIField(rest)
	if len(second) == 0 {
		if string(first) == "PLAIN" {
			return representationHeader{plain: true}, nil
		}
		if string(first) == "DELTA" {
			return representationHeader{}, nil
		}
	}
	third, rest := nextASCIIField(rest)
	fourth, rest := nextASCIIField(rest)
	extra, _ := nextASCIIField(rest)
	if string(first) != "DELTA" || len(fourth) == 0 || len(extra) != 0 {
		return representationHeader{}, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid representation header %q", data))
	}
	revision, ok := parseNonNegInt64Bytes(second)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base revision")
	}
	item, ok := parseNonNegInt64Bytes(third)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base item")
	}
	length, ok := parseNonNegInt64Bytes(fourth)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base length")
	}
	return representationHeader{
		base: &Representation{Revision: svn.Revnum(revision), Item: item, Length: length, ExpandedSize: -1},
	}, nil
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

func (writer *contextWriter) Write(data []byte) (int, error) {
	if err := writer.ctx.Err(); err != nil {
		return 0, err
	}
	return writer.writer.Write(data)
}

type countingWriter struct {
	writer io.Writer
	count  int64
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	written, err := writer.writer.Write(data)
	writer.count += int64(written)
	return written, err
}
