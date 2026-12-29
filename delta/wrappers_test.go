package delta

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestCancelStopsDelegation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	child := &countingEditor{}
	editor := Cancel(ctx, child)
	cancel()
	if err := editor.SetTargetRevision(context.Background(), 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if child.calls != 0 {
		t.Fatalf("delegated %d calls", child.calls)
	}
	if err := editor.AbortEdit(context.Background()); err != nil || child.calls != 1 {
		t.Fatalf("abort error = %v, calls = %d", err, child.calls)
	}
}

func TestTraceCallOrder(t *testing.T) {
	var output bytes.Buffer
	editor := Trace(&output, Noop())
	ctx := context.Background()
	_ = editor.SetTargetRevision(ctx, 2)
	root, _ := editor.OpenRoot(ctx, 1)
	file, _ := root.AddFile(ctx, "a", nil)
	handler, _ := file.ApplyTextDelta(ctx, nil)
	_ = handler.Window(&Window{TargetLength: 3})
	_ = handler.Window(nil)
	_ = handler.Close()
	_ = file.Close(ctx, nil)
	_ = root.Close(ctx)
	_ = editor.CloseEdit(ctx)
	want := strings.Join([]string{"set-target-revision 2", "open-root 1", "add-file a", "apply-text-delta", "window 3", "window nil", "close-windows", "close-file", "close-directory", "close-edit", ""}, "\n")
	if output.String() != want {
		t.Fatalf("trace = %q, want %q", output.String(), want)
	}
}

func TestSendContentsPreservesWindowCallbackError(t *testing.T) {
	stop := errors.New("stop edit")
	for _, stopAt := range []int{1, 2} {
		calls := 0
		callback := WindowHandlerFunc(func(*Window) error {
			calls++
			if calls == stopAt {
				return stop
			}
			return nil
		})
		traced := &traceWindows{trace: &traceWriter{writer: io.Discard}, handler: callback}
		handler := &cancelWindows{ctx: t.Context(), handler: traced}
		_, err := SendContents([]byte("data"), handler)
		if err != stop { //nolint:errorlint // A wrapped error would break callback sentinel identity.
			t.Fatalf("call %d: got %v, want the original callback error", stopAt, err)
		}
		if calls != stopAt {
			t.Fatalf("got %d calls, want %d", calls, stopAt)
		}
	}
}

