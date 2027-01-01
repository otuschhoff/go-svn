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

func TestLocksRejectWriterlessFIFOOnGetLockGetLocksLockAndUnlock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "locks-fifo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/fifo.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	lockTarget := fsys.lockPath(lockDigest("/fifo.txt"))
	if err = os.MkdirAll(filepath.Dir(lockTarget), 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err = syscall.Mkfifo(lockTarget, 0o600); err != nil {
		t.Skipf("mkfifo unsupported on temp fs: %v", err)
	}

	runBounded := func(label string, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case gotErr := <-done:
			if !errors.Is(gotErr, svn.ErrFSCorrupt) || !strings.Contains(gotErr.Error(), "not a regular file") {
				t.Fatalf("%s on writerless FIFO = %v, want ErrFSCorrupt not a regular file", label, gotErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s hung on writerless FIFO at %s", label, lockTarget)
		}
	}

	runBounded("GetLock", func() error {
		_, gErr := fsys.GetLock(ctx, "/fifo.txt")
		return gErr
	})
	runBounded("GetLocks", func() error {
		_, gErr := fsys.GetLocks(ctx, "/fifo.txt", svn.DepthInfinity)
		return gErr
	})
	runBounded("Lock", func() error {
		_, lErr := fsys.Lock(ctx, "/fifo.txt", "", "alice", "comment", time.Time{}, true)
		return lErr
	})
	runBounded("Unlock", func() error {
		return fsys.Unlock(ctx, "/fifo.txt", "", true)
	})

	// syncRevpropDirInRoot must also reject a writerless FIFO promptly via O_NONBLOCK.
	fifoDirRoot, err := os.OpenRoot(filepath.Dir(lockTarget))
	if err != nil {
		t.Fatalf("OpenRoot(shard): %v", err)
	}
	defer func() { _ = fifoDirRoot.Close() }()
	done := make(chan error, 1)
	go func() { done <- syncRevpropDirInRoot(fifoDirRoot, filepath.Base(lockTarget)) }()
	select {
	case syncErr := <-done:
		if !errors.Is(syncErr, svn.ErrFSCorrupt) {
			t.Fatalf("syncRevpropDirInRoot(FIFO) = %v, want ErrFSCorrupt", syncErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("syncRevpropDirInRoot hung on writerless FIFO")
	}
}
