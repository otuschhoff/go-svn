//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func checkPlatformMetadataOpenError(cleanName string, openErr error, _ int) (bool, error) {
	if !errors.Is(openErr, os.ErrNotExist) {
		var st unix.Stat_t
		if unix.Stat(cleanName, &st) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
			return false, errNotRegularMetadataFile
		}
	}
	return false, openErr
}
