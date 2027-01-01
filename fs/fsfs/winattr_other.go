//go:build !windows

package fsfs

import "os"

func setWindowsReadOnlyInRoot(*os.Root, string, os.FileInfo, bool) (bool, error) {
	return false, nil
}
