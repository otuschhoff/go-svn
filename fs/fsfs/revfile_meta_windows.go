//go:build windows

package fsfs

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func isWindowsDirectoryEntry(cleanName string) bool {
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(cleanName))
	if rootErr != nil {
		return false
	}
	st, stErr := dirRoot.Lstat(filepath.Base(cleanName))
	_ = dirRoot.Close()
	return stErr == nil && st.IsDir()
}

func checkPlatformMetadataOpenError(cleanName string, openErr error, retries int) (bool, error) {
	if errors.Is(openErr, os.ErrNotExist) {
		return false, openErr
	}
	if isWindowsDirectoryEntry(cleanName) {
		return false, errNotRegularMetadataFile
	}
	if retries >= winMetadataOpenRetries {
		return false, openErr
	}
	if !errors.Is(openErr, windows.ERROR_ACCESS_DENIED) && !errors.Is(openErr, windows.ERROR_SHARING_VIOLATION) {
		return false, openErr
	}
	return true, nil
}
