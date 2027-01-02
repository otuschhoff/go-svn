//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

const openRevFileFlags = os.O_RDONLY | unix.O_NONBLOCK

type unixFileID struct {
	dev uint64
	ino uint64
}

type reservedInodeSet struct {
	items [12]unixFileID
	count int
}

func (s *reservedInodeSet) add(dev, ino uint64) {
	if s.contains(dev, ino) || s.count >= len(s.items) {
		return
	}
	s.items[s.count] = unixFileID{dev: dev, ino: ino}
	s.count++
}

func (s *reservedInodeSet) contains(dev, ino uint64) bool {
	for i := range s.count {
		if s.items[i].dev == dev && s.items[i].ino == ino {
			return true
		}
	}
	return false
}

func waitOpenEINTR(fn func() (int, error)) (int, error) {
	for {
		fd, err := fn()
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func openDirSearchUnix(dirPath string) (int, error) {
	return waitOpenEINTR(func() (int, error) {
		return unix.Open(dirPath, openNoFollowDirMode|unix.O_CLOEXEC, 0)
	})
}

func fstatatNoFollowChecked(dirFD int, base string, st *unix.Stat_t) error {
	if base == "." || base == ".." || strings.Contains(base, "..") || !validLockSegment.MatchString(base) {
		return svn.NewError(svn.ErrFSCorrupt, "invalid repository segment")
	}
	return waitLock(func() error {
		return unix.Fstatat(dirFD, base, st, unix.AT_SYMLINK_NOFOLLOW)
	})
}

func recordReservedInDirFD(dbFD int, set *reservedInodeSet) error {
	for _, name := range [...]string{
		"write-lock",
		"txn-current-lock",
		"pack-lock",
		"rev-prop-atomicsMutex",
		"rep-cache.db",
		"rep-cache.db-journal",
		"rep-cache.db-wal",
		"rep-cache.db-shm",
	} {
		var st unix.Stat_t
		err := fstatatNoFollowChecked(dbFD, name, &st)
		if err == nil {
			set.add(uint64(st.Dev), uint64(st.Ino))
			continue
		}
		if errors.Is(err, os.ErrNotExist) || isNoFollowRejectErr(err) {
			continue
		}
		return fmt.Errorf("inspect %s: %w", name, err)
	}
	locksFD, lErr := openatNoFollowModeEINTR(dbFD, "locks", openNoFollowDirMode)
	if lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) || errors.Is(lErr, svn.ErrFSCorrupt) {
			return nil
		}
		return fmt.Errorf("open locks directory: %w", lErr)
	}
	var lkSt unix.Stat_t
	stErr := fstatatNoFollowChecked(locksFD, "write-lock", &lkSt)
	_ = unix.Close(locksFD)
	if stErr == nil {
		set.add(uint64(lkSt.Dev), uint64(lkSt.Ino))
		return nil
	}
	if errors.Is(stErr, os.ErrNotExist) || isNoFollowRejectErr(stErr) {
		return nil
	}
	return fmt.Errorf("inspect locks/write-lock: %w", stErr)
}

func collectReservedDBInodesLstatFallback(dbDir string) (reservedInodeSet, error) {
	var set reservedInodeSet
	for _, name := range [...]string{
		"write-lock",
		"txn-current-lock",
		"pack-lock",
		"rev-prop-atomicsMutex",
		"locks/write-lock",
		"rep-cache.db",
		"rep-cache.db-journal",
		"rep-cache.db-wal",
		"rep-cache.db-shm",
	} {
		var st unix.Stat_t
		p := filepath.Join(dbDir, name)
		err := waitLock(func() error { return unix.Lstat(p, &st) })
		if err == nil {
			set.add(uint64(st.Dev), uint64(st.Ino))
			continue
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			continue
		}
		return reservedInodeSet{}, fmt.Errorf("lstat %s: %w", name, err)
	}
	return set, nil
}

// collectReservedDBInodes gathers (dev, ino) pairs of lock and rep-cache files
// under dbDir using search-only directory descriptors (peak <= 2 FDs, 0 open
// FDs on return), propagating non-ENOENT errors (such as mode-0000 EACCES)
// before any readable open can occur.
func collectReservedDBInodes(dbDir string) (reservedInodeSet, error) {
	if dbDir == "" {
		return reservedInodeSet{}, nil
	}
	dbFD, err := openDirSearchUnix(dbDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return reservedInodeSet{}, nil
		}
		if !supportsSearchOnlyDirOpen && errors.Is(err, os.ErrPermission) {
			return collectReservedDBInodesLstatFallback(dbDir)
		}
		return reservedInodeSet{}, fmt.Errorf("open repository db for alias check: %w", err)
	}
	var set reservedInodeSet
	recErr := recordReservedInDirFD(dbFD, &set)
	_ = unix.Close(dbFD)
	if recErr != nil {
		return reservedInodeSet{}, recErr
	}
	return set, nil
}

