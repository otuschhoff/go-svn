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
	timedOut := false
	defer func() {
		if !timedOut {
			_ = tx.Abort(ctx)
		}
	}()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/fifo.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// runBounded wakes any blocked open(2) on fifoRel via O_RDWR|O_NONBLOCK and
	// skips deferred tx.Abort on timeout so a regression never hangs on transaction.mu.
	runBounded := func(label, fifoRel string, wantCode svn.Code, fn func() error) {
		t.Helper()
		var gotErr error
		done := make(chan struct{})
		go func() {
			gotErr = fn()
			close(done)
		}()
		select {
		case <-done:
			if wantCode != 0 && !errors.Is(gotErr, wantCode) {
				t.Fatalf("%s on writerless FIFO = %v, want %v", label, gotErr, wantCode)
			}
			if wantCode == 0 && gotErr == nil {
				t.Fatalf("%s succeeded on writerless FIFO", label)
			}
		case <-time.After(3 * time.Second):
			timedOut = true
			if wake, wErr := dbRoot.OpenFile(fifoRel, os.O_RDWR|syscall.O_NONBLOCK, 0); wErr == nil {
				select {
				case <-done:
				case <-time.After(250 * time.Millisecond):
				}
				_ = wake.Close()
			}
			t.Fatalf("%s hung on writerless FIFO %s", label, fifoRel)
		}
	}

	txImpl := tx.(*Transaction)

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
	runBounded("Properties", propsRel, svn.ErrFSCorrupt, func() error {
		_, pErr := tx.Properties(ctx)
		return pErr
	})
	runBounded("ChangeProperty", propsRel, svn.ErrFSCorrupt, func() error {
		return tx.ChangeProperty(ctx, "svn:log", []byte("msg"))
	})
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Writerless FIFO at protorev fails ApplyText() and Commit() promptly with ErrFSCorrupt.
	protoRel := txImpl.protoRelative()
	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = syscall.Mkfifo(protoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(protorev): %v", err)
	}
	runBounded("ApplyText", protoRel, svn.ErrFSCorrupt, func() error {
		return tr.ApplyText(ctx, "/fifo.txt", strings.NewReader("body\n"))
	})
	runBounded("Commit", protoRel, svn.ErrFSCorrupt, func() error {
		_, cErr := tx.Commit(ctx, nil, false)
		return cErr
	})

	// 3. Pre-existing writerless FIFOs at next transaction's .rev and .rev-lock
	// are rejected exclusively without blocking BeginTxn while holding txn-current-lock.
	for i, suffix := range []string{"", "-lock"} {
		nextSeqName := "0-" + string(rune('1'+i))
		fifoRel := filepath.Join("txn-protorevs", nextSeqName+".rev"+suffix)
		if err = syscall.Mkfifo(filepath.Join(repoDir, "db", fifoRel), 0o600); err != nil {
			t.Fatalf("Mkfifo(%s): %v", fifoRel, err)
		}
		probeTxn := &Transaction{filesystem: fsys, name: nextSeqName, base: 0}
		runBounded("create("+fifoRel+")", fifoRel, 0, func() error {
			return probeTxn.create(ctx)
		})
	}
	// BeginTxn skips past those pre-existing .rev/.rev-lock FIFOs via O_EXCL without blocking.
	doneBegin := make(chan error, 1)
	go func() {
		nextTx, bErr := fsys.BeginTxn(ctx, 0)
		if nextTx != nil {
			_ = nextTx.Abort(ctx)
		}
		doneBegin <- bErr
	}()
	select {
	case bErr := <-doneBegin:
		if bErr != nil {
			t.Fatalf("BeginTxn self-heal past .rev/.rev-lock FIFOs: %v", bErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("BeginTxn hung on pre-existing .rev/.rev-lock FIFOs")
	}

	// 4. Writerless FIFO at db/txn-current fails BeginTxn() promptly with ErrFSCorrupt.
	txnCurPath := filepath.Join(repoDir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = syscall.Mkfifo(txnCurPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(txn-current): %v", err)
	}
	runBounded("BeginTxn", "txn-current", svn.ErrFSCorrupt, func() error {
		_, bErr := fsys.BeginTxn(ctx, 0)
		return bErr
	})
}
