//go:build linux

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

//nolint:gochecknoglobals // overridable in tests to verify procfs-less chroot fallback
var procSelfFDPrefix = "/proc/self/fd/"

func isProcFSUnavailable(rErr error) bool {
	if errors.Is(rErr, os.ErrNotExist) || errors.Is(rErr, unix.ENOTDIR) || errors.Is(rErr, unix.ENOSYS) {
		return true
	}
	if errors.Is(rErr, os.ErrPermission) {
		var st unix.Stat_t
		return unix.Stat(strings.TrimSuffix(procSelfFDPrefix, "/"), &st) != nil
	}
	return false
}

// openPinnedLeafReadOnly pins base inside parentFD using an O_PATH|O_NOFOLLOW
// descriptor (whose close never triggers locks_remove_posix in Linux filp_close),
// validates its regular-file type and inode identity, and then reopens that
// exact verified inode read-only through /proc/self/fd/<N>. If procfs is not
// mounted (e.g. a minimal chroot), it returns errProcFSUnavailable so the
// caller falls back to quarantine-slot-protected openPinnedLeafDirectUnix.
func openPinnedLeafReadOnly(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	allowSingleLinkReplace bool,
	verifyAfterPin func() bool,
) (*os.File, os.FileInfo, error) {
	if !validSingleSegmentName(base) {
		_ = unix.Close(parentFD)
		return nil, nil, errNotRegularMetadataFile
	}
	pathFD, err := waitOpenEINTR(func() (int, error) {
		return unix.Openat(parentFD, base, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	})
	_ = unix.Close(parentFD)
	if err != nil {
		if isNoFollowRejectErr(err) {
			return nil, nil, errNotRegularMetadataFile
		}
		return nil, nil, fmt.Errorf("openat %s: %w", base, err)
	}
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(pathFD, &postSt) }); fErr != nil {
		_ = unix.Close(pathFD)
		return nil, nil, fmt.Errorf("fstat %s: %w", base, fErr)
	}
	if !validPinnedStat(&postSt, preSt, reserved, allowSingleLinkReplace) {
		_ = unix.Close(pathFD)
		return nil, nil, errNotRegularMetadataFile
	}
	if verifyAfterPin != nil && !verifyAfterPin() {
		_ = unix.Close(pathFD)
		return nil, nil, errDBRootSwitched
	}
	procPath := procSelfFDPrefix + strconv.Itoa(pathFD)
	readFD, rErr := waitOpenEINTR(func() (int, error) {
		return unix.Open(procPath, os.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	})
	_ = unix.Close(pathFD)
	if rErr != nil {
		if isProcFSUnavailable(rErr) {
			return nil, nil, errProcFSUnavailable
		}
		return nil, nil, fmt.Errorf("reopen verified %s: %w", base, rErr)
	}
	f := os.NewFile(uintptr(readFD), displayName)
	info, sErr := statRegularMetadataHandle(f)
	if sErr != nil {
		return nil, nil, sErr
	}
	return f, info, nil
}
