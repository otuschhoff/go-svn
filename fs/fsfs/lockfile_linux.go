package fsfs

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// APR builds use either flock or fcntl (libsvn_subr/io.c: apr_file_lock).
// Linux keeps them independent. Cover both, using an open-file-description
// record lock so closing another descriptor cannot drop it.
func lockFile(file *os.File) error {
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	if err := waitLock(func() error { return unix.Flock(int(fd), unix.LOCK_EX) }); err != nil {
		return err
	}
	if err := waitLock(func() error {
		return unix.FcntlFlock(fd, unix.F_OFD_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	}); err != nil {
		_ = unix.Flock(int(fd), unix.LOCK_UN)
		return err
	}
	return nil
}

func tryLockFile(file *os.File) error {
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	if err := unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("try flock %s: %w", file.Name(), err)
	}
	if err := unix.FcntlFlock(fd, unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		_ = unix.Flock(int(fd), unix.LOCK_UN)
		return fmt.Errorf("try record lock on %s: %w", file.Name(), err)
	}
	return nil
}

func lockBusy(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

func unlockFile(file *os.File) error {
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	// Both locks are also released by the deferred Close on any error.
	if err := unix.FcntlFlock(fd, unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_UNLCK}); err != nil {
		return fmt.Errorf("release record lock on %s: %w", file.Name(), err)
	}
	if err := unix.Flock(int(fd), unix.LOCK_UN); err != nil {
		return fmt.Errorf("release flock on %s: %w", file.Name(), err)
	}
	return nil
}
