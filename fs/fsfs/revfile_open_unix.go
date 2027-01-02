//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	openRevFileFlags       = os.O_RDONLY | unix.O_NONBLOCK
	maxParkedRacedAliasFDs = 128
)

var (
	errProcFSUnavailable   = errors.New("procfs fd reopen unavailable")
	errAliasQuarantineFull = errors.New("posix lock alias quarantine capacity exhausted")
	errDBRootSwitched      = errors.New("repository db directory changed during open")
)

//nolint:gochecknoglobals // bounded quarantine reserving capacity before readable opens so TOCTOU-swapped hard-link aliases never call close(2) and drop POSIX F_SETLK locks
var racedAliasQuarantine struct {
	mu       sync.Mutex
	parked   []int
	inFlight int
}

func reserveAliasQuarantineSlot() bool {
	racedAliasQuarantine.mu.Lock()
	defer racedAliasQuarantine.mu.Unlock()
	if len(racedAliasQuarantine.parked)+racedAliasQuarantine.inFlight >= maxParkedRacedAliasFDs {
		return false
	}
	racedAliasQuarantine.inFlight++
	return true
}

func releaseAliasQuarantineSlot() {
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.inFlight--
	racedAliasQuarantine.mu.Unlock()
}

func commitAliasQuarantineSlot(fd int) {
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.inFlight--
	racedAliasQuarantine.parked = append(racedAliasQuarantine.parked, fd)
	racedAliasQuarantine.mu.Unlock()
}

func statU64[T ~int32 | ~int64 | ~uint32 | ~uint64](v T) uint64 {
	return uint64(v)
}

func statI64[T ~int32 | ~int64](v T) int64 {
	return int64(v)
}

type unixFileID struct {
	dev uint64
	ino uint64
}

type reservedInodeSet struct {
	items [12]unixFileID
	count int
}

func (s *reservedInodeSet) addStat(st *unix.Stat_t) {
	dev, ino := statU64(st.Dev), statU64(st.Ino)
	if s.containsStat(st) || s.count >= len(s.items) {
		return
	}
	s.items[s.count] = unixFileID{dev: dev, ino: ino}
	s.count++
}

func (s *reservedInodeSet) containsStat(st *unix.Stat_t) bool {
	dev, ino := statU64(st.Dev), statU64(st.Ino)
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
	if !validSingleSegmentName(base) {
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
			set.addStat(&st)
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
		set.addStat(&lkSt)
		return nil
	}
	if errors.Is(stErr, os.ErrNotExist) || isNoFollowRejectErr(stErr) {
		return nil
	}
	return fmt.Errorf("inspect locks/write-lock: %w", stErr)
}

// openPinnedDBReserved opens dbDir with a search-only descriptor, records its
// directory Stat_t and reserved lock/rep-cache inodes (peak <= 2 FDs), and
// returns the open dbFD (-1 when dbDir does not exist) so callers bind
// subsequent opens to the exact scanned db directory.
func openPinnedDBReserved(dbDir string) (int, unix.Stat_t, reservedInodeSet, error) {
	if dbDir == "" {
		return -1, unix.Stat_t{}, reservedInodeSet{}, nil
	}
	dbFD, err := openDirSearchUnix(dbDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return -1, unix.Stat_t{}, reservedInodeSet{}, nil
		}
		return -1, unix.Stat_t{}, reservedInodeSet{}, fmt.Errorf("open repository db for alias check: %w", err)
	}
	var dbStat unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(dbFD, &dbStat) }); fErr != nil {
		_ = unix.Close(dbFD)
		return -1, unix.Stat_t{}, reservedInodeSet{}, fmt.Errorf("fstat repository db: %w", fErr)
	}
	var set reservedInodeSet
	if recErr := recordReservedInDirFD(dbFD, &set); recErr != nil {
		_ = unix.Close(dbFD)
		return -1, unix.Stat_t{}, reservedInodeSet{}, recErr
	}
	return dbFD, dbStat, set, nil
}

func reopenSameDBFD(dbDir string, wantStat *unix.Stat_t, mismatchErr error) (int, error) {
	dbFD, err := openDirSearchUnix(dbDir)
	if err != nil {
		return -1, fmt.Errorf("reopen repository db: %w", err)
	}
	var st unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(dbFD, &st) }); fErr != nil || st.Dev != wantStat.Dev || st.Ino != wantStat.Ino {
		_ = unix.Close(dbFD)
		return -1, mismatchErr
	}
	return dbFD, nil
}

func dbDirStillMatches(dbDir string, wantPresent bool, wantStat *unix.Stat_t) bool {
	if dbDir == "" {
		return true
	}
	var st unix.Stat_t
	err := waitLock(func() error { return unix.Stat(dbDir, &st) })
	if !wantPresent {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR)
	}
	return err == nil && st.Dev == wantStat.Dev && st.Ino == wantStat.Ino
}

