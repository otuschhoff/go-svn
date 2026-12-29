//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// On macOS, Apache svnmucc blocks on either fcntl or flock; unlike Linux,
// fcntl alone suffices to serialize with APR there.
func lockFile(file *os.File) error {
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	return waitLock(func() error {
		return unix.FcntlFlock(fd, unix.F_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	})
}

func tryLockFile(file *os.File) error {
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	if err := unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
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
	if err := unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK, Whence: 0, Start: 0, Len: 0}); err != nil {
		return fmt.Errorf("release record lock on %s: %w", file.Name(), err)
	}
	return nil
}
