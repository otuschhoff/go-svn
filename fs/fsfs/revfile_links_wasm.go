//go:build js || wasip1

package fsfs

import "os"

func fileHandleHasSingleHardLinkPlatform(_ *os.File) bool {
	return false
}

func pathHasSingleHardLinkPlatform(_ string) bool {
	return false
}

func rootEntryHasSingleHardLinkPlatform(_ *os.Root, _ string, _ os.FileInfo) bool {
	return false
}
