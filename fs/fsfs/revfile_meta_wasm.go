//go:build js || wasip1

package fsfs

func shouldRetryConfinedOpen(_ error, _ int) bool { return false }

func checkPlatformMetadataOpenError(_ string, openErr error, _ int) (bool, error) {
	return false, openErr
}
