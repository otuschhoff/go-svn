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
	maxParkedAliasedFiles  = 1024
)

var (
	errProcFSUnavailable   = errors.New("procfs fd reopen unavailable")
	errAliasQuarantineFull = errors.New("posix lock alias quarantine capacity exhausted")
	errDBRootSwitched      = errors.New("repository db directory changed during open")
)

//nolint:gochecknoglobals // bounded quarantine reserving capacity before readable opens and retaining aliased *os.File handles so neither close(2) nor GC finalizers drop POSIX F_SETLK locks
var racedAliasQuarantine struct {
	mu          sync.Mutex
	parked      []int
	parkedFiles []*os.File
	inFlight    int
}

func reserveAliasQuarantineSlot() bool {
	racedAliasQuarantine.mu.Lock()
	defer racedAliasQuarantine.mu.Unlock()
	if len(racedAliasQuarantine.parked)+len(racedAliasQuarantine.parkedFiles)+racedAliasQuarantine.inFlight >= maxParkedRacedAliasFDs {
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

func parkAliasedOSFile(f *os.File) {
	racedAliasQuarantine.mu.Lock()
	if len(racedAliasQuarantine.parkedFiles) < maxParkedAliasedFiles {
		racedAliasQuarantine.parkedFiles = append(racedAliasQuarantine.parkedFiles, f)
	}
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
	inline   [16]unixFileID
	count    int
	overflow []unixFileID
}

func (s *reservedInodeSet) addStat(st *unix.Stat_t) {
	dev, ino := statU64(st.Dev), statU64(st.Ino)
	if s.containsDevIno(dev, ino) {
		return
	}
	if s.count < len(s.inline) {
		s.inline[s.count] = unixFileID{dev: dev, ino: ino}
		s.count++
		return
	}
	s.overflow = append(s.overflow, unixFileID{dev: dev, ino: ino})
}

func (s *reservedInodeSet) containsDevIno(dev, ino uint64) bool {
	for i := range s.count {
		if s.inline[i].dev == dev && s.inline[i].ino == ino {
			return true
		}
	}
	for _, id := range s.overflow {
		if id.dev == dev && id.ino == ino {
			return true
		}
	}
	return false
}

func (s *reservedInodeSet) containsStat(st *unix.Stat_t) bool {
	return s.containsDevIno(statU64(st.Dev), statU64(st.Ino))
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

func recordLocksSubdirInDirFD(dbFD int, set *reservedInodeSet) error {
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

func recordProtorevLocksInDirFD(dbFD int, set *reservedInodeSet) error {
	fd, err := openatNoFollowModeEINTR(dbFD, "txn-protorevs", os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSCorrupt) {
			return nil
		}
		return fmt.Errorf("open txn-protorevs directory: %w", err)
	}
	dirFile := os.NewFile(uintptr(fd), "txn-protorevs")
	names, rErr := dirFile.Readdirnames(-1)
	if rErr == nil {
		rawFD := int(dirFile.Fd())
		for _, name := range names {
			if !strings.HasSuffix(name, ".rev-lock") {
				continue
			}
			var st unix.Stat_t
			if sErr := fstatatNoFollowChecked(rawFD, name, &st); sErr == nil {
				set.addStat(&st)
			} else if !errors.Is(sErr, os.ErrNotExist) && !isNoFollowRejectErr(sErr) && !errors.Is(sErr, svn.ErrFSCorrupt) {
				rErr = fmt.Errorf("inspect txn-protorevs/%s: %w", name, sErr)
				break
			}
		}
	}
	_ = dirFile.Close()
	if rErr != nil {
		return fmt.Errorf("scan txn-protorevs: %w", rErr)
	}
	return nil
}

func listLegacyTxnDirsInDirFD(dbFD int) ([]string, error) {
	fd, err := openatNoFollowModeEINTR(dbFD, "transactions", os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSCorrupt) {
			return nil, nil
		}
		return nil, fmt.Errorf("open transactions directory: %w", err)
	}
	dirFile := os.NewFile(uintptr(fd), "transactions")
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		return nil, fmt.Errorf("scan transactions: %w", rErr)
	}
	var txnDirs []string
	for _, name := range names {
		if strings.HasSuffix(name, ".txn") {
			txnDirs = append(txnDirs, name)
		}
	}
	return txnDirs, nil
}

func recordLegacyTxnLocksLowFD(dbDir string, dbStat *unix.Stat_t, txnDirs []string, set *reservedInodeSet) (int, error) {
	reDBFD, err := reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
	if err != nil {
		return -1, err
	}
	txnsFD, tErr := openatNoFollowModeEINTR(reDBFD, "transactions", openNoFollowDirMode)
	_ = unix.Close(reDBFD)
	if tErr != nil {
		if errors.Is(tErr, os.ErrNotExist) || errors.Is(tErr, svn.ErrFSCorrupt) {
			return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
		}
		return -1, fmt.Errorf("open transactions directory: %w", tErr)
	}
	for _, txnName := range txnDirs {
		txnFD, oErr := openatNoFollowModeEINTR(txnsFD, txnName, openNoFollowDirMode)
		if oErr != nil {
			if errors.Is(oErr, os.ErrNotExist) || errors.Is(oErr, svn.ErrFSCorrupt) {
				continue
			}
			_ = unix.Close(txnsFD)
			return -1, fmt.Errorf("open transactions/%s: %w", txnName, oErr)
		}
		var lkSt unix.Stat_t
		sErr := fstatatNoFollowChecked(txnFD, "rev-lock", &lkSt)
		_ = unix.Close(txnFD)
		if sErr == nil {
			set.addStat(&lkSt)
		} else if !errors.Is(sErr, os.ErrNotExist) && !isNoFollowRejectErr(sErr) && !errors.Is(sErr, svn.ErrFSCorrupt) {
			_ = unix.Close(txnsFD)
			return -1, fmt.Errorf("inspect transactions/%s/rev-lock: %w", txnName, sErr)
		}
	}
	_ = unix.Close(txnsFD)
	return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
}

func recordReservedInDirFD(dbFD int, set *reservedInodeSet) ([]string, error) {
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
		return nil, fmt.Errorf("inspect %s: %w", name, err)
	}
	if err := recordLocksSubdirInDirFD(dbFD, set); err != nil {
		return nil, err
	}
	if err := recordProtorevLocksInDirFD(dbFD, set); err != nil {
		return nil, err
	}
	return listLegacyTxnDirsInDirFD(dbFD)
}

