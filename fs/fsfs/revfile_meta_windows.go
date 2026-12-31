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

func shouldRetryConfinedOpen(openErr error, retries int) bool {
	if retries >= winMetadataOpenRetries {
		return false
	}
	return errors.Is(openErr, windows.ERROR_ACCESS_DENIED) || errors.Is(openErr, windows.ERROR_SHARING_VIOLATION)
}

func checkPlatformMetadataOpenError(cleanName string, openErr error, retries int) (bool, error) {
	if errors.Is(openErr, os.ErrNotExist) {
		return false, openErr
	}
	if isWindowsDirectoryEntry(cleanName) {
		return false, errNotRegularMetadataFile
	}
	if !shouldRetryConfinedOpen(openErr, retries) {
		return false, openErr
	}
	return true, nil
}
