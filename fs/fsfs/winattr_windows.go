//go:build windows

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"

	"github.com/otuschhoff/go-svn/svn"
)

//nolint:gochecknoglobals // Win32 kernel32.dll lazy proc binding matching x/sys/windows conventions.
var procReOpenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// setWindowsReadOnlyInRoot sets or clears FILE_ATTRIBUTE_READONLY on rel inside
// dbRoot strictly through a rooted Windows file handle verified against
// expectedInfo via os.SameFile, preventing TOCTOU attribute changes if rel is
// swapped for an in-root symlink after Lstat.
func setWindowsReadOnlyInRoot(dbRoot *os.Root, rel string, expectedInfo os.FileInfo, readOnly bool) (bool, error) {
	curInfo, err := dbRoot.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", rel, err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, curInfo) {
		return false, svn.NewError(svn.ErrFSCorrupt, rel+" changed before replacement")
	}
	f, err := dbRoot.OpenFile(rel, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s for attribute update: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat open %s: %w", rel, err)
	}
	if !fInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, fInfo) {
		return false, svn.NewError(svn.ErrFSCorrupt, rel+" changed before replacement")
	}
	return updateReadOnlyOnOpenFile(f, rel, readOnly)
}

func updateReadOnlyOnOpenFile(f *os.File, rel string, readOnly bool) (bool, error) {
	r0, _, callErr := procReOpenFile.Call(
		f.Fd(),
		uintptr(windows.FILE_WRITE_ATTRIBUTES),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
		uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS),
	)
	runtime.KeepAlive(f)
	wh := windows.Handle(r0)
	if wh == windows.InvalidHandle {
		return false, fmt.Errorf("reopen %s for attribute update: %w", rel, callErr)
	}
	wf := os.NewFile(uintptr(wh), rel)
	if wf == nil {
		_ = windows.CloseHandle(wh)
		return false, fmt.Errorf("wrap reopened handle for %s", rel)
	}
	mode := os.FileMode(0o666)
	if readOnly {
		mode = 0o444
	}
	chmodErr := wf.Chmod(mode)
	closeErr := wf.Close()
	if chmodErr != nil {
		return false, fmt.Errorf("set attributes for %s: %w", rel, chmodErr)
	}
	if closeErr != nil {
		return false, fmt.Errorf("close attribute handle for %s: %w", rel, closeErr)
	}
	return true, nil
}
