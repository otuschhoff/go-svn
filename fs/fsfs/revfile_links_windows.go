//go:build windows

package fsfs

import (
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/windows"
)

func fileHandleHasSingleHardLinkPlatform(f *os.File) bool {
	if f == nil {
		return false
	}
	var d windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &d)
	runtime.KeepAlive(f)
	return err == nil && d.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 && d.NumberOfLinks == 1
}

func pathHasSingleHardLinkPlatform(path string) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(
		p,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return false
	}
	var d windows.ByHandleFileInformation
	infoErr := windows.GetFileInformationByHandle(h, &d)
	_ = windows.CloseHandle(h)
	return infoErr == nil && d.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 && d.NumberOfLinks == 1
}

func rootEntryHasSingleHardLinkPlatform(root *os.Root, rel string, _ os.FileInfo) bool {
	if root == nil || rel == "" {
		return false
	}
	return pathHasSingleHardLinkPlatform(filepath.Join(root.Name(), rel))
}