// openPinnedDBReserved opens dbDir with a search-only descriptor, records its
// directory Stat_t and reserved lock/rep-cache/txn-lock inodes (peak <= 2 FDs),
// and returns the open dbFD (-1 when dbDir does not exist) so callers bind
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
	txnDirs, recErr := recordReservedInDirFD(dbFD, &set)
	if recErr != nil {
		_ = unix.Close(dbFD)
		return -1, unix.Stat_t{}, reservedInodeSet{}, recErr
	}
	if len(txnDirs) > 0 {
		_ = unix.Close(dbFD)
		var lErr error
		dbFD, lErr = recordLegacyTxnLocksLowFD(dbDir, &dbStat, txnDirs, &set)
		if lErr != nil {
			return -1, unix.Stat_t{}, reservedInodeSet{}, lErr
		}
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

func revFileCheckPlatform(dbDir, relKey string, entry *cachedRevFile) (bool, bool) {
	if entry == nil || entry.info == nil {
		return false, false
	}
	entrySt, ok := entry.info.Sys().(*syscall.Stat_t)
	if !ok || entrySt == nil {
		return false, false
	}
	dbFD, _, reserved, resErr := openPinnedDBReserved(dbDir)
	if resErr != nil || dbFD < 0 {
		return false, false
	}
	entryDev, entryIno := statU64(entrySt.Dev), statU64(entrySt.Ino)
	if reserved.containsDevIno(entryDev, entryIno) {
		_ = unix.Close(dbFD)
		return false, true
	}
	parentFD, err := stepFromDirFDNoFollow(dbFD, filepath.Dir(relKey), "revision file is not a regular file")
	if err != nil {
		return false, false
	}
	var st unix.Stat_t
	stErr := fstatatNoFollowChecked(parentFD, filepath.Base(relKey), &st)
	_ = unix.Close(parentFD)
	if stErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, false
	}
	if reserved.containsStat(&st) {
		return false, statU64(st.Dev) == entryDev && statU64(st.Ino) == entryIno
	}
	matches := statU64(st.Dev) == entryDev &&
		statU64(st.Ino) == entryIno &&
		st.Size == entry.size &&
		time.Unix(statI64(st.Mtim.Sec), statI64(st.Mtim.Nsec)).Equal(entry.info.ModTime())
	return matches, false
}

func revFileAliasesReservedUnix(dbDir string, info os.FileInfo) bool {
	if dbDir == "" || info == nil {
		return false
	}
	entrySt, ok := info.Sys().(*syscall.Stat_t)
	if !ok || entrySt == nil {
		return false
	}
	dbFD, _, reserved, err := openPinnedDBReserved(dbDir)
	if err != nil || dbFD < 0 {
		return false
	}
	_ = unix.Close(dbFD)
	return reserved.containsDevIno(statU64(entrySt.Dev), statU64(entrySt.Ino))
}

func retireCachedRevFilePlatform(dbDir string, f *os.File, info os.FileInfo, knownAliased bool) error {
	if f == nil {
		return nil
	}
	if knownAliased || revFileAliasesReservedUnix(dbDir, info) {
		parkAliasedOSFile(f)
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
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
