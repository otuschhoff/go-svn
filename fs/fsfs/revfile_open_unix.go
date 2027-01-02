//go:build !windows && !js && !wasip1

package fsfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	openRevFileFlags    = os.O_RDONLY | unix.O_NONBLOCK
	revNotRegularMsg    = "revision file is not a regular file"
	dirScanBatchEntries = 256
)

var (
	errDBRootSwitched        = errors.New("repository db directory changed during open")
	errMetadataReplacedRetry = errors.New("metadata file replaced during open")
)

//nolint:gochecknoglobals // atomic test hook injecting a rename between openat and verifyAfterOpen
var metadataAfterOpenHook atomic.Pointer[func(string)]

func isProcessLockedFileInfoPlatform(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return false
	}
	return isProcessLockedStatUnix(&unix.Stat_t{Dev: st.Dev, Ino: st.Ino})
}

func checkScanCtx(ctxErr func() error) error {
	if ctxErr != nil {
		return ctxErr()
	}
	return nil
}

func hasSingleHardLinkPlatform(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st != nil && st.Nlink == 1
}

func rootEntryHasSingleHardLinkPlatform(_ *os.Root, _ string, info os.FileInfo) bool {
	return hasSingleHardLinkPlatform(info)
}

func statU64[T ~int32 | ~int64 | ~uint32 | ~uint64](v T) uint64 {
	return uint64(v)
}

type unixFileID struct {
	dev uint64
	ino uint64
}

type reservedInodeSet struct {
	inline   [16]unixFileID
	count    int
	overflow map[unixFileID]struct{}
}

func (s *reservedInodeSet) addStat(st *unix.Stat_t) {
	id := unixFileID{dev: statU64(st.Dev), ino: statU64(st.Ino)}
	if s.containsID(id) {
		return
	}
	if s.count < len(s.inline) {
		s.inline[s.count] = id
		s.count++
		return
	}
	if s.overflow == nil {
		s.overflow = make(map[unixFileID]struct{}, 16)
	}
	s.overflow[id] = struct{}{}
}

func (s *reservedInodeSet) containsID(id unixFileID) bool {
	for i := range s.count {
		if s.inline[i] == id {
			return true
		}
	}
	if s.overflow != nil {
		_, ok := s.overflow[id]
		return ok
	}
	return false
}

func (s *reservedInodeSet) containsStat(st *unix.Stat_t) bool {
	return s.containsID(unixFileID{dev: statU64(st.Dev), ino: statU64(st.Ino)})
}

func openDirSearchUnix(dirPath string) (int, error) {
	for {
		fd, err := unix.Open(dirPath, openNoFollowDirMode|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return -1, fmt.Errorf("open directory %s: %w", dirPath, err)
			}
			return fd, nil
		}
	}
}

