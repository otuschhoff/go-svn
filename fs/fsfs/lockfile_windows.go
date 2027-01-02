//go:build windows

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"golang.org/x/sys/windows"

	"github.com/otuschhoff/go-svn/svn"
)

func lockFile(file *os.File) error {
	handle := windows.Handle(file.Fd())
	defer runtime.KeepAlive(file)
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped); err != nil {
		return fmt.Errorf("lock %s: %w", file.Name(), err)
	}
	return nil
}

func tryLockFile(file *os.File) error {
	handle := windows.Handle(file.Fd())
	defer runtime.KeepAlive(file)
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped); err != nil {
		return fmt.Errorf("try locking %s: %w", file.Name(), err)
	}
	return nil
}

func lockBusy(err error) bool { return errors.Is(err, windows.ERROR_LOCK_VIOLATION) }

func closeReaderPreservingProcessLocks(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

func unlockFile(file *os.File) error {
	handle := windows.Handle(file.Fd())
	defer runtime.KeepAlive(file)
	var overlapped windows.Overlapped
	if err := windows.UnlockFileEx(handle, 0, 1, 0, &overlapped); err != nil {
		return fmt.Errorf("unlock %s: %w", file.Name(), err)
	}
	return nil
}

func physicalLockIdentity(name string) (string, error) {
	pathp, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return "", fmt.Errorf("utf16 lock path: %w", err)
	}
	// DesiredAccess = 0 with FILE_FLAG_BACKUP_SEMANTICS queries file-index
	// metadata for both directories (<repo>\db) and lock files without
	// interfering with exclusive byte-range locks.
	h, err := windows.CreateFile(
		pathp,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err //nolint:wrapcheck // caller lockTargetKey checks errors.Is(err, os.ErrNotExist)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return "", fmt.Errorf("query lock file info: %w", err)
	}
	return formatWindowsFileIdentity(info), nil
}

func lstatRegularLockIdentity(name string) (os.FileInfo, string, error) {
	pathp, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, "", fmt.Errorf("utf16 lock path: %w", err)
	}
	h, err := windows.CreateFile(
		pathp,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller inspects os.ErrNotExist / wraps
	}
	f := os.NewFile(uintptr(h), name)
	defer func() { _ = f.Close() }()
	var bhfi windows.ByHandleFileInformation
	qErr := windows.GetFileInformationByHandle(h, &bhfi)
	fInfo, stErr := f.Stat()
	fgType, ftErr := windows.GetFileType(h)
	runtime.KeepAlive(f)
	if qErr != nil {
		return nil, "", fmt.Errorf("query lock file info: %w", qErr)
	}
	if stErr != nil {
		return nil, "", fmt.Errorf("stat lock file: %w", stErr)
	}
	const nonRegularAttrs = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_DEVICE
	if ftErr != nil || fgType != windows.FILE_TYPE_DISK || bhfi.FileAttributes&nonRegularAttrs != 0 || fInfo.Mode()&os.ModeSymlink != 0 || !fInfo.Mode().IsRegular() {
		return nil, "", svn.NewError(svn.ErrFSCorrupt, "repository lock file "+filepath.Base(name)+" is not a regular file")
	}
	return fInfo, formatWindowsFileIdentity(bhfi), nil
}

func statDirHandleIdentity(_ string, dbRoot *os.Root) (os.FileInfo, string, error) {
	dirFile, err := dbRoot.Open(".")
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller wraps open error
	}
	defer func() { _ = dirFile.Close() }()
	dirInfo, err := dirFile.Stat()
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller wraps stat error
	}
	var info windows.ByHandleFileInformation
	h := windows.Handle(dirFile.Fd())
	err = windows.GetFileInformationByHandle(h, &info)
	runtime.KeepAlive(dirFile)
	if err != nil {
		return nil, "", fmt.Errorf("query lock file info: %w", err)
	}
	return dirInfo, formatWindowsFileIdentity(info), nil
}

func formatWindowsFileIdentity(info windows.ByHandleFileInformation) string {
	var buf [64]byte
	out := append(buf[:0], "win:"...)
	out = strconv.AppendUint(out, uint64(info.VolumeSerialNumber), 10)
	out = append(out, ':')
	idx := (uint64(info.FileIndexHigh) << 32) | uint64(info.FileIndexLow)
	out = strconv.AppendUint(out, idx, 10)
	return string(out)
}

func openReadOnlyPinNoFollow(*os.Root, string, os.FileInfo, string) (*os.File, error) {
	return nil, nil //nolint:nilnil // Windows closes all handles before rename
}
