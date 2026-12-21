//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// On macOS, Apache svnmucc blocks on either fcntl or flock; unlike Linux,
// fcntl alone suffices to serialize with APR there.
func lockFile(file *os.File) error {
	return waitLock(func() error {
		return unix.FcntlFlock(file.Fd(), unix.F_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	})
}

func tryLockFile(file *os.File) error {

	return unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func lockBusy(err error) bool {
	return err == unix.EACCES || err == unix.EAGAIN || err == unix.EWOULDBLOCK
}

func unlockFile(file *os.File) error {
	return unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK, Whence: 0, Start: 0, Len: 0})
}