func fstatatNoFollowChecked(dirFD int, base string, st *unix.Stat_t) error {
	if !validSingleSegmentName(base) {
		return svn.NewError(svn.ErrFSCorrupt, "invalid repository segment")
	}
	return waitLock(func() error {
		return unix.Fstatat(dirFD, base, st, unix.AT_SYMLINK_NOFOLLOW)
	})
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

func reopenSameDBFD(dbDir string, wantStat *unix.Stat_t, mismatchErr error) (int, error) {
	dbFD, err := openDirSearchUnix(dbDir)
	if err != nil {
		return -1, err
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

// stepFromDirFDNoFollow steps from curFD through relDir using search-only
// O_NOFOLLOW descriptors, closing the previous descriptor at each step so peak
// simultaneous descriptor usage stays <= 2.
func stepFromDirFDNoFollow(curFD int, relDir string) (int, error) {
	cleanDir := filepath.ToSlash(filepath.Clean(relDir))
	if cleanDir == "." || cleanDir == "" {
		return curFD, nil
	}
	for seg := range strings.SplitSeq(cleanDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if !validSingleSegmentName(seg) {
			_ = unix.Close(curFD)
			return -1, errNotRegularMetadataFile
		}
		nextFD, err := openatNoFollowModeEINTR(curFD, seg, openNoFollowDirMode)
		_ = unix.Close(curFD)
		if err != nil {
			return -1, err
		}
		curFD = nextFD
	}
	return curFD, nil
}

func recordLocksSubdirInDirFD(dbFD int, set *reservedInodeSet) error {
	locksFD, lErr := openatNoFollowModeEINTR(dbFD, "locks", openNoFollowDirMode)
	if lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open locks directory: %w", lErr)
	}
	var lkSt unix.Stat_t
	stErr := fstatatNoFollowChecked(locksFD, "write-lock", &lkSt)
	_ = unix.Close(locksFD)
	if stErr == nil {
		if lkSt.Mode&unix.S_IFMT == unix.S_IFREG {
			set.addStat(&lkSt)
		}
		return nil
	}
	if errors.Is(stErr, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("inspect locks/write-lock: %w", stErr)
}

func recordFixedReservedInDirFD(dbFD int, set *reservedInodeSet) error {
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
			if st.Mode&unix.S_IFMT == unix.S_IFREG {
				set.addStat(&st)
			}
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		return fmt.Errorf("inspect %s: %w", name, err)
	}
	return recordLocksSubdirInDirFD(dbFD, set)
}

func openPinnedDBFixedReserved(dbDir string) (int, unix.Stat_t, reservedInodeSet, error) {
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
	if recErr := recordFixedReservedInDirFD(dbFD, &set); recErr != nil {
		_ = unix.Close(dbFD)
		return -1, unix.Stat_t{}, reservedInodeSet{}, recErr
	}
	return dbFD, dbStat, set, nil
}

func recordProtorevBatchUnix(ctxErr func() error, rawFD int, names []string, set *reservedInodeSet) error {
	for _, name := range names {
		if !strings.HasSuffix(name, ".rev-lock") {
			continue
		}
		if cErr := checkScanCtx(ctxErr); cErr != nil {
			return cErr
		}
		var st unix.Stat_t
		sErr := fstatatNoFollowChecked(rawFD, name, &st)
		if sErr != nil {
			if errors.Is(sErr, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("inspect txn-protorevs/%s: %w", name, sErr)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			set.addStat(&st)
		}
	}
	return nil
}

func recordProtorevLocksInDirFD(ctxErr func() error, dbFD int, set *reservedInodeSet) error {
	fd, err := openatNoFollowModeEINTR(dbFD, "txn-protorevs", os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open txn-protorevs directory: %w", err)
	}
	dirFile := os.NewFile(uintptr(fd), "txn-protorevs")
	defer func() { _ = dirFile.Close() }()
	rawFD := int(dirFile.Fd())
	for {
		if cErr := checkScanCtx(ctxErr); cErr != nil {
			return cErr
		}
		names, rErr := dirFile.Readdirnames(dirScanBatchEntries)
		if bErr := recordProtorevBatchUnix(ctxErr, rawFD, names, set); bErr != nil {
			return bErr
		}
		if errors.Is(rErr, io.EOF) {
			return nil
		}
		if rErr != nil {
			return fmt.Errorf("scan txn-protorevs: %w", rErr)
		}
	}
}

func listLegacyTxnDirsInDirFD(ctxErr func() error, dbFD int) ([]string, error) {
	fd, err := openatNoFollowModeEINTR(dbFD, "transactions", os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open transactions directory: %w", err)
	}
	dirFile := os.NewFile(uintptr(fd), "transactions")
	defer func() { _ = dirFile.Close() }()
	var txnDirs []string
	for {
		if cErr := checkScanCtx(ctxErr); cErr != nil {
			return nil, cErr
		}
		names, rErr := dirFile.Readdirnames(dirScanBatchEntries)
		for _, name := range names {
			if strings.HasSuffix(name, ".txn") {
				txnDirs = append(txnDirs, name)
			}
		}
		if errors.Is(rErr, io.EOF) {
			return txnDirs, nil
		}
		if rErr != nil {
			return nil, fmt.Errorf("scan transactions: %w", rErr)
		}
	}
}

func recordLegacyTxnLocksLowFD(ctxErr func() error, dbDir string, dbStat *unix.Stat_t, txnDirs []string, set *reservedInodeSet) (int, error) {
	reDBFD, err := reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
	if err != nil {
		return -1, err
	}
	txnsFD, tErr := openatNoFollowModeEINTR(reDBFD, "transactions", openNoFollowDirMode)
	_ = unix.Close(reDBFD)
	if tErr != nil {
		if errors.Is(tErr, os.ErrNotExist) {
			return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
		}
		return -1, fmt.Errorf("open transactions directory: %w", tErr)
	}
	for _, txnName := range txnDirs {
		if cErr := checkScanCtx(ctxErr); cErr != nil {
			_ = unix.Close(txnsFD)
			return -1, cErr
		}
		txnFD, oErr := openatNoFollowModeEINTR(txnsFD, txnName, openNoFollowDirMode)
		if oErr != nil {
			if errors.Is(oErr, os.ErrNotExist) {
				continue
			}
			_ = unix.Close(txnsFD)
			return -1, fmt.Errorf("open transactions/%s: %w", txnName, oErr)
		}
		var lkSt unix.Stat_t
		sErr := fstatatNoFollowChecked(txnFD, "rev-lock", &lkSt)
		_ = unix.Close(txnFD)
		if sErr == nil {
			if lkSt.Mode&unix.S_IFMT == unix.S_IFREG {
				set.addStat(&lkSt)
			}
		} else if !errors.Is(sErr, os.ErrNotExist) {
			_ = unix.Close(txnsFD)
			return -1, fmt.Errorf("inspect transactions/%s/rev-lock: %w", txnName, sErr)
		}
	}
	_ = unix.Close(txnsFD)
	return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
}

func scanTxnLocksIntoReserved(ctxErr func() error, dbDir string, dbStat *unix.Stat_t, set *reservedInodeSet) error {
	if dbDir == "" {
		return nil
	}
	if cErr := checkScanCtx(ctxErr); cErr != nil {
		return cErr
	}
	dbFD, err := reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
	if err != nil {
		return err
	}
	if pErr := recordProtorevLocksInDirFD(ctxErr, dbFD, set); pErr != nil {
		_ = unix.Close(dbFD)
		return pErr
	}
	txnDirs, lErr := listLegacyTxnDirsInDirFD(ctxErr, dbFD)
	_ = unix.Close(dbFD)
	if lErr != nil || len(txnDirs) == 0 {
		return lErr
	}
	finalFD, recErr := recordLegacyTxnLocksLowFD(ctxErr, dbDir, dbStat, txnDirs, set)
	if recErr != nil {
		return recErr
	}
	_ = unix.Close(finalFD)
	return nil
}

func aliasesTxnLocksPlatform(dbRoot *os.Root, info os.FileInfo) bool {
	if dbRoot == nil || info == nil {
		return false
	}
	entrySt, ok := info.Sys().(*syscall.Stat_t)
	if !ok || entrySt == nil {
		return true
	}
	dbRealDir := resolvePinnedDBPath(dbRoot.Name())
	dbFD, dbStat, reserved, err := openPinnedDBFixedReserved(dbRealDir)
	if err != nil {
		return true
	}
	if dbFD < 0 {
		return false
	}
	_ = unix.Close(dbFD)
	if err = scanTxnLocksIntoReserved(nil, dbRealDir, &dbStat, &reserved); err != nil {
		return true
	}
	return reserved.containsID(unixFileID{dev: statU64(entrySt.Dev), ino: statU64(entrySt.Ino)})
}

func lookupRelKeyStatNoFollowFD(dbRealDir, relKey string) (unix.Stat_t, bool) {
	if dbRealDir == "" || relKey == "" {
		return unix.Stat_t{}, false
	}
	dbFD, err := openDirSearchUnix(dbRealDir)
	if err != nil {
		return unix.Stat_t{}, false
	}
	parentFD, stepErr := stepFromDirFDNoFollow(dbFD, filepath.Dir(relKey))
	if stepErr != nil {
		return unix.Stat_t{}, false
	}
	var st unix.Stat_t
	fErr := fstatatNoFollowChecked(parentFD, filepath.Base(relKey), &st)
	_ = unix.Close(parentFD)
	if fErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return unix.Stat_t{}, false
	}
	return st, true
}

func statMatchesCachedEntry(st, liveSt *unix.Stat_t, entry *cachedRevFile) bool {
	if st.Dev != liveSt.Dev || st.Ino != liveSt.Ino || st.Size != entry.size {
		return false
	}
	sec, nsec := st.Mtim.Unix()
	return entry.info.ModTime().UnixNano() == sec*1e9+nsec
}

func revFileSingleLinkFastPath(dbDir, dbRealDir, relKey string, entry *cachedRevFile, liveSt *unix.Stat_t) (bool, bool) {
	if liveSt.Nlink != 1 || entry.dbDev == 0 {
		return false, false
	}
	var curDBSt unix.Stat_t
	if waitLock(func() error { return unix.Stat(dbDir, &curDBSt) }) != nil {
		return false, false
	}
	if statU64(curDBSt.Dev) != entry.dbDev || statU64(curDBSt.Ino) != entry.dbIno {
		return false, false
	}
	st, ok := lookupRelKeyStatNoFollowFD(dbRealDir, relKey)
	if !ok {
		return false, true
	}
	return st.Nlink == 1 && statMatchesCachedEntry(&st, liveSt, entry), true
}

func revFileCheckPlatform(dbDir, relKey string, entry *cachedRevFile) bool {
	if entry == nil || entry.file == nil || entry.info == nil {
		return false
	}
	var liveSt unix.Stat_t
	if waitLock(func() error { return unix.Fstat(int(entry.file.Fd()), &liveSt) }) != nil || isProcessLockedStatUnix(&liveSt) {
		return false
	}
	dbRealDir := resolvePinnedDBPath(dbDir)
	if hit, decided := revFileSingleLinkFastPath(dbDir, dbRealDir, relKey, entry, &liveSt); decided {
		return hit
	}
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil || dbFD < 0 {
		return false
	}
	_ = unix.Close(dbFD)
	if (entry.dbDev != 0 || entry.dbIno != 0) && (statU64(dbStat.Dev) != entry.dbDev || statU64(dbStat.Ino) != entry.dbIno) {
		return false
	}
	if reserved.containsStat(&liveSt) {
		return false
	}
	if liveSt.Nlink > 1 {
		if scanTxnLocksIntoReserved(nil, dbRealDir, &dbStat, &reserved) != nil || reserved.containsStat(&liveSt) {
			return false
		}
	}
	st, ok := lookupRelKeyStatNoFollowFD(dbRealDir, relKey)
	return ok && statMatchesCachedEntry(&st, &liveSt, entry)
}

func verifyTxnDirsNotSymlinksInFD(dbFD int) error {
	for _, dirName := range [...]string{"txn-protorevs", "transactions"} {
		var st unix.Stat_t
		fErr := fstatatNoFollowChecked(dbFD, dirName, &st)
		if errors.Is(fErr, os.ErrNotExist) {
			continue
		}
		if fErr != nil {
			return fmt.Errorf("inspect %s: %w", dirName, fErr)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return errNotRegularMetadataFile
		}
	}
	return nil
}

func verifyTxnDirsNotSymlinks(dbRealDir string, dbStat *unix.Stat_t) error {
	dbFD, err := reopenSameDBFD(dbRealDir, dbStat, errDBRootSwitched)
	if err != nil {
		return err
	}
	err = verifyTxnDirsNotSymlinksInFD(dbFD)
	_ = unix.Close(dbFD)
	return err
}

func verifyResolvedTargetStillPinned(dbRealDir, resolvedPath string, postSt *unix.Stat_t) error {
	if resolvedPath == "" {
		return nil
	}
	reResolved, evalErr := filepath.EvalSymlinks(resolvedPath)
	if evalErr != nil || resolvedInsideDBTxnDirs(dbRealDir, reResolved) {
		return errMetadataReplacedRetry
	}
	parentFD, err := openDirSearchUnix(filepath.Dir(reResolved))
	if err != nil {
		return errMetadataReplacedRetry
	}
	var curSt unix.Stat_t
	fErr := fstatatNoFollowChecked(parentFD, filepath.Base(reResolved), &curSt)
	_ = unix.Close(parentFD)
	if fErr != nil || curSt.Mode&unix.S_IFMT != unix.S_IFREG ||
		curSt.Dev != postSt.Dev || curSt.Ino != postSt.Ino || curSt.Nlink != 1 {
		return errMetadataReplacedRetry
	}
	return nil
}

func rescanPostPinReserved(ctxErr func() error, dbRealDir string, dbStat, postSt *unix.Stat_t, includeTxnLocks bool) error {
	reDBFD, reStat, fresh, rErr := openPinnedDBFixedReserved(dbRealDir)
	if rErr != nil {
		return rErr
	}
	if reDBFD < 0 {
		return errDBRootSwitched
	}
	if reStat.Dev != dbStat.Dev || reStat.Ino != dbStat.Ino {
		_ = unix.Close(reDBFD)
		return errDBRootSwitched
	}
	if !includeTxnLocks {
		if tDirErr := verifyTxnDirsNotSymlinksInFD(reDBFD); tDirErr != nil {
			_ = unix.Close(reDBFD)
			return tDirErr
		}
	}
	_ = unix.Close(reDBFD)
	if fresh.containsStat(postSt) {
		return errNotRegularMetadataFile
	}
	if includeTxnLocks {
		if tErr := scanTxnLocksIntoReserved(ctxErr, dbRealDir, dbStat, &fresh); tErr != nil {
			return tErr
		}
		if fresh.containsStat(postSt) {
			return errNotRegularMetadataFile
		}
	}
	return nil
}

func scanMultiLinkTxnLocksAndReopen(
	ctxErr func() error,
	dbRealDir string,
	parentFD int,
	preSt, dbStat *unix.Stat_t,
	reserved *reservedInodeSet,
	reopenParent func() (int, error),
) (int, error) {
	if preSt.Nlink <= 1 {
		return parentFD, nil
	}
	_ = unix.Close(parentFD)
	if err := scanTxnLocksIntoReserved(ctxErr, dbRealDir, dbStat, reserved); err != nil {
		return -1, err
	}
	return reopenParent()
}

func openVerifiedLeafUnix(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	retryOnReplace bool,
	verifyAfterOpen func(*unix.Stat_t) error,
) (*os.File, os.FileInfo, error) {
	fd, err := openatNoFollowModeEINTR(parentFD, base, openRevFileFlags)
	_ = unix.Close(parentFD)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), displayName)
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(int(f.Fd()), &postSt) }); fErr != nil {
		_ = closeReaderPreservingProcessLocks(f)
		return nil, nil, errNotRegularMetadataFile
	}
	if postSt.Mode&unix.S_IFMT != unix.S_IFREG || isProcessLockedStatUnix(&postSt) || reserved.containsStat(&postSt) {
		_ = closeReaderPreservingProcessLocks(f)
		return nil, nil, errNotRegularMetadataFile
	}
	if postSt.Dev != preSt.Dev || postSt.Ino != preSt.Ino {
		_ = closeReaderPreservingProcessLocks(f)
		if retryOnReplace {
			return nil, nil, errMetadataReplacedRetry
		}
		return nil, nil, errNotRegularMetadataFile
	}
	if verifyAfterOpen != nil {
		if vErr := verifyAfterOpen(&postSt); vErr != nil {
			_ = closeReaderPreservingProcessLocks(f)
			return nil, nil, vErr
		}
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = closeReaderPreservingProcessLocks(f)
		return nil, nil, statErr //nolint:wrapcheck // callers classify ErrPermission directly
	}
	if !info.Mode().IsRegular() {
		_ = closeReaderPreservingProcessLocks(f)
		return nil, nil, errNotRegularMetadataFile
	}
	return f, info, nil
}

