package delta

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	_ = handler.Close()
	_ = file.Close(ctx, nil)
	_ = root.Close(ctx)
	_ = editor.CloseEdit(ctx)
	want := strings.Join([]string{"set-target-revision 2", "open-root 1", "add-file a", "apply-text-delta", "window 3", "close-windows", "close-file", "close-directory", "close-edit", ""}, "\n")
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
	if !errors.Is(err, svn.ErrChecksumMismatch) || err.Error() != svn.ErrChecksumMismatch.Error()+": base checksum" {
		t.Fatalf("unexpected base checksum error: %+v", err)
	}
}