func TestEditorWrappersPreserveSVNError(t *testing.T) {
	ctx := t.Context()
	editor := Cancel(ctx, Trace(io.Discard, NewTreeBuilder()))
	root, err := editor.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	file, err := root.AddFile(ctx, "file", nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong := svn.Sum(svn.ChecksumMD5, []byte("wrong"))
	_, err = file.ApplyTextDelta(ctx, &wrong)
	if !errors.Is(err, svn.ErrChecksumMismatch) || err.Error() != "base checksum" {
		t.Fatalf("unexpected base checksum error: %+v", err)
	}
}

type nilDeltaEditor struct{ noopEditor }

func (nilDeltaEditor) OpenRoot(context.Context, svn.Revnum) (DirEditor, error) {
	return nilDeltaDir{}, nil
}

type nilDeltaDir struct{ noopDir }

func (nilDeltaDir) AddFile(context.Context, string, *CopySource) (FileEditor, error) {
	return nilDeltaFile{}, nil
}

type nilDeltaFile struct{ noopFile }

func (nilDeltaFile) ApplyTextDelta(context.Context, *svn.Checksum) (WindowHandler, error) {
	return nil, nil
}

type failingRootEditor struct{ noopEditor }

func (failingRootEditor) OpenRoot(context.Context, svn.Revnum) (DirEditor, error) {
	return nil, svn.ErrFSNotFound
}

func TestEditorWrappersNilHandlerAndPartialOpenCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// Nil constructors fall back cleanly without panicking.
	var nilCtx context.Context
	for _, ed := range []Editor{Cancel(nilCtx, nil), Trace(nil, nil), DepthFilter(nil, svn.DepthInfinity, "")} {
		root, err := ed.OpenRoot(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err = root.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// A FileEditor returning (nil, nil) from ApplyTextDelta must stay untyped nil.
	wrapped := Cancel(ctx, Trace(io.Discard, Compose(nilDeltaEditor{}, nilDeltaEditor{})))
	root, err := wrapped.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	file, err := root.AddFile(ctx, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil || handler != nil {
		t.Fatalf("handler = %#v, err = %v; want (nil, nil)", handler, err)
	}
	// Partial OpenRoot failure in Compose aborts already-opened siblings.
	first := &countingEditor{}
	composed := Compose(first, failingRootEditor{})
	if _, openErr := composed.OpenRoot(ctx, 0); !errors.Is(openErr, svn.ErrFSNotFound) {
		t.Fatalf("expected ErrFSNotFound, got %v", openErr)
	}
	// OpenRoot + Close(root) + AbortEdit == 3 calls on first.
	if first.calls != 3 {
		t.Fatalf("first.calls = %d, want 3 (OpenRoot + Close + AbortEdit)", first.calls)
	}
}

type nilChildDir struct {
	noopDir
	err error
}

func (d nilChildDir) AddDirectory(context.Context, string, *CopySource) (DirEditor, error) {
	return nil, d.err
}

func (d nilChildDir) OpenDirectory(context.Context, string, svn.Revnum) (DirEditor, error) {
	return nil, d.err
}

func (d nilChildDir) AddFile(context.Context, string, *CopySource) (FileEditor, error) {
	return nil, d.err
}

func (d nilChildDir) OpenFile(context.Context, string, svn.Revnum) (FileEditor, error) {
	return nil, d.err
}

type nilChildEditor struct {
	noopEditor
	dir nilChildDir
}

func (e nilChildEditor) OpenRoot(context.Context, svn.Revnum) (DirEditor, error) {
	return e.dir, nil
}

func TestDepthFilterNilChildFallbackAndErrorPropagation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Underlying AddDirectory/OpenDirectory returning (nil, nil) at an allowed
	// depth must yield a non-nil, usable DirEditor instead of nil.
	ed := DepthFilter(nilChildEditor{}, svn.DepthInfinity, "")
	root, err := ed.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	added, err := root.AddDirectory(ctx, "a", nil)
	if err != nil || added == nil {
		t.Fatalf("AddDirectory = (%#v, %v), want non-nil DirEditor and nil error", added, err)
	}
	if err = added.ChangeProp(ctx, "k", []byte("v")); err != nil {
		t.Fatalf("added.ChangeProp: %v", err)
	}
	if err = added.Close(ctx); err != nil {
		t.Fatalf("added.Close: %v", err)
	}
	opened, err := root.OpenDirectory(ctx, "b", 1)
	if err != nil || opened == nil {
		t.Fatalf("OpenDirectory = (%#v, %v), want non-nil DirEditor and nil error", opened, err)
	}
	if err = opened.Close(ctx); err != nil {
		t.Fatalf("opened.Close: %v", err)
	}
	addedFile, err := root.AddFile(ctx, "f1", nil)
	if err != nil || addedFile == nil {
		t.Fatalf("AddFile = (%#v, %v), want non-nil FileEditor and nil error", addedFile, err)
	}
	if err = addedFile.Close(ctx, nil); err != nil {
		t.Fatalf("addedFile.Close: %v", err)
	}
	openedFile, err := root.OpenFile(ctx, "f2", 1)
	if err != nil || openedFile == nil {
		t.Fatalf("OpenFile = (%#v, %v), want non-nil FileEditor and nil error", openedFile, err)
	}
	if err = openedFile.Close(ctx, nil); err != nil {
		t.Fatalf("openedFile.Close: %v", err)
	}
	if err = root.Close(ctx); err != nil {
		t.Fatalf("root.Close: %v", err)
	}

	// Underlying errors must still propagate unchanged.
	failing := DepthFilter(nilChildEditor{dir: nilChildDir{err: svn.ErrFSNotFound}}, svn.DepthInfinity, "")
	failRoot, err := failing.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = failRoot.AddDirectory(ctx, "a", nil); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("AddDirectory error = %v, want ErrFSNotFound", err)
	}
	if _, err = failRoot.OpenDirectory(ctx, "b", 1); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OpenDirectory error = %v, want ErrFSNotFound", err)
	}
}