func classifyRevOpenErr(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isNoFollowRejectErr(err) || errors.Is(err, errNotRegularMetadataFile) || errors.Is(err, errDBRootSwitched) || errors.Is(err, svn.ErrFSCorrupt) {
		return corruptIndex(revNotRegularMsg)
	}
	return err
}

func verifyOpenedRevisionInDBUnix(ctxErr func() error, dbDir, dbRealDir string, dbStat, preSt, postSt *unix.Stat_t) error {
	if !dbDirStillMatches(dbDir, true, dbStat) {
		return errDBRootSwitched
	}
	if preSt.Nlink == 1 && postSt.Nlink == 1 {
		return nil
	}
	if rErr := rescanPostPinReserved(ctxErr, dbRealDir, dbStat, postSt, true); rErr != nil {
		return rErr
	}
	if !dbDirStillMatches(dbDir, true, dbStat) {
		return errDBRootSwitched
	}
	return nil
}

func openRevisionPlatformOnce(ctxErr func() error, dbDir, relPath string, _ int) (*os.File, uint64, uint64, bool, error) {
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil {
		return nil, 0, 0, false, resErr
	}
	if dbFD < 0 {
		return nil, 0, 0, false, os.ErrNotExist
	}
	relDir := filepath.Dir(relPath)
	reopenParent := func() (int, error) {
		reDBFD, rErr := reopenSameDBFD(dbRealDir, &dbStat, corruptIndex(revNotRegularMsg))
		if rErr != nil {
			return -1, rErr
		}
		return stepFromDirFDNoFollow(reDBFD, relDir)
	}
	parentFD, err := stepFromDirFDNoFollow(dbFD, relDir)
	if err != nil {
		return nil, 0, 0, false, classifyRevOpenErr(err)
	}
	base := filepath.Base(relPath)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(parentFD, base, &preSt); fErr != nil || preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(parentFD)
		if fErr != nil {
			return nil, 0, 0, false, classifyRevOpenErr(fErr)
		}
		return nil, 0, 0, false, corruptIndex(revNotRegularMsg)
	}
	parentFD, err = scanMultiLinkTxnLocksAndReopen(ctxErr, dbRealDir, parentFD, &preSt, &dbStat, &reserved, reopenParent)
	if err != nil {
		return nil, 0, 0, false, classifyRevOpenErr(err)
	}
	if isProcessLockedStatUnix(&preSt) || reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		return nil, 0, 0, false, corruptIndex(revNotRegularMsg)
	}
	verifyAfterOpen := func(postSt *unix.Stat_t) error {
		return verifyOpenedRevisionInDBUnix(ctxErr, dbDir, dbRealDir, &dbStat, &preSt, postSt)
	}
	f, _, openErr := openVerifiedLeafUnix(parentFD, base, filepath.Join(dbDir, relPath), &preSt, &reserved, false, verifyAfterOpen)
	if openErr != nil {
		return nil, 0, 0, false, classifyRevOpenErr(openErr)
	}
	return f, statU64(dbStat.Dev), statU64(dbStat.Ino), false, nil
}