// stepFromDirFDNoFollow steps from an already-open directory descriptor curFD
// through relDir using search-only O_NOFOLLOW descriptors, closing the previous
// descriptor at each step so peak simultaneous descriptor usage stays <= 2.
func stepFromDirFDNoFollow(curFD int, relDir, corruptMsg string) (int, error) {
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

func stepToNoFollowParentUnix(startDir, relDir, corruptMsg string) (int, error) {
	curFD, err := openDirSearchUnix(startDir)
	if err != nil {
		return -1, fmt.Errorf("open directory %s: %w", startDir, err)
	}
	return stepFromDirFDNoFollow(curFD, relDir, corruptMsg)
}

func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)
}

func validPinnedStat(postSt, preSt *unix.Stat_t, reserved *reservedInodeSet, allowSingleLinkReplace bool) bool {
	if postSt.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	if reserved.containsStat(postSt) {
		return false
	}
	if postSt.Dev == preSt.Dev && postSt.Ino == preSt.Ino {
		return true
	}
	return allowSingleLinkReplace && postSt.Nlink == 1
}

// openPinnedLeafDirectUnix reserves a quarantine slot before opening base
// read-only with O_NOFOLLOW inside parentFD; if a TOCTOU hard-link swap
// substituted a different multi-link or reserved inode, the descriptor is
// permanently parked into the pre-reserved slot without calling close(2).
func openPinnedLeafDirectUnix(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	allowSingleLinkReplace bool,
	verifyAfterPin func() bool,
) (*os.File, os.FileInfo, error) {
	if !reserveAliasQuarantineSlot() {
		_ = unix.Close(parentFD)
		return nil, nil, errAliasQuarantineFull
	}
	fd, err := openatNoFollowModeEINTR(parentFD, base, os.O_RDONLY)
	_ = unix.Close(parentFD)
	if err != nil {
		releaseAliasQuarantineSlot()
		return nil, nil, err
	}
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(fd, &postSt) }); fErr != nil || !validPinnedStat(&postSt, preSt, reserved, allowSingleLinkReplace) {
		commitAliasQuarantineSlot(fd)
		return nil, nil, errNotRegularMetadataFile
	}
	if verifyAfterPin != nil && !verifyAfterPin() {
		commitAliasQuarantineSlot(fd)
		return nil, nil, errDBRootSwitched
	}
	releaseAliasQuarantineSlot()
	f := os.NewFile(uintptr(fd), displayName)
	info, sErr := statRegularMetadataHandle(f)
	if sErr != nil {
		return nil, nil, sErr
	}
	return f, info, nil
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
	return statU64(st.Dev) == statU64(entrySt.Dev) &&
		statU64(st.Ino) == statU64(entrySt.Ino) &&
		st.Size == entry.size &&
		time.Unix(statI64(st.Mtim.Sec), statI64(st.Mtim.Nsec)).Equal(entry.info.ModTime())
}

func openVerifiedLeafWithFallback(
	reopenParent func() (int, error),
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	allowSingleLinkReplace bool,
	verifyAfterPin func() bool,
) (*os.File, os.FileInfo, error) {
	f, info, err := openPinnedLeafReadOnly(parentFD, base, displayName, preSt, reserved, allowSingleLinkReplace, verifyAfterPin)
	if !errors.Is(err, errProcFSUnavailable) {
		return f, info, err
	}
	nextParentFD, pErr := reopenParent()
	if pErr != nil {
		return nil, nil, pErr
	}
	return openPinnedLeafDirectUnix(nextParentFD, base, displayName, preSt, reserved, allowSingleLinkReplace, verifyAfterPin)
}

func openRevisionPlatformOnce(dbDir, relPath string, _ int) (*os.File, bool, error) {
	const corruptMsg = "revision file is not a regular file"
	dbFD, dbStat, reserved, resErr := openPinnedDBReserved(dbDir)
	if resErr != nil {
		return nil, false, resErr
	}
	if dbFD < 0 {
		return nil, false, os.ErrNotExist
	}
	relDir := filepath.Dir(relPath)
	parentFD, err := stepFromDirFDNoFollow(dbFD, relDir, corruptMsg)
	if err != nil {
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
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		return nil, false, corruptIndex(corruptMsg)
	}
	reopenParent := func() (int, error) {
		reDBFD, rErr := reopenSameDBFD(dbDir, &dbStat, corruptIndex(corruptMsg))
		if rErr != nil {
			return -1, rErr
		}
		return stepFromDirFDNoFollow(reDBFD, relDir, corruptMsg)
	}
	fullPath := filepath.Join(dbDir, relPath)
	f, _, openErr := openVerifiedLeafWithFallback(reopenParent, parentFD, base, fullPath, &preSt, &reserved, false, nil)
	if openErr != nil {
		if errors.Is(openErr, errNotRegularMetadataFile) || errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, false, corruptIndex(corruptMsg)
		}
		return nil, false, openErr
	}
	return f, false, nil
}

