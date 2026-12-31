//go:build !gosvn_no_modernc && windows

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	l.lockFn = func(exclusive bool, offset, length uint32) error {
		return lockWinFileRange(l.d.f, exclusive, offset, length)
	}
	l.unlockFn = func(offset, length uint32) error {
		return unlockWinFileRange(l.d.f, offset, length)
	}
	l.openProbeFn = l.openReservedProbe
	return l
}

func (l *repCacheWinLocker) openReservedProbe() (sqliteRangeProbe, error) {
	f, err := l.v.openInRepCacheRoot(filepath.Dir(l.d.name), filepath.Base(l.d.name), os.O_RDONLY)
	if err != nil {
		return sqliteRangeProbe{}, err
	}
	return sqliteRangeProbe{
		lockFn: func(exclusive bool, offset, length uint32) error {
			return lockWinFileRange(f, exclusive, offset, length)
		},
		unlockFn: func(offset, length uint32) error {
			return unlockWinFileRange(f, offset, length)
		},
		closeFn: f.Close,
	}, nil
}

func lockWinFileRange(f *os.File, exclusive bool, offset, length uint32) error {
	h := windows.Handle(f.Fd())
	defer runtime.KeepAlive(f)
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

func unlockWinFileRange(f *os.File, offset, length uint32) error {
	h := windows.Handle(f.Fd())
	defer runtime.KeepAlive(f)
	ov := windows.Overlapped{Offset: offset}
	if err := windows.UnlockFileEx(h, 0, length, 0, &ov); err != nil {
		return fmt.Errorf("UnlockFileEx rep-cache: %w", err)
	}
	return nil
}

func (l *repCacheWinLocker) Close() error {
	return l.v.finishLockerClose(l.d, l.unlockAll())
}

func syncRepCacheRootDir(*os.Root) error { return nil }
