//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

// validLockSegment uses regexp.MustCompile intentionally: CodeQL recognizes
// Regexp.MatchString combined with "."/".." component rejection as a
// go/path-injection taint barrier before raw unix.Openat calls.
var validLockSegment = regexp.MustCompile(`^[^\x00-\x1f\x7f/\\]+$`)

func validSingleSegmentName(name string) bool {
	return name != "" && name != "." && name != ".." && validLockSegment.MatchString(name)
}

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

func isNoFollowRejectErr(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, syscall.EMLINK)
}

func openatNoFollowModeEINTR(dirFD int, name string, mode int) (int, error) {
	if !validSingleSegmentName(name) {
		return -1, svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	flags := mode | unix.O_NOFOLLOW | unix.O_CLOEXEC
	if mode&unix.O_DIRECTORY == 0 {
		flags |= unix.O_NONBLOCK
	}
	for {
		fd, err := unix.Openat(dirFD, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				if isNoFollowRejectErr(err) {
					return -1, svn.Wrap(svn.ErrFSCorrupt, "lock file is not a regular file", err)
				}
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
		nextFD, err := openatNoFollowModeEINTR(curFD, seg, openNoFollowDirMode)
		if ownCur {
			_ = unix.Close(curFD)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return -1, nil, err
			}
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

func openNoFollowInRoot(root *os.Root, relPath string, mode int) (*os.File, error) {
	const corruptMsg = "lock file is not a regular file"
	rootDirFile, err := root.OpenFile(".", openNoFollowDirMode, 0)
	if err != nil {
		return nil, fmt.Errorf("open lock root: %w", err)
	}
	defer func() { _ = rootDirFile.Close() }()
	curFD, closeCur, err := openNoFollowSubdir(int(rootDirFile.Fd()), filepath.Dir(relPath), corruptMsg)
	if err != nil {
		runtime.KeepAlive(rootDirFile)
		return nil, err
	}
	defer closeCur()
	base := filepath.Base(relPath)
	fd, err := openatNoFollowModeEINTR(curFD, base, mode)
	runtime.KeepAlive(rootDirFile)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), base)
	if _, statErr := statRegularMetadataHandle(f); statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		return nil, statErr
	}
	return f, nil
}

func lstatRegularPermNoFollowInRoot(root *os.Root, relPath, corruptMsg string) (os.FileMode, error) {
	rootDirFile, err := root.OpenFile(".", openNoFollowDirMode, 0)
	if err != nil {
		return 0, fmt.Errorf("open repository db root: %w", err)
	}
	defer func() { _ = rootDirFile.Close() }()
	curFD, closeCur, err := openNoFollowSubdir(int(rootDirFile.Fd()), filepath.Dir(relPath), corruptMsg)
	if err != nil {
		runtime.KeepAlive(rootDirFile)
		return 0, err
	}
	defer closeCur()
	base := filepath.Base(relPath)
	if base == "." || base == ".." || strings.Contains(base, "..") || !validLockSegment.MatchString(base) {
		runtime.KeepAlive(rootDirFile)
		return 0, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	var st unix.Stat_t
	err = waitLock(func() error { return unix.Fstatat(curFD, base, &st, unix.AT_SYMLINK_NOFOLLOW) })
	runtime.KeepAlive(rootDirFile)
	if err != nil {
		if isNoFollowRejectErr(err) {
			return 0, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
		}
		return 0, fmt.Errorf("stat %s: %w", relPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return os.FileMode(st.Mode) & 0o777, nil
}

func openReadOnlyPinNoFollow(root *os.Root, tmpRel string, tmpInfo os.FileInfo, corruptMsg string) (*os.File, error) {
	if err := verifyStagedEntryInRoot(root, tmpRel, tmpInfo, corruptMsg); err != nil {
		return nil, err
	}
	pin, err := openNoFollowInRoot(root, tmpRel, os.O_RDONLY)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
	}
	pinInfo, statErr := pin.Stat()
	if statErr != nil {
		_ = pin.Close()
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
