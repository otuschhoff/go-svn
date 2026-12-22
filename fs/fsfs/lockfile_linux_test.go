package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriteLockExcludesAPR(t *testing.T) {
	name := filepath.Join(t.TempDir(), "write-lock")
	err := withWriteLock(t.Context(), name, func() error {
		other, err := os.OpenFile(name, os.O_RDWR, 0) //nolint:gosec // Fixed lock name inside t.TempDir().
		if err != nil {
			return err
		}
		defer func() {
			if err := other.Close(); err != nil {
				t.Error(err)
			}
		}()
		if err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("APR flock while Go holds write-lock: %v", err)
		}
		if err := unix.FcntlFlock(other.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EACCES) {
			t.Fatalf("APR fcntl while Go holds write-lock: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
