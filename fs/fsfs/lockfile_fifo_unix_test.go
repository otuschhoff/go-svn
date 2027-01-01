//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAdvisoryLocksRejectWriterlessFIFOsWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "fifo-lockfiles")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	runBoundedFIFO := func(fifoPath string, fn func() error) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case res := <-done:
			return res
		case <-time.After(3 * time.Second):
			// Wake any stranded open(2) on the FIFO before failing so the goroutine exits cleanly.
			if dirRoot, rErr := os.OpenRoot(filepath.Dir(fifoPath)); rErr == nil {
				if wake, wErr := dirRoot.OpenFile(filepath.Base(fifoPath), os.O_RDWR|unix.O_NONBLOCK, 0); wErr == nil {
					_ = wake.Close()
				}
				_ = dirRoot.Close()
			}
			<-done //nolint:errcheck // drain worker channel after waking FIFO so goroutine exits before Fatalf
			t.Fatalf("operation on FIFO %s blocked in open/lock", fifoPath)
			return nil
		}
	}

	// 1. Writerless FIFO at db/write-lock fails promptly with ErrFSCorrupt.
	writeLockFIFO := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLockFIFO)
	if err = unix.Mkfifo(writeLockFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo(write-lock): %v", err)
	}
	if lErr := runBoundedFIFO(writeLockFIFO, func() error {
		_, lockErr := fsys.Lock(ctx, "/fifo.txt", "", "alice", "", time.Time{}, false)
		return lockErr
	}); !errors.Is(lErr, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(FIFO at db/write-lock) = %v, want ErrFSCorrupt", lErr)
	}
	_ = os.Remove(writeLockFIFO)

	// 2. Writerless FIFO at standalone withWriteLock target fails promptly with ErrFSCorrupt.
	standaloneFIFO := filepath.Join(t.TempDir(), "standalone-lock")
	if err = unix.Mkfifo(standaloneFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo(standalone): %v", err)
	}
	if wErr := runBoundedFIFO(standaloneFIFO, func() error {
		return withWriteLock(ctx, standaloneFIFO, func() error { return nil })
	}); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("withWriteLock(FIFO) = %v, want ErrFSCorrupt", wErr)
	}
}

// Not parallel because unix.Umask is process-wide.
func TestWriteLockFileZeroPermUnderOwnerMaskingUmask(t *testing.T) {
	dir := t.TempDir()
	zeroLock := filepath.Join(dir, "locks", "abc", "abcdef0123456789abcdef0123456789")
	if err := os.MkdirAll(filepath.Dir(zeroLock), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	oldMask := unix.Umask(0o477)
	err := writeLockFile(zeroLock, svn.Props{"path": []byte("/umask-zero.txt")}, 0)
	unix.Umask(oldMask)
	if err != nil {
		t.Fatalf("writeLockFile(perm=0, umask=0477): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(zeroLock, 0o600) })

	st, err := os.Stat(zeroLock)
	if err != nil || st.Mode().Perm() != 0 {
		t.Fatalf("Stat(zeroLock) mode = (%v, %v), want 0000", st, err)
	}
}
