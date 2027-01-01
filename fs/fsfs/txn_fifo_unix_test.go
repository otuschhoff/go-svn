//go:build unix

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnCurrentPropsAndProtorevRejectWriterlessFIFOs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-fifo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/fifo.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	runBounded := func(label string, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case gotErr := <-done:
			if !errors.Is(gotErr, svn.ErrFSCorrupt) {
				t.Fatalf("%s on writerless FIFO = %v, want ErrFSCorrupt", label, gotErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s hung on writerless FIFO", label)
		}
	}

	txImpl := tx.(*Transaction)

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Writerless FIFO at .txn/props fails Properties() and ChangeProperty() promptly with ErrFSCorrupt.
	propsRel := txImpl.txnFileRelative("props")
	propsPath := txImpl.path("props")
	origProps, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props): %v", err)
	}
	_ = dbRoot.Remove(propsRel)
	if err = syscall.Mkfifo(propsPath, 0o600); err != nil {
		t.Skipf("mkfifo unsupported on temp fs: %v", err)
	}
	runBounded("Properties", func() error {
		_, pErr := tx.Properties(ctx)
		return pErr
	})
	runBounded("ChangeProperty", func() error {
		return tx.ChangeProperty(ctx, "svn:log", []byte("msg"))
	})
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Writerless FIFO at protorev fails ApplyText() and Commit() promptly with ErrFSCorrupt.
	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = syscall.Mkfifo(protoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(protorev): %v", err)
	}
	runBounded("ApplyText", func() error {
		return tr.ApplyText(ctx, "/fifo.txt", strings.NewReader("body\n"))
	})
	runBounded("Commit", func() error {
		_, cErr := tx.Commit(ctx, nil, false)
		return cErr
	})

	// 3. Writerless FIFO at db/txn-current fails BeginTxn() promptly with ErrFSCorrupt.
	txnCurPath := filepath.Join(repoDir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = syscall.Mkfifo(txnCurPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(txn-current): %v", err)
	}
	runBounded("BeginTxn", func() error {
		_, bErr := fsys.BeginTxn(ctx, 0)
		return bErr
	})
}