func classifyMetadataLeafErr(cleanName string, err error, retries int) (bool, error) {
	if errors.Is(err, errDBRootSwitched) {
		return retries < winMetadataOpenRetries, errNotRegularMetadataFile
	}
	if isNoFollowRejectErr(err) || errors.Is(err, errNotRegularMetadataFile) || errors.Is(err, svn.ErrFSCorrupt) {
		return false, errNotRegularMetadataFile
	}
	return checkPlatformMetadataOpenError(cleanName, err, retries)
}

func openResolvedMetadataTarget(
	targetPath, cleanName string,
	reserved *reservedInodeSet,
	verifyDBUnchanged func() bool,
	retries int,
) (*os.File, os.FileInfo, bool, error) {
	resolved, evalErr := filepath.EvalSymlinks(targetPath)
	if evalErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, evalErr, retries)
		return nil, nil, retry, finalErr
	}
	resolvedDir := filepath.Dir(resolved)
	reopenParent := func() (int, error) {
		return openDirSearchUnix(resolvedDir)
	}
	parentFD, pErr := reopenParent()
	if pErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, pErr, retries)
		return nil, nil, retry, finalErr
	}
	base := filepath.Base(resolved)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(parentFD, base, &preSt); fErr != nil {
		_ = unix.Close(parentFD)
		retry, finalErr := classifyMetadataLeafErr(cleanName, fErr, retries)
		return nil, nil, retry, finalErr
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	f, info, openErr := openVerifiedLeafWithFallback(reopenParent, parentFD, base, cleanName, &preSt, reserved, true, verifyDBUnchanged)
	if openErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	return f, info, false, nil
}

func openMetadataInPinnedDB(
	dbRealDir string,
	dbFD int,
	dbStat *unix.Stat_t,
	reserved *reservedInodeSet,
	cleanName string,
	retries int,
) (*os.File, os.FileInfo, bool, error) {
	base := filepath.Base(cleanName)
	var preSt unix.Stat_t
	fErr := fstatatNoFollowChecked(dbFD, base, &preSt)
	if fErr != nil {
		_ = unix.Close(dbFD)
		retry, finalErr := classifyMetadataLeafErr(cleanName, fErr, retries)
		return nil, nil, retry, finalErr
	}
	if preSt.Mode&unix.S_IFMT == unix.S_IFLNK {
		_ = unix.Close(dbFD)
		linkTarget, lErr := os.Readlink(filepath.Join(dbRealDir, base))
		if lErr != nil {
			retry, finalErr := classifyMetadataLeafErr(cleanName, lErr, retries)
			return nil, nil, retry, finalErr
		}
		if !filepath.IsAbs(linkTarget) {
			linkTarget = filepath.Join(dbRealDir, linkTarget)
		}
		verifySameRealDB := func() bool {
			return dbDirStillMatches(dbRealDir, true, dbStat)
		}
		return openResolvedMetadataTarget(linkTarget, cleanName, reserved, verifySameRealDB, retries)
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.containsStat(&preSt) {
		_ = unix.Close(dbFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	reopenParent := func() (int, error) {
		return reopenSameDBFD(dbRealDir, dbStat, errNotRegularMetadataFile)
	}
	f, info, openErr := openVerifiedLeafWithFallback(reopenParent, dbFD, base, cleanName, &preSt, reserved, true, nil)
	if openErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	return f, info, false, nil
}

func resolvePinnedDBPath(dbDir string) string {
	if dbDir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dbDir); err == nil {
		return resolved
	}
	return dbDir
}

func openVerifiedMetadataPlatformOnce(dbDir, cleanName string, retries int) (*os.File, os.FileInfo, bool, error) {
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, resErr := openPinnedDBReserved(dbRealDir)
	if resErr != nil {
		return nil, nil, false, resErr
	}
	if dbFD >= 0 && filepath.Dir(cleanName) == filepath.Clean(dbDir) {
		return openMetadataInPinnedDB(dbRealDir, dbFD, &dbStat, &reserved, cleanName, retries)
	}
	hasDB := dbFD >= 0
	if hasDB {
		_ = unix.Close(dbFD)
	}
	verifyDB := func() bool {
		return dbDirStillMatches(dbDir, hasDB, &dbStat)
	}
	return openResolvedMetadataTarget(cleanName, cleanName, &reserved, verifyDB, retries)
}
