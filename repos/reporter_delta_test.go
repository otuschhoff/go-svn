package repos

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

type sizingFile struct {
	delta.FileEditor
	total, maximum int
}

func (f *sizingFile) ApplyTextDelta(context.Context, *svn.Checksum) (delta.WindowHandler, error) {
	return delta.WindowHandlerFunc(func(w *delta.Window) error {
		if w != nil {
			f.total += len(w.NewData)
			f.maximum = max(f.maximum, len(w.NewData))
		}
		return nil
	}), nil
}

func TestSendTextDeltaBoundsLargeFiles(t *testing.T) {
	const size = 50 << 20
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	txn, err := repo.fs.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if makeFileErr := root.MakeFile(ctx, "/large"); makeFileErr != nil {
		t.Fatal(makeFileErr)
	}
	if applyTextErr := root.ApplyText(ctx, "/large", bytes.NewReader(make([]byte, size))); applyTextErr != nil {
		t.Fatal(applyTextErr)
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := repo.Root(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	file := &sizingFile{}
	if err := sendTextDelta(ctx, file, nil, nil, "", target, "/large", true); err != nil {
		t.Fatal(err)
	}
	if file.total != size || file.maximum > delta.MaxWindowSize {
		t.Fatalf("total=%d maximum=%d", file.total, file.maximum)
	}
}

type corruptReportStream struct{}

func (corruptReportStream) NextWindow() (*delta.Window, error) {
	return nil, svn.Wrap(svn.ErrFSCorrupt, "truncated delta", io.EOF)
}

func TestSendReportWindows(t *testing.T) {
	ctx := t.Context()
	stop := errors.New("stop receiving windows")
	handler := delta.WindowHandlerFunc(func(*delta.Window) error { return stop })
	if err := sendReportWindows(ctx, delta.Windows(), handler); err != nil {
		t.Fatalf("empty stream: %v", err)
	}
	if err := sendReportWindows(ctx, delta.Windows(delta.Window{}), handler); err != stop { //nolint:errorlint // The caller must receive the callback's stop sentinel, not a wrapper.
		t.Fatalf("window callback: %v", err)
	}
	if err := sendReportWindows(ctx, corruptReportStream{}, handler); !errors.Is(err, svn.ErrFSCorrupt) || !errors.Is(err, io.EOF) || err.Error() != "truncated delta" {
		t.Fatalf("corrupt EOF: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := sendReportWindows(canceled, delta.Windows(), handler); err != context.Canceled { //nolint:errorlint // Check cancellation identity and precedence over EOF.
		t.Fatalf("canceled stream: %v", err)
	}
}
