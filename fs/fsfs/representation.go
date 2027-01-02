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
	emptyMD5Hex               = "d41d8cd98f00b204e9800998ecf8427e"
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
	if _, err := validateStreamRepExpandedSize(representation); err != nil {
		return err
	}
	header, err := filesystem.readRepresentation(ctx, representation)
	if err != nil {
		return err
	}
	return filesystem.expand(ctx, representation, header, writer)
}

func (filesystem *FS) expand(ctx context.Context, rep *Representation, h representationHeader, writer io.Writer) error {
	if _, err := validateStreamRepExpandedSize(rep); err != nil {
		_ = h.close()
		return err
	}
	stream, err := filesystem.openStream(ctx, rep, h)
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

// logicalExpandedSize ports Apache Subversion 1.15.0
// libsvn_fs_fs/low_level.c:read_rep_offsets_body (Issue #3654): Subversion
// 1.1–1.6 wrote expanded_size == 0 on non-empty PLAIN representations, where a
// known non-empty digest distinguishes pre-1.7 PLAIN payloads (size == Length)
// from genuinely empty 0-byte representations.
func (rep *Representation) logicalExpandedSize() int64 {
	if rep == nil {
		return 0
	}
	if rep.ExpandedSize != 0 {
		return rep.ExpandedSize
	}
	if (hasKnownDigest(rep.MD5) && rep.MD5 != emptyMD5Hex) ||
		(hasKnownDigest(rep.SHA1) && rep.SHA1 != emptySHA1Hex) {
		return rep.Length
	}
	return 0
}

func resolveRepExpandedSize(rep *Representation) (int64, error) {
	if rep == nil {
		return 0, nil
	}
	if rep.ExpandedSize < 0 || rep.Length < 0 {
		return 0, svn.NewError(svn.ErrFSCorrupt, "negative representation size")
	}
	if rep.ExpandedSize == 0 {
		hasEmptyMD5 := rep.MD5 == emptyMD5Hex
		hasEmptySHA1 := rep.SHA1 == emptySHA1Hex
		if (hasEmptyMD5 && hasKnownDigest(rep.SHA1) && !hasEmptySHA1) ||
			(hasEmptySHA1 && hasKnownDigest(rep.MD5) && !hasEmptyMD5) {
			return 0, svn.NewError(svn.ErrFSCorrupt, "inconsistent empty representation digests")
		}
	}
	return rep.logicalExpandedSize(), nil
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
	// Single-block ranges are already served from file.blocks without pinning a
	// 64 KiB block backing array inside cache; cross-block ranges bypass
	// file.blocks in readRange and therefore populate cache with singleflight.
	if size := file.blockSize; size > 0 && file.blocks != nil && offset < readEnd && offset/size == (readEnd-1)/size {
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

func repReadOrCorruptError(err error, op, detail string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err != nil && !errors.Is(err, svn.ErrFSCorrupt) && !errors.Is(err, io.EOF) &&
		!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return corruptIndex(detail)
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
		buffered = nil
		// Preserve the 64 KiB header limit without paying for it per small file.
		if _, seekErr := section.Seek(0, io.SeekStart); seekErr != nil {
			err = seekErr
		} else {
			buffered = bufio.NewReaderSize(section, maxRepHeaderLineBytes)
			line, err = buffered.ReadSlice('\n')
		}
	}
	if err != nil {
		releaseRepBufReader(buffered)
		_ = closeFn()
		return representationHeader{}, repReadOrCorruptError(err, "read representation header", "representation header is incomplete")
	}
	rem := size - offset - int64(len(line))
	trailerLen := int64(len(repTrailer))
	if representation.Length < 0 || rem < trailerLen || representation.Length > rem-trailerLen {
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
		if _, tErr := io.ReadFull(buffered, trailer[:]); tErr != nil || string(trailer[:]) != repTrailer {
			return repReadOrCorruptError(tErr, "read representation trailer", "representation trailer is missing")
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
	revision, ok := parseNonNegInt64(second)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base revision")
	}
	item, ok := parseNonNegInt64(third)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base item")
	}
	length, ok := parseNonNegInt64(fourth)
	if !ok {
		return representationHeader{}, corruptIndex("invalid delta base length")
	}
	return representationHeader{
		base: &Representation{Revision: svn.Revnum(revision), Item: item, Length: length, ExpandedSize: -1},
	}, nil
}

var (
	errInvalidReaderCount = errors.New("fsfs: io.Reader returned invalid byte count")
	errInvalidWriterCount = errors.New("fsfs: io.Writer returned invalid byte count")
)

type countingWriter struct {
	writer io.Writer
	count  int64
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	written, err := writer.writer.Write(data)
	if written < 0 || written > len(data) {
		return 0, errInvalidWriterCount
	}
	if writer.count > math.MaxInt64-int64(written) {
		return written, svn.NewError(svn.ErrFSCorrupt, "representation size overflow")
	}
	writer.count += int64(written)
	return written, err
}