type metadataDBPinContext struct {
	ctxErr    func() error
	dbDir     string
	dbRealDir string
	hasDB     bool
	dbStat    unix.Stat_t
}

func (m *metadataDBPinContext) verifyAfterOpen(viaSymlink bool, resolvedPath string, preSt, postSt *unix.Stat_t) error {
	if hook := metadataAfterOpenHook.Load(); hook != nil {
		(*hook)(resolvedPath)
	}
	if !dbDirStillMatches(m.dbDir, m.hasDB, &m.dbStat) {
		return errDBRootSwitched
	}
	if !m.hasDB {
		return nil
	}
	if !viaSymlink && preSt.Nlink == 1 && postSt.Nlink == 1 {
		return nil
	}
	// When skipping the private txn-dir enumeration for a single-link external
	// symlink, verify both that db/txn-protorevs and db/transactions are not
	// symlinks (inside rescanPostPinReserved) and that resolvedPath still pins
	// this exact single-link inode outside those directories.
	includeTxnLocks := preSt.Nlink > 1 || postSt.Nlink > 1
	if err := rescanPostPinReserved(m.ctxErr, m.dbRealDir, &m.dbStat, postSt, includeTxnLocks); err != nil {
		return err
	}
	if !includeTxnLocks {
		if err := verifyResolvedTargetStillPinned(m.dbRealDir, resolvedPath, postSt); err != nil {
			return err
		}
	}
	if !dbDirStillMatches(m.dbDir, m.hasDB, &m.dbStat) {
		return errDBRootSwitched
	}
	return nil
}

