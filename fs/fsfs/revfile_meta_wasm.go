//go:build js || wasip1

package fsfs

func checkPlatformMetadataOpenError(_ string, openErr error, _ int) (bool, error) {
	return false, openErr
}
