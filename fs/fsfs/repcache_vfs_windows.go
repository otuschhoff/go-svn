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
	sqliteRangeLockState
	v *repCacheRootVFS
	d *repCacheHostDB
}

func newPlatformRepCacheLocker(v *repCacheRootVFS, d *repCacheHostDB) *repCacheWinLocker {
	l := &repCacheWinLocker{v: v, d: d}
	l.lockFn = l.lockRange
	l.unlockFn = l.unlockRange
	return l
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

func (l *repCacheWinLocker) Close() error {
	return l.v.finishLockerClose(l.d, l.unlockAll())
}
