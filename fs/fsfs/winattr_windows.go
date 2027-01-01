//go:build windows

package fsfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"

	"github.com/otuschhoff/go-svn/svn"
)

const winFileBasicInfoSize = 40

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
	defer func() { _ = windows.CloseHandle(wh) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(wh, &info); err != nil {
		return false, fmt.Errorf("query attributes for %s: %w", rel, err)
	}
	attrs := info.FileAttributes
	if readOnly {
		attrs |= windows.FILE_ATTRIBUTE_READONLY
	} else {
		attrs &^= windows.FILE_ATTRIBUTE_READONLY
		if attrs == 0 {
			attrs = windows.FILE_ATTRIBUTE_NORMAL
		}
	}
	if attrs == info.FileAttributes {
		return false, nil
	}
	var fbi [winFileBasicInfoSize]byte
	binary.LittleEndian.PutUint32(fbi[32:36], attrs)
	if err := windows.SetFileInformationByHandle(wh, windows.FileBasicInfo, &fbi[0], uint32(len(fbi))); err != nil {
		return false, fmt.Errorf("set attributes for %s: %w", rel, err)
	}
	return true, nil
}
