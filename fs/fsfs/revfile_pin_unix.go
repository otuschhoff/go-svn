//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"os"

	"golang.org/x/sys/unix"
)

func openPinnedLeafReadOnly(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	rejected *reservedInodeSet,
	retryOnReplace bool,
	verifyAfterPin func(*unix.Stat_t) error,
	hasSlot *bool,
) (*os.File, os.FileInfo, error) {
	return openPinnedLeafDirectUnix(parentFD, base, displayName, preSt, reserved, rejected, retryOnReplace, verifyAfterPin, hasSlot)
}
