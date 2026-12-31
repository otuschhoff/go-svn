//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func shouldRetryConfinedOpen(_ error, _ int) bool { return false }

func checkPlatformMetadataOpenError(cleanName string, openErr error, _ int) (bool, error) {
	if errors.Is(openErr, os.ErrNotExist) {
		return false, openErr
	}
	target := cleanName
	if strings.Contains(target, "..") {
		resolved, evalErr := filepath.EvalSymlinks(target)
		if evalErr != nil {
			return false, openErr
		}
		target = resolved
	}
	if !strings.Contains(target, "..") {
		var st unix.Stat_t
		if unix.Stat(target, &st) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
			return false, errNotRegularMetadataFile
		}
		return false, openErr
	}
	dirRoot, rErr := os.OpenRoot(filepath.Dir(target))
	if rErr != nil {
		return false, openErr
	}
	st, stErr := dirRoot.Stat(filepath.Base(target))
	_ = dirRoot.Close()
	if stErr == nil && !st.Mode().IsRegular() {
		return false, errNotRegularMetadataFile
	}
	return false, openErr
}