func classifyMetadataLeafErr(cleanName string, err error, retries int) (bool, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	if errors.Is(err, errDBRootSwitched) || errors.Is(err, errMetadataReplacedRetry) {
		return retries < winMetadataOpenRetries, errNotRegularMetadataFile
	}
	if isNoFollowRejectErr(err) || errors.Is(err, errNotRegularMetadataFile) || errors.Is(err, svn.ErrFSCorrupt) {
		return false, errNotRegularMetadataFile
	}
	return checkPlatformMetadataOpenError(cleanName, err, retries)
}

func lexicalInsideDBTxnDirs(dbRealDir, targetPath string) bool {
	if dbRealDir == "" || targetPath == "" {
		return false
	}
	rel, err := filepath.Rel(dbRealDir, filepath.Clean(targetPath))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return first == "txn-protorevs" || first == "transactions"
}

func checkResolvedMetadataTxnDirs(pinCtx *metadataDBPinContext, resolvedDir string, parentFD int, preSt *unix.Stat_t, reserved *reservedInodeSet) (int, error) {
	if !pinCtx.hasDB {
		return parentFD, nil
	}
	_ = unix.Close(parentFD)
	if preSt.Nlink > 1 {
		if tErr := scanTxnLocksIntoReserved(pinCtx.ctxErr, pinCtx.dbRealDir, &pinCtx.dbStat, reserved); tErr != nil {
			return -1, tErr
		}
		return openDirSearchUnix(resolvedDir)
	}
	if tDirErr := verifyTxnDirsNotSymlinks(pinCtx.dbRealDir, &pinCtx.dbStat); tDirErr != nil {
		return -1, tDirErr
	}
	return openDirSearchUnix(resolvedDir)
}

