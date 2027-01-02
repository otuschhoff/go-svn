package fsfs

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

const maxPooledRepWindowCap = 2 * delta.MaxWindowSize

//nolint:gochecknoglobals // process-wide sync.Pools reusing MD5, SHA-1, and <=200 KiB delta window buffers across representation reads
var (
	repMD5Pool = sync.Pool{
		New: func() any { return md5.New() },
	}
	repSHA1Pool = sync.Pool{
		New: func() any { return sha1.New() },
	}
	repWindowBufPool = sync.Pool{}
)

func acquireRepWindowBuf(minCap int) []byte {
	if minCap <= 0 {
		return nil
	}
	if minCap <= maxPooledRepWindowCap {
		if ptr, ok := repWindowBufPool.Get().(*[]byte); ok && ptr != nil && cap(*ptr) >= minCap {
			return (*ptr)[:minCap]
		}
		return make([]byte, minCap, max(minCap, delta.MaxWindowSize))
	}
	return make([]byte, minCap)
}

func releaseRepWindowBuf(buf []byte) {
	if buf == nil || cap(buf) == 0 || cap(buf) > maxPooledRepWindowCap {
		return
	}
	reset := buf[:0]
	repWindowBufPool.Put(&reset)
}

func acquireRepHash(pool *sync.Pool, fallback func() hash.Hash) hash.Hash {
	if h, ok := pool.Get().(hash.Hash); ok && h != nil {
		h.Reset()
		return h
	}
	return fallback()
}

// Like libsvn_fs_fs/cached_data.c: get_contents, pull one window per
// delta level. Do not materialize each predecessor as a full temporary file.
type baseStream struct {
	ctx                   context.Context
	header                representationHeader
	windows               delta.WindowReader
	parent                *baseStream
	view, target, pending []byte
	offset                int64
	done                  bool
	rep                   *Representation
	md, sha               hash.Hash
	count                 int64
	limit                 int64
	initErr               error
}

const inlineRepChainSlots = 8

type repChainLoc struct {
	rev  svn.Revnum
	item int64
}

type repChainTracker struct {
	inline  [inlineRepChainSlots]repChainLoc
	count   int
	spill   map[repChainLoc]struct{}
	lastRev svn.Revnum
	hasLast bool
}

func (t *repChainTracker) visit(rep *Representation) error {
	if !rep.Revision.IsValid() || (t.hasLast && rep.Revision > t.lastRev) {
		return corruptIndex("invalid delta base revision")
	}
	loc := repChainLoc{rev: rep.Revision, item: rep.Item}
	for i := range min(t.count, len(t.inline)) {
		if t.inline[i] == loc {
			return corruptIndex("cyclic delta representation chain")
		}
	}
	if t.spill != nil {
		if _, dup := t.spill[loc]; dup {
			return corruptIndex("cyclic delta representation chain")
		}
		t.spill[loc] = struct{}{}
		t.lastRev, t.hasLast = rep.Revision, true
		return nil
	}
	if t.count < len(t.inline) {
		t.inline[t.count] = loc
		t.count++
		t.lastRev, t.hasLast = rep.Revision, true
		return nil
	}
	t.spill = make(map[repChainLoc]struct{}, len(t.inline)+4)
	for _, existing := range t.inline {
		t.spill[existing] = struct{}{}
	}
	t.spill[loc] = struct{}{}
	t.lastRev, t.hasLast = rep.Revision, true
	return nil
}

func (fs *FS) openBase(ctx context.Context, rep *Representation) (*baseStream, error) {
	if rep == nil {
		return nil, nil
	}
	if _, err := validateStreamRepExpandedSize(rep); err != nil {
		return nil, err
	}
	h, err := fs.readRepresentation(ctx, rep)
	if err != nil {
		return nil, err
	}
	stream, err := fs.openStream(ctx, rep, h)
	if err == nil {
		stream.verify(rep)
	}
	return stream, err
}

