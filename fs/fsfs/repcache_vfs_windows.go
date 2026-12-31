//go:build !gosvn_no_modernc && windows

package fsfs

import (
	"errors"
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
	"modernc.org/sqlite/vfs"
)

const repCacheOpenExtraFlags = 0

type repCacheWinLocker struct {
	v         *repCacheRootVFS
	d         *repCacheHostDB
	shared    bool
	reserved  bool
	pending   bool
	exclusive bool
}

func newPlatformRepCacheLocker(v *repCacheRootVFS, d *repCacheHostDB) *repCacheWinLocker {
	return &repCacheWinLocker{v: v, d: d}
}

func (l *repCacheWinLocker) lockRange(exclusive bool, offset, length uint32) error {
	h := windows.Handle(l.d.f.Fd())
	defer runtime.KeepAlive(l.d.f)
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ov := windows.Overlapped{Offset: offset}
	err := windows.LockFileEx(h, flags, 0, length, 0, &ov)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return vfs.ErrBusy
	}
	if err != nil {
		return fmt.Errorf("LockFileEx rep-cache: %w", err)
	}
	return nil
}

func (l *repCacheWinLocker) unlockRange(offset, length uint32) error {
	h := windows.Handle(l.d.f.Fd())
	defer runtime.KeepAlive(l.d.f)
	ov := windows.Overlapped{Offset: offset}
	if err := windows.UnlockFileEx(h, 0, length, 0, &ov); err != nil {
		return fmt.Errorf("UnlockFileEx rep-cache: %w", err)
	}
	return nil
}

func (l *repCacheWinLocker) Lock(level vfs.LockLevel) error {
	switch level {
	case vfs.LockNone:
		return nil
	case vfs.LockShared:
		if err := l.lockRange(false, sqlitePendingByte, 1); err != nil {
			return err
		}
		err := l.lockRange(false, sqliteSharedFirstByte, sqliteSharedSize)
		if uerr := l.unlockRange(sqlitePendingByte, 1); uerr != nil {
			return uerr
		}
		if err == nil {
			l.shared = true
		}
		return err
	case vfs.LockReserved:
		if err := l.lockRange(true, sqliteReservedByte, 1); err != nil {
			return err
		}
		l.reserved = true
		return nil
	case vfs.LockPending:
		if err := l.lockRange(true, sqlitePendingByte, 1); err != nil {
			return err
		}
		l.pending = true
		return nil
	case vfs.LockExclusive:
		return l.upgradeExclusive()
	default:
		return fmt.Errorf("unsupported SQLite lock level %d", level)
	}
}

func (l *repCacheWinLocker) upgradeExclusive() error {
	tookTempPending := false
	if !l.pending {
		if err := l.lockRange(true, sqlitePendingByte, 1); err != nil {
			return err
		}
		tookTempPending = true
	}
	if l.shared {
		if err := l.unlockRange(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			if tookTempPending {
				_ = l.unlockRange(sqlitePendingByte, 1)
			}
			return err
		}
		l.shared = false
	}
	if err := l.lockRange(true, sqliteSharedFirstByte, sqliteSharedSize); err != nil {
		if rErr := l.lockRange(false, sqliteSharedFirstByte, sqliteSharedSize); rErr == nil {
			l.shared = true
		}
		if tookTempPending {
			_ = l.unlockRange(sqlitePendingByte, 1)
		}
		return err
	}
	if tookTempPending {
		l.pending = true
	}
	l.exclusive = true
	return nil
}

func (l *repCacheWinLocker) Unlock(level vfs.LockLevel) error {
	if level == vfs.LockNone {
		return l.unlockAll()
	}
	if l.exclusive {
		if err := l.unlockRange(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			return err
		}
		l.exclusive = false
		if err := l.lockRange(false, sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			return err
		}
		l.shared = true
	}
	if l.pending {
		if err := l.unlockRange(sqlitePendingByte, 1); err != nil {
			return err
		}
		l.pending = false
	}
	if l.reserved {
		if err := l.unlockRange(sqliteReservedByte, 1); err != nil {
			return err
		}
		l.reserved = false
	}
	return nil
}

func (l *repCacheWinLocker) unlockAll() error {
	var firstErr error
	if l.exclusive {
		if err := l.unlockRange(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.exclusive = false
		}
	}
	if l.shared {
		if err := l.unlockRange(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.shared = false
		}
	}
	if l.pending {
		if err := l.unlockRange(sqlitePendingByte, 1); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.pending = false
		}
	}
	if l.reserved {
		if err := l.unlockRange(sqliteReservedByte, 1); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.reserved = false
		}
	}
	return firstErr
}

func (l *repCacheWinLocker) CheckReserved() (bool, error) {
	if l.reserved {
		return false, nil
	}
	err := l.lockRange(true, sqliteReservedByte, 1)
	if errors.Is(err, vfs.ErrBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, l.unlockRange(sqliteReservedByte, 1)
}

func (l *repCacheWinLocker) Close() error {
	err := l.unlockAll()
	l.v.mu.Lock()
	l.d.locker = false
	l.v.mu.Unlock()
	return errors.Join(err, l.v.releaseMainDB(l.d))
}