func openResolvedMetadataTarget(
	targetPath, cleanName string,
	viaSymlink bool,
	pinCtx *metadataDBPinContext,
	reserved *reservedInodeSet,
	retries int,
) (*os.File, os.FileInfo, bool, error) {
	// Reject direct lexical symlinks into db/txn-protorevs or db/transactions
	// before EvalSymlinks (e.g. db/current -> transactions/1-1.txn/rev-lock even
	// when 1-1.txn is itself a symlink). Multi-hop external symlink chains that
	// bounce outside db/ and back through an administrator-tampered .txn symlink
	// are an accepted risk when private transaction directories are not enumerated.
	if pinCtx.hasDB && lexicalInsideDBTxnDirs(pinCtx.dbRealDir, targetPath) {
		return nil, nil, false, errNotRegularMetadataFile
	}
	resolved, evalErr := filepath.EvalSymlinks(targetPath)
	if evalErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, evalErr, retries)
		return nil, nil, retry, finalErr
	}
	if pinCtx.hasDB && resolvedInsideDBTxnDirs(pinCtx.dbRealDir, resolved) {
		return nil, nil, false, errNotRegularMetadataFile
	}
	resolvedDir := filepath.Dir(resolved)
	parentFD, pErr := openDirSearchUnix(resolvedDir)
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
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	var prepErr error
	parentFD, prepErr = checkResolvedMetadataTxnDirs(pinCtx, resolvedDir, parentFD, &preSt, reserved)
	if prepErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, prepErr, retries)
		return nil, nil, retry, finalErr
	}
	if (pinCtx.hasDB && isProcessLockedStatUnix(&preSt)) || reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	verifyAfterOpen := func(postSt *unix.Stat_t) error {
		return pinCtx.verifyAfterOpen(viaSymlink, resolved, &preSt, postSt)
	}
	f, info, openErr := openVerifiedLeafUnix(parentFD, base, cleanName, &preSt, reserved, true, verifyAfterOpen)
	if openErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	return f, info, false, nil
}

