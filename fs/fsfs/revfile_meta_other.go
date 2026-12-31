//go:build !windows

package fsfs

func checkWindowsMetadataRetry(_ string, openErr error, _ int) (bool, error) {
	return false, openErr
}
