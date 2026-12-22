package repos

import (
	"bytes"
	"context"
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