func TestNilCodecStreamGuardsAndComposeFastPaths(t *testing.T) {
	t.Parallel()

	// Nil and zero-value Decoder/Encoder/TxDeltaStream never panic.
	var nilDec *Decoder
	if nilDec.Version() != 0 {
		t.Fatalf("nil Decoder.Version() = %d", nilDec.Version())
	}
	if _, err := nilDec.NextWindow(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Decoder.NextWindow() = %v", err)
	}
	if _, err := (&Decoder{}).NextWindow(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("zero Decoder.NextWindow() = %v", err)
	}

	var nilEnc *Encoder
	if err := nilEnc.WriteWindow(Window{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Encoder.WriteWindow() = %v", err)
	}
	if err := nilEnc.Close(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Encoder.Close() = %v", err)
	}
	if err := (&Encoder{}).WriteWindow(Window{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("zero Encoder.WriteWindow() = %v", err)
	}
	if _, err := appendZlibSection(nil, bytes.Repeat([]byte("a"), minZlibCompressSize), 99); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("appendZlibSection invalid compression = %v", err)
	}

	var nilStream *TxDeltaStream
	if nilStream.MD5() != nil {
		t.Fatal("nil TxDeltaStream.MD5() should be nil")
	}
	if _, err := nilStream.NextWindow(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil TxDeltaStream.NextWindow() = %v", err)
	}

	// Svndiff header whose SourceOffset + SourceLength overflows int64 is rejected.
	var raw bytes.Buffer
	raw.WriteString("SVN\x00")
	var hdr []byte
	hdr = appendVarint(hdr, math.MaxInt64) // SourceOffset
	hdr = appendVarint(hdr, 1)             // SourceLength -> overflows int64
	hdr = appendVarint(hdr, 1)             // TargetLength
	hdr = appendVarint(hdr, 0)             // instructions len
	hdr = appendVarint(hdr, 0)             // new data len
	raw.Write(hdr)
	dec, err := NewDecoder(&raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = dec.NextWindow(); !errors.Is(err, svn.ErrSvndiffCorruptWindow) {
		t.Fatalf("overflow svndiff header error = %v, want ErrSvndiffCorruptWindow", err)
	}

	// Compose fast-paths: 0 editors -> Noop, 1 editor -> returned unwrapped.
	if _, ok := Compose(nil, nil).(noopEditor); !ok {
		t.Fatalf("Compose(nil, nil) returned %T, want noopEditor", Compose(nil, nil))
	}
	single := &countingEditor{}
	if got := Compose(nil, single, nil); got != single {
		t.Fatalf("Compose(single) returned %T, want original editor unwrapped", got)
	}

	// Compose cleanup and PathDriver tolerate nil ctx without panicking.
	var nilCtx context.Context
	first := &countingEditor{}
	if _, err = Compose(first, failingRootEditor{}).OpenRoot(nilCtx, 0); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("Compose nil ctx OpenRoot = %v", err)
	}
	root, _ := Noop().OpenRoot(t.Context(), 1)
	if err = PathDriver(nilCtx, root, []string{"a/b"}, 1, func(context.Context, DirEditor, string) (DirEditor, error) {
		return nil, nil
	}); err != nil {
		t.Fatalf("PathDriver(nil ctx) = %v", err)
	}
}

type strictNonNilCtxEditor struct{}

func requireNonNilCtx(ctx context.Context) {
	if ctx == nil {
		panic("nil context forwarded to downstream Editor")
	}
}

func (strictNonNilCtxEditor) SetTargetRevision(ctx context.Context, _ svn.Revnum) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxEditor) OpenRoot(ctx context.Context, _ svn.Revnum) (DirEditor, error) {
	requireNonNilCtx(ctx)
	return strictNonNilCtxDir{}, nil
}

func (strictNonNilCtxEditor) CloseEdit(ctx context.Context) error { requireNonNilCtx(ctx); return nil }

func (strictNonNilCtxEditor) AbortEdit(ctx context.Context) error { requireNonNilCtx(ctx); return nil }

type strictNonNilCtxDir struct{}

func (strictNonNilCtxDir) DeleteEntry(ctx context.Context, _ string, _ svn.Revnum) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxDir) AddDirectory(ctx context.Context, _ string, _ *CopySource) (DirEditor, error) {
	requireNonNilCtx(ctx)
	return strictNonNilCtxDir{}, nil
}

func (strictNonNilCtxDir) OpenDirectory(ctx context.Context, _ string, _ svn.Revnum) (DirEditor, error) {
	requireNonNilCtx(ctx)
	return strictNonNilCtxDir{}, nil
}

func (strictNonNilCtxDir) ChangeProp(ctx context.Context, _ string, _ []byte) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxDir) AbsentDirectory(ctx context.Context, _ string) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxDir) AddFile(ctx context.Context, _ string, _ *CopySource) (FileEditor, error) {
	requireNonNilCtx(ctx)
	return strictNonNilCtxFile{}, nil
}

func (strictNonNilCtxDir) OpenFile(ctx context.Context, _ string, _ svn.Revnum) (FileEditor, error) {
	requireNonNilCtx(ctx)
	return strictNonNilCtxFile{}, nil
}

func (strictNonNilCtxDir) AbsentFile(ctx context.Context, _ string) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxDir) Close(ctx context.Context) error { requireNonNilCtx(ctx); return nil }

type strictNonNilCtxFile struct{}

func (strictNonNilCtxFile) ApplyTextDelta(ctx context.Context, _ *svn.Checksum) (WindowHandler, error) {
	requireNonNilCtx(ctx)
	return noopWindows{}, nil
}

func (strictNonNilCtxFile) ChangeProp(ctx context.Context, _ string, _ []byte) error {
	requireNonNilCtx(ctx)
	return nil
}