func (fs *FS) openStream(ctx context.Context, rep *Representation, h representationHeader) (*baseStream, error) {
	var tracker repChainTracker
	if rep != nil && rep.Revision.IsValid() {
		if err := tracker.visit(rep); err != nil {
			_ = h.close()
			return nil, err
		}
	}
	return fs.openStreamTracked(ctx, h, &tracker)
}

func (fs *FS) openStreamTracked(ctx context.Context, h representationHeader, tracker *repChainTracker) (*baseStream, error) {
	var top, last *baseStream
	var err error
	for depth := 0; ; depth++ {
		if depth >= maxRepresentationDepth {
			_ = h.close()
			top.close()
			return nil, corruptIndex("excessive delta depth")
		}
		r := &baseStream{ctx: ctx, header: h, limit: -1}
		if last == nil {
			top = r
		} else {
			last.parent = r
		}
		last = r
		if !h.plain {
			r.windows, err = delta.NewDecoder(h.data)
			if err != nil {
				top.close()
				return nil, err
			}
		}
		if h.base == nil {
			break
		}
		if err = tracker.visit(h.base); err != nil {
			top.close()
			return nil, err
		}
		if err = ctx.Err(); err != nil {
			top.close()
			return nil, err
		}
		h, err = fs.readRepresentation(ctx, h.base)
		if err != nil {
			top.close()
			return nil, err
		}
	}
	return top, nil
}

func (r *baseStream) close() {
	for ; r != nil; r = r.parent {
		r.pending = nil
		releaseRepWindowBuf(r.view)
		r.view = nil
		releaseRepWindowBuf(r.target)
		r.target = nil
		r.releaseHashes()
		_ = r.header.close()
	}
}

func (r *baseStream) releaseHashes() {
	if r.md != nil {
		r.md.Reset()
		repMD5Pool.Put(r.md)
		r.md = nil
	}
	if r.sha != nil {
		r.sha.Reset()
		repSHA1Pool.Put(r.sha)
		r.sha = nil
	}
}

// validateStreamRepExpandedSize resolves the exact fulltext byte count expected
// from rep when streaming while preserving negative ExpandedSize (-1) on
// internal delta-base headers and rejecting inconsistent zero-expanded digest
// pairs with ErrFSCorrupt before any payload bytes are read.
func validateStreamRepExpandedSize(rep *Representation) (int64, error) {
	if rep == nil || rep.ExpandedSize < 0 {
		return -1, nil
	}
	return resolveRepExpandedSize(rep)
}

func (r *baseStream) verify(rep *Representation) {
	r.releaseHashes()
	r.rep = rep
	r.limit, r.initErr = validateStreamRepExpandedSize(rep)
	if rep == nil || r.initErr != nil {
		return
	}
	// Directories, format-8 node properties, and pre-format-4 files omit SHA-1;
	// allocate/hash only the digests actually stored on the representation.
	if hasKnownDigest(rep.MD5) {
		r.md = acquireRepHash(&repMD5Pool, md5.New)
	}
	if hasKnownDigest(rep.SHA1) {
		r.sha = acquireRepHash(&repSHA1Pool, sha1.New)
	}
}

func (r *baseStream) record(p []byte) error {
	if r.rep == nil {
		return nil
	}
	n := int64(len(p))
	if r.count > math.MaxInt64-n {
		return svn.NewError(svn.ErrFSCorrupt, "representation expanded size overflow")
	}
	if r.limit >= 0 && n > r.limit-r.count {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("representation expanded beyond %d bytes", r.limit))
	}
	r.count += n
	if r.md != nil {
		_, _ = r.md.Write(p)
	}
	if r.sha != nil {
		_, _ = r.sha.Write(p)
	}
	return nil
}

