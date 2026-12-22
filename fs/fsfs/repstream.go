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
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// Like libsvn_fs_fs/cached_data.c: get_contents, pull one window per
// delta level. Do not materialize each predecessor as a full temporary file.
type baseStream struct {
	ctx           context.Context
	header        representationHeader
	windows       delta.WindowReader
	parent        *baseStream
	view, pending []byte
	offset        int64
	done          bool
	rep           *Representation
	md, sha       hash.Hash
	count         int64
}

func (fs *FS) openBase(ctx context.Context, rep *Representation) (*baseStream, error) {
	if rep == nil {
		return nil, nil
	}
	h, err := fs.readRepresentation(rep)
	if err != nil {
		return nil, err
	}
	stream, err := fs.openStream(ctx, h)
	if err == nil {
		stream.verify(rep)
	}
	return stream, err
}

func (fs *FS) openStream(ctx context.Context, h representationHeader) (*baseStream, error) {
	var top, last *baseStream
	var err error
	for depth := 0; ; depth++ {
		if depth >= maxRepresentationDepth {
			_ = h.close()
			top.close()
			return nil, fmt.Errorf("%w: excessive delta depth", svn.ErrFSCorrupt)
		}
		r := &baseStream{ctx: ctx, header: h}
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
				return nil, errctx.Wrap("open representation decoder", err)
			}
		}
		if h.base == nil {
			break
		}
		h, err = fs.readRepresentation(h.base)
		if err != nil {
			top.close()
			return nil, err
		}
	}
	return top, nil
}

func (r *baseStream) close() {
	for ; r != nil; r = r.parent {
		_ = r.header.close()
	}
}

func (r *baseStream) verify(rep *Representation) {
	r.rep, r.md, r.sha = rep, md5.New(), sha1.New()
}

func (r *baseStream) record(p []byte) {
	if r.rep != nil {
		r.count += int64(len(p))
		r.md.Write(p)
		r.sha.Write(p)
	}
}

func (r *baseStream) finish() error {
	r.done = true
	if err := r.header.finish(); err != nil {
		return err
	}
	// Even a shorter target must validate the unused tail and ENDREP of its base.
	if r.parent != nil {
		if _, err := io.Copy(io.Discard, r.parent); err != nil {
			return errctx.Wrap("verify delta base tail", err)
		}
	}
	if rep := r.rep; rep != nil {
		if rep.ExpandedSize >= 0 && r.count != rep.ExpandedSize {
			return fmt.Errorf("%w: representation expanded to %d bytes, want %d", svn.ErrFSCorrupt, r.count, rep.ExpandedSize)
		}
		if rep.MD5 != "" && !strings.EqualFold(hex.EncodeToString(r.md.Sum(nil)), rep.MD5) {
			return fmt.Errorf("%w: representation MD5 mismatch", svn.ErrChecksumMismatch)
		}
		if rep.SHA1 != "" && !strings.EqualFold(hex.EncodeToString(r.sha.Sum(nil)), rep.SHA1) {
			return fmt.Errorf("%w: representation SHA1 mismatch", svn.ErrChecksumMismatch)
		}
	}
	return io.EOF
}

// NextWindow passes stored instructions through while checking their fulltext.
func (r *baseStream) NextWindow() (*delta.Window, error) {
	if r.done {
		return nil, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return nil, errctx.Wrap("read representation window", err)
	}
	w, err := r.windows.NextWindow()
	if errors.Is(err, io.EOF) {
		return nil, r.finish()
	}
	if err != nil {
		return nil, errctx.Wrap("decode representation window", err)
	}
	if err = r.next(w); err != nil {
		return nil, err
	}
	r.record(r.pending)
	return w, nil
}

func (r *baseStream) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	if r.header.plain {
		if err := r.ctx.Err(); err != nil {
			return 0, errctx.Wrap("read plain representation", err)
		}
		n, err := r.header.data.Read(p)
		r.record(p[:n])
		if !errors.Is(err, io.EOF) {
			return n, errctx.Wrap("read representation data", err)
		}
		if n > 0 {
			return n, nil
		}
		return n, r.finish()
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

func (r *baseStream) readSource(w *delta.Window) error {
	if r.parent == nil || w.SourceOffset < r.offset {
		return fmt.Errorf("%w: missing delta source", svn.ErrFSCorrupt)
	}
	// Source views advance monotonically but may overlap.
	skip := w.SourceOffset - r.offset
	if skip > int64(len(r.view)) {
		if _, err := io.CopyN(io.Discard, r.parent, skip-int64(len(r.view))); err != nil {
			return fmt.Errorf("%w: short delta base: %w", svn.ErrFSCorrupt, err)
		}
		r.view = r.view[:0]
	} else {
		r.view = r.view[:copy(r.view, r.view[skip:])]
	}
	r.offset = w.SourceOffset
	if extra := w.SourceLength - len(r.view); extra > 0 {
		n := len(r.view)
		r.view = append(r.view, make([]byte, extra)...)
		if _, err := io.ReadFull(r.parent, r.view[n:]); err != nil {
			return fmt.Errorf("%w: short delta base: %w", svn.ErrFSCorrupt, err)
		}
	}
	return nil
}

func (r *baseStream) next(w *delta.Window) error {
	if w.SourceLength != 0 {
		if err := r.readSource(w); err != nil {
			return err
		}
	}
	// The decoder already validated the window. A literal needs no second copy.
	if len(w.Ops) == 1 && w.Ops[0].Kind == delta.OpNew {
		r.pending = w.NewData
		return nil
	}
	if len(w.Ops) == 1 && w.Ops[0].Kind == delta.OpSource {
		op := w.Ops[0]
		r.pending = r.view[op.Offset : op.Offset+op.Length]
		return nil
	}
	var err error
	r.pending, err = delta.ApplyWindow(r.view[:w.SourceLength], *w)
	return errctx.Wrap("apply representation window", err)
}

func (t *Transaction) sendDelta(ctx context.Context, base *Representation, target io.Reader, encoder delta.WindowHandler) (svn.Checksum, error) {
	var source io.Reader
	if base != nil {
		stream, err := t.filesystem.openBase(ctx, base)
		if err != nil {
			return svn.Checksum{}, err
		}
		defer stream.close()
		source = stream
	}
	sum, err := delta.SendStream(source, target, encoder)
	if err != nil {
		return sum, err //nolint:wrapcheck // SendStream forwards target reader and window handler errors.
	}
	if source != nil {
		_, err = io.Copy(io.Discard, source)
	}
	return sum, errctx.Wrap("verify remaining delta base", err)
}