func (strictNonNilCtxFile) Close(ctx context.Context, _ *svn.Checksum) error {
	requireNonNilCtx(ctx)
	return nil
}

func TestTraceSanitizesControlBytesAndWrappersNormalizeNilContext(t *testing.T) {
	t.Parallel()

	// 1. Trace hex-escapes control characters (\n, \r, \x00, \x1b, \x7f) in
	// paths and property names so untrusted inputs cannot forge trace lines.
	var traceBuf bytes.Buffer
	var nilCtx context.Context
	pipeline := Cancel(nilCtx, Trace(&traceBuf, DepthFilter(Compose(strictNonNilCtxEditor{}, strictNonNilCtxEditor{}), svn.DepthInfinity, "")))

	_ = pipeline.SetTargetRevision(nilCtx, 3)
	root, err := pipeline.OpenRoot(nilCtx, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = root.DeleteEntry(nilCtx, "bad\nline\r\x1b[31m", 2)
	sub, err := root.AddDirectory(nilCtx, "dir\x00nul", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.ChangeProp(nilCtx, "prop\nname\x7f", []byte("val"))
	_ = sub.AbsentDirectory(nilCtx, "abs\ndir")
	_ = sub.AbsentFile(nilCtx, "abs\rfile")
	f, err := sub.AddFile(nilCtx, "file\nforged", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.ChangeProp(nilCtx, "fprop\x1b", []byte("x"))
	wh, err := f.ApplyTextDelta(nilCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = wh.Window(&Window{TargetLength: 1})
	_ = wh.Close()
	_ = f.Close(nilCtx, nil)
	_ = sub.Close(nilCtx)
	_ = root.Close(nilCtx)
	_ = pipeline.CloseEdit(nilCtx)
	_ = pipeline.AbortEdit(nilCtx)

	lines := strings.Split(strings.TrimSuffix(traceBuf.String(), "\n"), "\n")
	if len(lines) != 17 {
		t.Fatalf("trace line count = %d, want 17 (no injected lines):\n%s", len(lines), traceBuf.String())
	}
	if strings.ContainsAny(traceBuf.String(), "\r\x00\x1b\x7f") {
		t.Fatalf("trace output retained unescaped control bytes: %q", traceBuf.String())
	}
	if !strings.Contains(traceBuf.String(), `delete-entry bad\x0aline\x0d\x1b[31m 2`) {
		t.Fatalf("unexpected sanitized trace: %q", traceBuf.String())
	}

	// 2. Standalone DepthFilter normalizes nil contexts on directories AND on
	// included files returned by both AddFile and OpenFile (no outer wrapper).
	standalone := DepthFilter(strictNonNilCtxEditor{}, svn.DepthInfinity, "")
	if err = standalone.SetTargetRevision(nilCtx, 1); err != nil {
		t.Fatal(err)
	}
	sRoot, err := standalone.OpenRoot(nilCtx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, openFileFn := range []func() (FileEditor, error){
		func() (FileEditor, error) { return sRoot.AddFile(nilCtx, "added.txt", nil) },
		func() (FileEditor, error) { return sRoot.OpenFile(nilCtx, "opened.txt", 1) },
	} {
		sf, fErr := openFileFn()
		if fErr != nil {
			t.Fatal(fErr)
		}
		if fErr = sf.ChangeProp(nilCtx, "k", []byte("v")); fErr != nil {
			t.Fatal(fErr)
		}
		if _, fErr = sf.ApplyTextDelta(nilCtx, nil); fErr != nil {
			t.Fatal(fErr)
		}
		if fErr = sf.Close(nilCtx, nil); fErr != nil {
			t.Fatal(fErr)
		}
	}
	if err = sRoot.Close(nilCtx); err != nil {
		t.Fatal(err)
	}
	if err = standalone.CloseEdit(nilCtx); err != nil {
		t.Fatal(err)
	}

	// 3. Typed-nil internal wrapper pointers and zero depthFile never panic.
	var zeroDepthFile depthFile
	_ = zeroDepthFile.ChangeProp(nilCtx, "k", nil)
	_, _ = zeroDepthFile.ApplyTextDelta(nilCtx, nil)
	_ = zeroDepthFile.Close(nilCtx, nil)
	for _, ed := range []Editor{(*cancelEditor)(nil), (*traceEditor)(nil), (*composedEditor)(nil), (*depthEditor)(nil)} {
		_ = ed.SetTargetRevision(nilCtx, 1)
		r, rErr := ed.OpenRoot(nilCtx, 1)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if r != nil {
			_ = r.Close(nilCtx)
		}
		_ = ed.CloseEdit(nilCtx)
		_ = ed.AbortEdit(nilCtx)
	}
}
