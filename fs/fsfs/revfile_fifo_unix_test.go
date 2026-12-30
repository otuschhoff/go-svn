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

func TestOpenRevisionRejectsWriterlessFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	fifoDir := filepath.Join(t.TempDir(), "fifo-repo")
	created, err := Create(ctx, fifoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, created)

	rev0Path := filepath.Join(fifoDir, "db", "revs", "0", "0")
	if err = os.Chmod(rev0Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(rev0Path); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mkfifo(rev0Path, 0o600); err != nil {
		t.Skipf("mkfifo unsupported on temp filesystem: %v", err)
	}

	reopened, err := Open(ctx, fifoDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	done := make(chan error, 1)
	go func() {
		_, rErr := reopened.RevisionRoot(ctx, 0)
		done <- rErr
	}()
	select {
	case rErr := <-done:
		if !errors.Is(rErr, svn.ErrFSCorrupt) {
			t.Fatalf("RevisionRoot(writerless FIFO) = %v, want ErrFSCorrupt", rErr)
		}
	case <-time.After(3 * time.Second):
		// Unblock any hung open(O_RDONLY) by opening O_RDWR before failing the test.
		if f, oErr := os.OpenFile(rev0Path, os.O_RDWR, 0); oErr == nil { //nolint:gosec // test temp FIFO cleanup
			_ = f.Close()
		}
		t.Fatal("RevisionRoot hung on writerless FIFO")
	}
}