func (r *baseStream) finish() error {
	r.done = true
	defer r.releaseHashes()
	if err := r.header.finish(); err != nil {
		return err
	}
	// Even a shorter target must validate the unused tail and ENDREP of its base.
	if r.parent != nil {
		if _, err := io.Copy(io.Discard, r.parent); err != nil {
			return err
		}
	}
	if err := r.checkContent(); err != nil {
		return err
	}
	return io.EOF
}

func (r *baseStream) checkContent() error {
	rep := r.rep
	if rep == nil {
		return nil
	}
	if r.limit >= 0 && r.count != r.limit {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("representation expanded to %d bytes, want %d", r.count, r.limit))
	}
	if r.md != nil {
		var mdSum [md5.Size]byte
		var mdHex [md5.Size * 2]byte
		hex.Encode(mdHex[:], r.md.Sum(mdSum[:0]))
		if !equalLowerHexFold(mdHex[:], rep.MD5) {
			return svn.NewError(svn.ErrChecksumMismatch, "representation MD5 mismatch")
		}
	}
	if r.sha != nil {
		var shaSum [sha1.Size]byte
		var shaHex [sha1.Size * 2]byte
		hex.Encode(shaHex[:], r.sha.Sum(shaSum[:0]))
		if !equalLowerHexFold(shaHex[:], rep.SHA1) {
			return svn.NewError(svn.ErrChecksumMismatch, "representation SHA1 mismatch")
		}
	}
	return nil
}

func equalLowerHexFold(lowerHex []byte, want string) bool {
	if len(lowerHex) != len(want) {
		return false
	}
	for i, b := range lowerHex {
		w := want[i]
		if w >= 'A' && w <= 'F' {
			w += 'a' - 'A'
		}
		if b != w {
			return false
		}
	}
	return true
}

// NextWindow passes stored instructions through while checking their fulltext.
func (r *baseStream) NextWindow() (*delta.Window, error) {
	if r.done {
		return nil, io.EOF
	}
	if r.initErr != nil {
		r.done = true
		return nil, r.initErr
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	w, err := r.windows.NextWindow()
	if errors.Is(err, io.EOF) {
		return nil, r.finish()
	}
	if err != nil {
		return nil, err
	}
	if w.TargetLength < 0 || w.TargetLength > delta.MaxWindowSize {
		return nil, svn.NewError(svn.ErrSvndiffCorruptWindow, "window sizes exceed limits")
	}
	// Reject windows whose TargetLength already exceeds remaining r.limit before
	// r.next(w) -> r.readSource(w) expands or skips bytes from the delta base.
	if r.rep != nil && r.limit >= 0 && int64(w.TargetLength) > r.limit-r.count {
		r.done = true
		return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("representation expanded beyond %d bytes", r.limit))
	}
	if err = r.next(w); err != nil {
		return nil, err
	}
	if err = r.record(r.pending); err != nil {
		r.pending = nil
		r.done = true
		return nil, err
	}
	return w, nil
}

