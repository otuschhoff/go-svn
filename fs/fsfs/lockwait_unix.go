//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

func waitLock(lock func() error) error {
	for {
		if err := lock(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func physicalLockIdentity(name string) (string, error) {
	var st unix.Stat_t
	if err := waitLock(func() error { return unix.Stat(name, &st) }); err != nil {
		return "", err
	}
	var buf [48]byte
	return string(fmt.Appendf(buf[:0], "ino:%d:%d", st.Dev, st.Ino)), nil
}

func lstatRegularLockIdentity(name string) (os.FileInfo, string, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller inspects os.ErrNotExist / wraps
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, "", svn.NewError(svn.ErrFSCorrupt, "repository lock file "+filepath.Base(name)+" is not a regular file")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, "", errors.New("missing unix stat_t on lock file")
	}
	var buf [48]byte
	return info, string(fmt.Appendf(buf[:0], "ino:%d:%d", st.Dev, st.Ino)), nil
}

func openatNoFollowEINTR(dirFD int, name string, extraFlags int) (int, error) {
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK | extraFlags
	for {
		fd, err := unix.Openat(dirFD, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return -1, fmt.Errorf("openat %s: %w", name, err)
			}
			return fd, nil
		}
	}
}

func openNoFollowSubdir(rootFD int, relDir, corruptMsg string) (int, func(), error) {
	cleanDir := filepath.ToSlash(filepath.Clean(relDir))
	if cleanDir == "." || cleanDir == "" {
		return rootFD, func() {}, nil
	}
	curFD := rootFD
	ownCur := false
	for seg := range strings.SplitSeq(cleanDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if ownCur {
				_ = unix.Close(curFD)
			}
			return -1, nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		nextFD, err := openatNoFollowEINTR(curFD, seg, unix.O_DIRECTORY)
		if ownCur {
			_ = unix.Close(curFD)
		}
		if err != nil {
			return -1, nil, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
		}
		curFD = nextFD
		ownCur = true
	}
	if !ownCur {
		return rootFD, func() {}, nil
	}
	return curFD, func() { _ = unix.Close(curFD) }, nil
}

func openReadOnlyPinNoFollow(root *os.Root, tmpRel string, tmpInfo os.FileInfo, corruptMsg string) (*os.File, error) {
	if err := verifyStagedEntryInRoot(root, tmpRel, tmpInfo, corruptMsg); err != nil {
		return nil, err
	}
	rootDirFile, err := root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open staged lock root: %w", err)
	}
	defer func() { _ = rootDirFile.Close() }()
	curFD, closeCur, err := openNoFollowSubdir(int(rootDirFile.Fd()), filepath.Dir(tmpRel), corruptMsg)
	if err != nil {
		runtime.KeepAlive(rootDirFile)
		return nil, err
	}
	defer closeCur()
	base := filepath.Base(tmpRel)
	fd, err := openatNoFollowEINTR(curFD, base, 0)
	runtime.KeepAlive(rootDirFile)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
	}
	pin := os.NewFile(uintptr(fd), base)
	pinInfo, statErr := statRegularMetadataHandle(pin)
	if statErr != nil {
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	if !os.SameFile(tmpInfo, pinInfo) {
		_ = pin.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return pin, nil
}

func statDirHandleIdentity(_ string, dbRoot *os.Root) (os.FileInfo, string, error) {
	dirInfo, err := dbRoot.Stat(".")
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller wraps stat error
	}
	st, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, "", errors.New("missing unix stat_t on rep-cache directory")
	}
	var buf [48]byte
	return dirInfo, string(fmt.Appendf(buf[:0], "ino:%d:%d", st.Dev, st.Ino)), nil
}