func openMetadataInPinnedDB(
	pinCtx *metadataDBPinContext,
	dbFD int,
	reserved *reservedInodeSet,
	cleanName string,
	retries int,
) (*os.File, os.FileInfo, bool, error) {
	base := filepath.Base(cleanName)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(dbFD, base, &preSt); fErr != nil {
		_ = unix.Close(dbFD)
		retry, finalErr := classifyMetadataLeafErr(cleanName, fErr, retries)
		return nil, nil, retry, finalErr
	}
	if preSt.Mode&unix.S_IFMT == unix.S_IFLNK {
		_ = unix.Close(dbFD)
		linkTarget, lErr := os.Readlink(filepath.Join(pinCtx.dbRealDir, base))
		if lErr != nil {
			retry, finalErr := classifyMetadataLeafErr(cleanName, lErr, retries)
			return nil, nil, retry, finalErr
		}
		if !filepath.IsAbs(linkTarget) {
			linkTarget = filepath.Join(pinCtx.dbRealDir, linkTarget)
		}
		return openResolvedMetadataTarget(linkTarget, cleanName, true, pinCtx, reserved, retries)
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(dbFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	reopenParent := func() (int, error) {
		return reopenSameDBFD(pinCtx.dbRealDir, &pinCtx.dbStat, errNotRegularMetadataFile)
	}
	var scanErr error
	dbFD, scanErr = scanMultiLinkTxnLocksAndReopen(pinCtx.ctxErr, pinCtx.dbRealDir, dbFD, &preSt, &pinCtx.dbStat, reserved, reopenParent)
	if scanErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, scanErr, retries)
		return nil, nil, retry, finalErr
	}
	if isProcessLockedStatUnix(&preSt) || reserved.containsStat(&preSt) {
		_ = unix.Close(dbFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	verifyAfterOpen := func(postSt *unix.Stat_t) error {
		return pinCtx.verifyAfterOpen(false, "", &preSt, postSt)
	}
	f, info, openErr := openVerifiedLeafUnix(dbFD, base, cleanName, &preSt, reserved, true, verifyAfterOpen)
	if openErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	return f, info, false, nil
}

func externalMetadataViaSymlink(dbRealDir, cleanName string) bool {
	if dbRealDir == "" {
		return false
	}
	var st unix.Stat_t
	if waitLock(func() error { return unix.Lstat(cleanName, &st) }) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return true
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(cleanName))
	if err != nil {
		return true
	}
	return parentReal == dbRealDir || strings.HasPrefix(parentReal, dbRealDir+string(filepath.Separator))
}

func openVerifiedMetadataPlatformOnce(ctxErr func() error, dbDir, cleanName string, retries int) (*os.File, os.FileInfo, func() error, bool, error) {
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil {
		return nil, nil, nil, false, resErr
	}
	hasDB := dbFD >= 0
	pinCtx := metadataDBPinContext{
		ctxErr:    ctxErr,
		dbDir:     dbDir,
		dbRealDir: dbRealDir,
		hasDB:     hasDB,
		dbStat:    dbStat,
	}
	var (
		f     *os.File
		info  os.FileInfo
		retry bool
		err   error
	)
	if hasDB && filepath.Dir(cleanName) == filepath.Clean(dbDir) {
		f, info, retry, err = openMetadataInPinnedDB(&pinCtx, dbFD, &reserved, cleanName, retries)
	} else {
		if hasDB {
			_ = unix.Close(dbFD)
		}
		viaSymlink := externalMetadataViaSymlink(dbRealDir, cleanName)
		f, info, retry, err = openResolvedMetadataTarget(cleanName, cleanName, viaSymlink, &pinCtx, &reserved, retries)
	}
	if err != nil || retry || f == nil {
		return nil, nil, nil, retry, err
	}
	if dbDir == "" {
		return f, info, f.Close, false, nil
	}
	return f, info, func() error { return closeReaderPreservingProcessLocks(f) }, false, nil
}