// stepToNoFollowParentUnix opens startDir and steps through relDir using
// search-only O_NOFOLLOW directory descriptors while closing the previous
// descriptor at each step so peak simultaneous descriptor usage never exceeds 2.
func stepToNoFollowParentUnix(startDir, relDir, corruptMsg string) (int, error) {
	curFD, err := openDirSearchUnix(startDir)
	if err != nil {
		return -1, fmt.Errorf("open directory %s: %w", startDir, err)
	}
	cleanDir := filepath.ToSlash(filepath.Clean(relDir))
	if cleanDir == "." || cleanDir == "" {
		return curFD, nil
	}
	for seg := range strings.SplitSeq(cleanDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			_ = unix.Close(curFD)
			return -1, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		nextFD, stepErr := openatNoFollowModeEINTR(curFD, seg, openNoFollowDirMode)
		_ = unix.Close(curFD)
		if stepErr != nil {
			if errors.Is(stepErr, os.ErrNotExist) || errors.Is(stepErr, os.ErrPermission) || isTooManyOpenFiles(stepErr) {
				return -1, stepErr
			}
			return -1, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, stepErr)
		}
		curFD = nextFD
	}
	return curFD, nil
}

func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)
}

func validPinnedStat(postSt, preSt *unix.Stat_t, reserved *reservedInodeSet, allowSingleLinkReplace bool) bool {
	if postSt.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	if reserved.contains(uint64(postSt.Dev), uint64(postSt.Ino)) {
		return false
	}
	if uint64(postSt.Dev) == uint64(preSt.Dev) && uint64(postSt.Ino) == uint64(preSt.Ino) {
		return true
	}
	return allowSingleLinkReplace && uint64(postSt.Nlink) == 1
}

func revFileStillMatchesPlatform(dbDir, relKey string, entry *cachedRevFile) bool {
	if entry == nil || entry.info == nil {
		return false
	}
	entrySt, ok := entry.info.Sys().(*syscall.Stat_t)
	if !ok || entrySt == nil {
		return false
	}
	parentFD, err := stepToNoFollowParentUnix(dbDir, filepath.Dir(relKey), "revision file is not a regular file")
	if err != nil {
		return false
	}
	var st unix.Stat_t
	stErr := fstatatNoFollowChecked(parentFD, filepath.Base(relKey), &st)
	_ = unix.Close(parentFD)
	if stErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	return uint64(st.Dev) == uint64(entrySt.Dev) &&
		uint64(st.Ino) == uint64(entrySt.Ino) &&
		st.Size == entry.size &&
		time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)).Equal(entry.info.ModTime()) //nolint:unconvert // Sec/Nsec are int32 on some 32-bit Unix targets
}

func openPathNoFollowFallbackUnix(targetPath, displayName string, reserved *reservedInodeSet, allowSingleLinkReplace bool) (*os.File, os.FileInfo, error) {
	var preSt unix.Stat_t
	if err := waitLock(func() error { return unix.Lstat(targetPath, &preSt) }); err != nil {
		return nil, nil, err
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.contains(uint64(preSt.Dev), uint64(preSt.Ino)) {
		return nil, nil, errNotRegularMetadataFile
	}
	fd, err := waitOpenEINTR(func() (int, error) {
		return unix.Open(targetPath, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		if isNoFollowRejectErr(err) {
			return nil, nil, errNotRegularMetadataFile
		}
		return nil, nil, err
	}
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(fd, &postSt) }); fErr != nil || !validPinnedStat(&postSt, &preSt, reserved, allowSingleLinkReplace) {
		_ = unix.Close(fd)
		return nil, nil, errNotRegularMetadataFile
	}
	f := os.NewFile(uintptr(fd), displayName)
	info, sErr := statRegularMetadataHandle(f)
	if sErr != nil {
		return nil, nil, sErr
	}
	return f, info, nil
}

func verifyNoSymlinkAncestorsLstat(dbDir, relDir string) error {
	cur := dbDir
	var st unix.Stat_t
	if err := waitLock(func() error { return unix.Lstat(cur, &st) }); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errNotRegularMetadataFile
	}
	cleanDir := filepath.ToSlash(filepath.Clean(relDir))
	if cleanDir == "." || cleanDir == "" {
		return nil
	}
	for seg := range strings.SplitSeq(cleanDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if err := waitLock(func() error { return unix.Lstat(cur, &st) }); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return errNotRegularMetadataFile
		}
	}
	return nil
}

