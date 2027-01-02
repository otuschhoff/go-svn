//go:build !windows && !js && !wasip1 && !linux

package fsfs

import (
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

const maxParkedRacedAliasFDs = 16

//nolint:gochecknoglobals // bounded quarantine preventing close(2) on a TOCTOU-swapped hard-link alias from dropping POSIX F_SETLK on XNU/BSD
var (
	parkedAliasMu  sync.Mutex
	parkedAliasFDs []int
)

func parkRacedAliasFD(fd int) {
	parkedAliasMu.Lock()
	defer parkedAliasMu.Unlock()
	if len(parkedAliasFDs) < maxParkedRacedAliasFDs {
		parkedAliasFDs = append(parkedAliasFDs, fd)
		return
	}
	_ = unix.Close(fd)
}

func openPinnedLeafReadOnly(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	allowSingleLinkReplace bool,
) (*os.File, os.FileInfo, error) {
	fd, err := openatNoFollowModeEINTR(parentFD, base, os.O_RDONLY)
	_ = unix.Close(parentFD)
	if err != nil {
		return nil, nil, err
	}
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(fd, &postSt) }); fErr != nil || !validPinnedStat(&postSt, preSt, reserved, allowSingleLinkReplace) {
		parkRacedAliasFD(fd)
		return nil, nil, errNotRegularMetadataFile
	}
	f := os.NewFile(uintptr(fd), displayName)
	info, sErr := statRegularMetadataHandle(f)
	if sErr != nil {
		return nil, nil, sErr
	}
	return f, info, nil
}
