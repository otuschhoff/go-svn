//go:build !gosvn_no_modernc && !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"syscall"

	"modernc.org/sqlite/vfs"
)

const repCacheOpenExtraFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

type repCachePosixLocker struct {
	v *repCacheRootVFS
	d *repCacheHostDB
}

func newPlatformRepCacheLocker(v *repCacheRootVFS, d *repCacheHostDB) *repCachePosixLocker {
	return &repCachePosixLocker{v: v, d: d}
}

func (l *repCachePosixLocker) set(typ int16, start, n int64) error {
	fd := l.d.f.Fd()
	defer runtime.KeepAlive(l.d.f)
	lk := syscall.Flock_t{Type: typ, Whence: io.SeekStart, Start: start, Len: n}
	err := waitLock(func() error { return syscall.FcntlFlock(fd, syscall.F_SETLK, &lk) })
	if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
		return vfs.ErrBusy
	}
	if err != nil {
		return fmt.Errorf("fcntl rep-cache lock: %w", err)
	}
	return nil
}

func (l *repCachePosixLocker) Lock(level vfs.LockLevel) error {
	switch level {
	case vfs.LockNone:
		return nil
	case vfs.LockShared:
		if err := l.set(syscall.F_RDLCK, sqlitePendingByte, 1); err != nil {
			return err
		}
		err := l.set(syscall.F_RDLCK, sqliteSharedFirstByte, sqliteSharedSize)
		if uerr := l.set(syscall.F_UNLCK, sqlitePendingByte, 1); uerr != nil {
			return fmt.Errorf("release pending byte: %w", uerr)
		}
		return err
	case vfs.LockReserved:
		return l.set(syscall.F_WRLCK, sqliteReservedByte, 1)
	case vfs.LockPending:
		return l.set(syscall.F_WRLCK, sqlitePendingByte, 1)
	case vfs.LockExclusive:
		return l.set(syscall.F_WRLCK, sqliteSharedFirstByte, sqliteSharedSize)
	default:
		return fmt.Errorf("unsupported SQLite lock level %d", level)
	}
}

func (l *repCachePosixLocker) Unlock(level vfs.LockLevel) error {
	if level == vfs.LockNone {
		return l.set(syscall.F_UNLCK, 0, 0)
	}
	if err := l.set(syscall.F_RDLCK, sqliteSharedFirstByte, sqliteSharedSize); err != nil {
		return err
	}
	return l.set(syscall.F_UNLCK, sqlitePendingByte, 2)
}

func (l *repCachePosixLocker) CheckReserved() (bool, error) {
	fd := l.d.f.Fd()
	defer runtime.KeepAlive(l.d.f)
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart, Start: sqliteReservedByte, Len: 1}
	if err := waitLock(func() error { return syscall.FcntlFlock(fd, syscall.F_GETLK, &lk) }); err != nil {
		return false, fmt.Errorf("query reserved lock: %w", err)
	}
	return lk.Type != syscall.F_UNLCK, nil
}

func (l *repCachePosixLocker) Close() error {
	err := l.set(syscall.F_UNLCK, 0, 0)
	l.v.mu.Lock()
	l.d.locker = false
	l.v.mu.Unlock()
	return errors.Join(err, l.v.releaseMainDB(l.d))
}
