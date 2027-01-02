package fsfs

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"

	"golang.org/x/sys/unix"
)

type linuxLockID struct {
	dev uint64
	ino uint64
}

//nolint:gochecknoglobals // tracks active go-svn lock inodes so pre-open/post-open checks reject renamed lock files
var (
	linuxLockMu      sync.Mutex
	activeLinuxLocks map[linuxLockID]int
)

func statLinuxLockID(file *os.File) (linuxLockID, bool) {
	if file == nil {
		return linuxLockID{}, false
	}
	var st unix.Stat_t
	err := waitLock(func() error { return unix.Fstat(int(file.Fd()), &st) })
	runtime.KeepAlive(file)
	if err != nil {
		return linuxLockID{}, false
	}
	return linuxLockID{dev: statU64(st.Dev), ino: statU64(st.Ino)}, true
}

func trackLinuxLock(id linuxLockID, hasID bool, delta int) {
	if !hasID {
		return
	}
	linuxLockMu.Lock()
	if delta > 0 {
		if activeLinuxLocks == nil {
			activeLinuxLocks = make(map[linuxLockID]int, 8)
		}
		activeLinuxLocks[id] += delta
	} else if n := activeLinuxLocks[id] + delta; n > 0 {
		activeLinuxLocks[id] = n
	} else {
		delete(activeLinuxLocks, id)
	}
	linuxLockMu.Unlock()
}

func isProcessLockedStatUnix(st *unix.Stat_t) bool {
	if st == nil {
		return false
	}
	id := linuxLockID{dev: statU64(st.Dev), ino: statU64(st.Ino)}
	linuxLockMu.Lock()
	locked := activeLinuxLocks[id] > 0
	linuxLockMu.Unlock()
	return locked
}

// closeReaderPreservingProcessLocks closes f directly on Linux because go-svn
// uses F_OFD_SETLK + flock, both bound to the open file description rather than
// (PID, inode).
func closeReaderPreservingProcessLocks(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

// APR builds use either flock or fcntl (libsvn_subr/io.c: apr_file_lock).
// Linux keeps them independent. Cover both, using an open-file-description
// record lock so closing another descriptor cannot drop it.
func lockFile(file *os.File) error {
	id, hasID := statLinuxLockID(file)
	trackLinuxLock(id, hasID, 1)
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	if err := waitLock(func() error { return unix.Flock(int(fd), unix.LOCK_EX) }); err != nil {
		trackLinuxLock(id, hasID, -1)
		return err
	}
	if err := waitLock(func() error {
		return unix.FcntlFlock(fd, unix.F_OFD_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	}); err != nil {
		_ = unix.Flock(int(fd), unix.LOCK_UN)
		trackLinuxLock(id, hasID, -1)
		return err
	}
	return nil
}

func tryLockFile(file *os.File) error {
	id, hasID := statLinuxLockID(file)
	trackLinuxLock(id, hasID, 1)
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	if err := unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		trackLinuxLock(id, hasID, -1)
		return fmt.Errorf("try flock %s: %w", file.Name(), err)
	}
	if err := unix.FcntlFlock(fd, unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		_ = unix.Flock(int(fd), unix.LOCK_UN)
		trackLinuxLock(id, hasID, -1)
		return fmt.Errorf("try record lock on %s: %w", file.Name(), err)
	}
	return nil
}

func lockBusy(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

func unlockFile(file *os.File) error {
	id, hasID := statLinuxLockID(file)
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	// Both locks are also released by the deferred Close on any error.
	fErr := unix.FcntlFlock(fd, unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
	flErr := unix.Flock(int(fd), unix.LOCK_UN)
	trackLinuxLock(id, hasID, -1)
	if fErr != nil {
		return fmt.Errorf("release record lock on %s: %w", file.Name(), fErr)
	}
	if flErr != nil {
		return fmt.Errorf("release flock on %s: %w", file.Name(), flErr)
	}
	return nil
}
