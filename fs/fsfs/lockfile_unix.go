//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"

	"golang.org/x/sys/unix"
)

type unixLockID struct {
	dev uint64
	ino uint64
}

//nolint:gochecknoglobals // coordinates go-svn's own process-wide POSIX F_SETLK locks with reader close(2)
var (
	unixLockMu           sync.Mutex
	activeUnixLocks      map[unixLockID]int
	deferredReaderCloses map[unixLockID][]*os.File
)

func statUnixLockID(file *os.File) (unixLockID, bool) {
	if file == nil {
		return unixLockID{}, false
	}
	var st unix.Stat_t
	err := waitLock(func() error { return unix.Fstat(int(file.Fd()), &st) })
	runtime.KeepAlive(file)
	if err != nil {
		return unixLockID{}, false
	}
	return unixLockID{dev: statU64(st.Dev), ino: statU64(st.Ino)}, true
}

func addActiveUnixLockLocked(id unixLockID) {
	if activeUnixLocks == nil {
		activeUnixLocks = make(map[unixLockID]int, 8)
	}
	activeUnixLocks[id]++
}

func releaseActiveUnixLockLocked(id unixLockID) []*os.File {
	n := activeUnixLocks[id] - 1
	if n > 0 {
		activeUnixLocks[id] = n
		return nil
	}
	delete(activeUnixLocks, id)
	toClose := deferredReaderCloses[id]
	delete(deferredReaderCloses, id)
	return toClose
}

func isProcessLockedStatUnix(st *unix.Stat_t) bool {
	if st == nil {
		return false
	}
	id := unixLockID{dev: statU64(st.Dev), ino: statU64(st.Ino)}
	unixLockMu.Lock()
	locked := activeUnixLocks[id] > 0
	unixLockMu.Unlock()
	return locked
}

// closeReaderPreservingProcessLocks serializes f.Close() against go-svn's own
// in-process POSIX F_SETLK lock table, deferring close(2) until unlockFile when
// another goroutine in this process holds a go-svn lock on the same inode.
// Uncoordinated foreign raw fcntl(F_SETLK) callers in the same OS process are
// outside the POSIX boundary (see DESIGN.md §6.3).
func closeReaderPreservingProcessLocks(f *os.File) error {
	if f == nil {
		return nil
	}
	id, ok := statUnixLockID(f)
	if !ok {
		return f.Close() //nolint:wrapcheck // caller wraps if needed
	}
	unixLockMu.Lock()
	if activeUnixLocks[id] > 0 {
		if deferredReaderCloses == nil {
			deferredReaderCloses = make(map[unixLockID][]*os.File, 4)
		}
		deferredReaderCloses[id] = append(deferredReaderCloses[id], f)
		unixLockMu.Unlock()
		return nil
	}
	err := f.Close()
	unixLockMu.Unlock()
	return err //nolint:wrapcheck // caller wraps if needed
}

func drainDeferredReaderCloses(toClose []*os.File) {
	for _, r := range toClose {
		_ = closeReaderPreservingProcessLocks(r)
	}
}

// On macOS, Apache svnmucc blocks on either fcntl or flock; unlike Linux,
// fcntl alone suffices to serialize with APR there.
func lockFile(file *os.File) error {
	id, hasID := statUnixLockID(file)
	if hasID {
		unixLockMu.Lock()
		addActiveUnixLockLocked(id)
		unixLockMu.Unlock()
	}
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	err := waitLock(func() error {
		return unix.FcntlFlock(fd, unix.F_SETLKW, &unix.Flock_t{Type: unix.F_WRLCK})
	})
	if err != nil && hasID {
		unixLockMu.Lock()
		toClose := releaseActiveUnixLockLocked(id)
		unixLockMu.Unlock()
		drainDeferredReaderCloses(toClose)
	}
	return err
}

func tryLockFile(file *os.File) error {
	id, hasID := statUnixLockID(file)
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	unixLockMu.Lock()
	if hasID {
		addActiveUnixLockLocked(id)
	}
	err := unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
	var toClose []*os.File
	if err != nil && hasID {
		toClose = releaseActiveUnixLockLocked(id)
	}
	unixLockMu.Unlock()
	drainDeferredReaderCloses(toClose)
	if err != nil {
		return fmt.Errorf("try record lock on %s: %w", file.Name(), err)
	}
	return nil
}

func lockBusy(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)
}

func unlockFile(file *os.File) error {
	id, hasID := statUnixLockID(file)
	fd := file.Fd()
	defer runtime.KeepAlive(file)
	unixLockMu.Lock()
	err := unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK, Whence: 0, Start: 0, Len: 0})
	var toClose []*os.File
	if hasID {
		toClose = releaseActiveUnixLockLocked(id)
	}
	unixLockMu.Unlock()
	drainDeferredReaderCloses(toClose)
	if err != nil {
		return fmt.Errorf("release record lock on %s: %w", file.Name(), err)
	}
	return nil
}