func (r *baseStream) readPlain(p []byte) (int, error) {
	if r.initErr != nil {
		r.done = true
		return 0, r.initErr
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.header.data.Read(p)
	if n < 0 || n > len(p) {
		r.done = true
		return 0, errInvalidReaderCount
	}
	if recErr := r.record(p[:n]); recErr != nil {
		r.done = true
		return 0, recErr
	}
	if !errors.Is(err, io.EOF) {
		return n, err
	}
	if n > 0 {
		return n, nil
	}
	return 0, r.finish()
}

func (r *baseStream) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	if r.header.plain {
		return r.readPlain(p)
	}
	for len(r.pending) == 0 {
		if _, err := r.NextWindow(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// wrapDeltaBaseReadErr converts only bare premature EOF sentinels on a delta
// base into svn.ErrFSCorrupt ("short delta base") while preserving wrapped
// domain errors (such as ErrSvndiffUnexpectedEnd), cancellation, checksum
// mismatches, and underlying OS I/O errors.
func wrapDeltaBaseReadErr(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF { //nolint:errorlint // bare sentinel match preserves wrapped domain errors
		return svn.Wrap(svn.ErrFSCorrupt, "short delta base", err)
	}
	return err
}

func (r *baseStream) readSource(w *delta.Window) error {
	if w.SourceOffset < 0 || w.SourceOffset > math.MaxInt64-int64(w.SourceLength) {
		return svn.NewError(svn.ErrSvndiffCorruptWindow, "window source view overflows offset")
	}
	if r.parent == nil || w.SourceOffset < r.offset {
		return svn.NewError(svn.ErrFSCorrupt, "missing delta source")
	}
	// Source views advance monotonically but may overlap.
	skip := w.SourceOffset - r.offset
	if skip > int64(len(r.view)) {
		if _, err := io.CopyN(io.Discard, r.parent, skip-int64(len(r.view))); err != nil {
			return wrapDeltaBaseReadErr(err)
		}
		r.view = r.view[:0]
	} else {
		r.view = r.view[:copy(r.view, r.view[skip:])]
	}
	r.offset = w.SourceOffset
	if extra := w.SourceLength - len(r.view); extra > 0 {
		n := len(r.view)
		need := n + extra
		if cap(r.view) < need {
			grown := acquireRepWindowBuf(need)
			copy(grown, r.view)
			releaseRepWindowBuf(r.view)
			r.view = grown
		} else {
			r.view = r.view[:need]
		}
		if _, err := io.ReadFull(r.parent, r.view[n:]); err != nil {
			return wrapDeltaBaseReadErr(err)
		}
	}
	return nil
}

func (r *baseStream) next(w *delta.Window) error {
	if w.SourceLength < 0 || w.SourceLength > delta.MaxWindowSize || w.TargetLength < 0 || w.TargetLength > delta.MaxWindowSize {
		return svn.NewError(svn.ErrSvndiffCorruptWindow, "window sizes exceed limits")
	}
	if w.SourceLength != 0 {
		if err := r.readSource(w); err != nil {
			return err
		}
	}
	// The decoder already validated the window. Single-op literal or source
	// views can be referenced directly until the next NextWindow call, and
	// multi-op windows reuse r.target across windows of the same stream.
	if len(w.Ops) == 1 && w.Ops[0].Kind == delta.OpNew {
		op := w.Ops[0]
		if op.Offset >= 0 && op.Length > 0 && op.Length == w.TargetLength && op.Length <= len(w.NewData) && op.Offset <= len(w.NewData)-op.Length {
			r.pending = w.NewData[op.Offset : op.Offset+op.Length]
			return nil
		}
	}
	if len(w.Ops) == 1 && w.Ops[0].Kind == delta.OpSource {
		op := w.Ops[0]
		limit := min(w.SourceLength, len(r.view))
		if op.Offset >= 0 && op.Length > 0 && op.Length == w.TargetLength && op.Length <= limit && op.Offset <= limit-op.Length {
			r.pending = r.view[op.Offset : op.Offset+op.Length]
			return nil
		}
	}
	if cap(r.target) < w.TargetLength {
		releaseRepWindowBuf(r.target)
		r.target = acquireRepWindowBuf(w.TargetLength)[:0]
	}
	var err error
	r.target, err = delta.ApplyWindowInto(r.target[:0], r.view[:w.SourceLength], *w)
	r.pending = r.target
	return err
}

func (t *Transaction) sendDelta(ctx context.Context, base *Representation, target io.Reader, encoder delta.WindowHandler) (svn.Checksum, error) {
	if base == nil {
		return delta.SendStream(nil, target, encoder)
	}
	stream, err := t.filesystem.openBase(ctx, base)
	if err != nil {
		return svn.Checksum{}, err
	}
	defer stream.close()
	sum, err := delta.SendStream(stream, target, encoder)
	if err == nil {
		_, err = io.Copy(io.Discard, stream)
	}
	return sum, err
}