func openRevisionPlatformOnce(dbDir, relPath string, _ int) (*os.File, bool, error) {
	const corruptMsg = "revision file is not a regular file"
	reserved, resErr := collectReservedDBInodes(dbDir)
	if resErr != nil {
		return nil, false, resErr
	}
	fullPath := filepath.Join(dbDir, relPath)
	parentFD, err := stepToNoFollowParentUnix(dbDir, filepath.Dir(relPath), corruptMsg)
	if err != nil {
		if !supportsSearchOnlyDirOpen && errors.Is(err, os.ErrPermission) {
			if aErr := verifyNoSymlinkAncestorsLstat(dbDir, filepath.Dir(relPath)); aErr != nil {
				if errors.Is(aErr, errNotRegularMetadataFile) {
					return nil, false, corruptIndex(corruptMsg)
				}
				return nil, false, aErr
			}
			f, _, fErr := openPathNoFollowFallbackUnix(fullPath, fullPath, &reserved, false)
			if errors.Is(fErr, errNotRegularMetadataFile) {
				return nil, false, corruptIndex(corruptMsg)
			}
			return f, false, fErr
		}
		if errors.Is(err, svn.ErrFSCorrupt) {
			return nil, false, corruptIndex(corruptMsg)
		}
		return nil, false, err
	}
	base := filepath.Base(relPath)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(parentFD, base, &preSt); fErr != nil {
		_ = unix.Close(parentFD)
		if isNoFollowRejectErr(fErr) || errors.Is(fErr, svn.ErrFSCorrupt) {
			return nil, false, corruptIndex(corruptMsg)
		}
		return nil, false, fErr
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.contains(uint64(preSt.Dev), uint64(preSt.Ino)) {
		_ = unix.Close(parentFD)
		return nil, false, corruptIndex(corruptMsg)
	}
	f, _, openErr := openPinnedLeafReadOnly(parentFD, base, fullPath, &preSt, &reserved, false)
	if openErr != nil {
		if errors.Is(openErr, errNotRegularMetadataFile) || errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, false, corruptIndex(corruptMsg)
		}
		return nil, false, openErr
	}
	return f, false, nil
}

func openVerifiedMetadataPlatformOnce(cleanName string, retries int) (*os.File, os.FileInfo, bool, error) {
	reserved, resErr := collectReservedDBInodes(metadataCandidateDBDir(cleanName))
	if resErr != nil {
		return nil, nil, false, resErr
	}
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, evalErr, retries)
		return nil, nil, retry, finalErr
	}
	parentFD, pErr := openDirSearchUnix(filepath.Dir(resolved))
	if pErr != nil {
		if !supportsSearchOnlyDirOpen && errors.Is(pErr, os.ErrPermission) {
			f, info, fErr := openPathNoFollowFallbackUnix(resolved, cleanName, &reserved, true)
			if fErr == nil || errors.Is(fErr, errNotRegularMetadataFile) {
				return f, info, false, fErr
			}
			retry, finalErr := checkPlatformMetadataOpenError(cleanName, fErr, retries)
			return nil, nil, retry, finalErr
		}
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, pErr, retries)
		return nil, nil, retry, finalErr
	}
	base := filepath.Base(resolved)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(parentFD, base, &preSt); fErr != nil {
		_ = unix.Close(parentFD)
		if isNoFollowRejectErr(fErr) || errors.Is(fErr, svn.ErrFSCorrupt) {
			return nil, nil, false, errNotRegularMetadataFile
		}
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, fErr, retries)
		return nil, nil, retry, finalErr
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.contains(uint64(preSt.Dev), uint64(preSt.Ino)) {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	f, info, openErr := openPinnedLeafReadOnly(parentFD, base, cleanName, &preSt, &reserved, true)
	if openErr != nil {
		if errors.Is(openErr, errNotRegularMetadataFile) || errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, nil, false, errNotRegularMetadataFile
		}
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	return f, info, false, nil
}
