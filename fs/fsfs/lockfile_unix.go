//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

// On macOS, Apache svnmucc blocks on either fcntl or flock; unlike Linux,
// fcntl alone suffices to serialize with APR there.
func lockFile(file *os.File) error {
	return waitLock(func() error {
		return unix.FcntlFlock(file.Fd(), unix.F_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	})
}

func tryLockFile(file *os.File) error {
	err := unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
	return errctx.Wrap("try repository record lock", err)
}

func lockBusy(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

func unlockFile(file *os.File) error {
	err := unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK, Whence: 0, Start: 0, Len: 0})
	return errctx.Wrap("release repository record lock", err)
}
