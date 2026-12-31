//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func checkPlatformMetadataOpenError(cleanName string, openErr error, _ int) (bool, error) {
	if errors.Is(openErr, os.ErrNotExist) {
		return false, openErr
	}
	if !strings.Contains(cleanName, "..") {
		var st unix.Stat_t
		if unix.Stat(cleanName, &st) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
			return false, errNotRegularMetadataFile
		}
		return false, openErr
	}
	dirRoot, rErr := os.OpenRoot(filepath.Dir(cleanName))
	if rErr != nil {
		return false, openErr
	}
	st, stErr := dirRoot.Stat(filepath.Base(cleanName))
	_ = dirRoot.Close()
	if stErr == nil && !st.Mode().IsRegular() {
		return false, errNotRegularMetadataFile
	}
	return false, openErr
}
