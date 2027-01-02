//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"weak"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	openRevFileFlags       = os.O_RDONLY | unix.O_NONBLOCK
	maxParkedRacedAliasFDs = 128
	maxParkedAliasedFiles  = 1024
)

var (
	errProcFSUnavailable     = errors.New("procfs fd reopen unavailable")
	errAliasQuarantineFull   = errors.New("posix lock alias quarantine capacity exhausted")
	errDBRootSwitched        = errors.New("repository db directory changed during open")
	errMetadataReplacedRetry = errors.New("metadata file replaced during open")
)

type parkedFDEntry struct {
	seq uint64
	fd  int
	dev uint64
	ino uint64
}

type parkedFileEntry struct {
	seq  uint64
	file *os.File
	dev  uint64
	ino  uint64
}

//nolint:gochecknoglobals // test hook injecting deterministic mutations between metadata pre-stat and openat
var metadataAfterPreStatHook func(cleanName string)

//nolint:gochecknoglobals // bounded quarantine reserving capacity before readable/cached opens and retaining aliased *os.File handles so neither close(2) nor GC finalizers drop POSIX F_SETLK locks
var racedAliasQuarantine struct {
	reclaimMu      sync.Mutex
	openScanMu     sync.RWMutex
	mu             sync.Mutex
	nextSeq        uint64
	parked         []parkedFDEntry
	parkedFiles    []parkedFileEntry
	quarantinedFDs map[int]struct{}
	ownReaderFDs   map[int]struct{}
	caches         []weak.Pointer[revFileCache]
	inFlight       int
	openRevSlots   int
}

func registerOwnReaderFilePlatform(f *os.File) {
	if f != nil {
		registerOwnReaderFD(int(f.Fd()))
	}
}

func registerOwnReaderFD(fd int) {
	racedAliasQuarantine.mu.Lock()
	if racedAliasQuarantine.ownReaderFDs == nil {
		racedAliasQuarantine.ownReaderFDs = make(map[int]struct{}, 16)
	}
	racedAliasQuarantine.ownReaderFDs[fd] = struct{}{}
	racedAliasQuarantine.mu.Unlock()
}

func closeOwnReaderFile(f *os.File) error {
	racedAliasQuarantine.openScanMu.RLock()
	unregisterOwnReaderFD(int(f.Fd()))
	err := f.Close()
	racedAliasQuarantine.openScanMu.RUnlock()
	return err //nolint:wrapcheck // caller wraps if needed
}

func unregisterOwnReaderFD(fd int) {
	racedAliasQuarantine.mu.Lock()
	delete(racedAliasQuarantine.ownReaderFDs, fd)
	racedAliasQuarantine.mu.Unlock()
}

func isQuarantinedOrOwnReaderFD(candFD, ignoreFD int) bool {
	if candFD < 0 || candFD == ignoreFD {
		return true
	}
	racedAliasQuarantine.mu.Lock()
	_, own := racedAliasQuarantine.ownReaderFDs[candFD]
	_, quar := racedAliasQuarantine.quarantinedFDs[candFD]
	racedAliasQuarantine.mu.Unlock()
	return own || quar
}

func externalFDMatchesStat(candFD, ignoreFD int, dev, ino uint64) bool {
	if isQuarantinedOrOwnReaderFD(candFD, ignoreFD) {
		return false
	}
	var st unix.Stat_t
	return unix.Fstat(candFD, &st) == nil && statU64(st.Dev) == dev && statU64(st.Ino) == ino
}

func inspectProcessFDDir(fdDir string, ignoreFD int, dev, ino uint64) (bool, bool, error) {
	racedAliasQuarantine.openScanMu.Lock()
	defer racedAliasQuarantine.openScanMu.Unlock()

	dirFD, err := waitOpenEINTR(func() (int, error) {
		return unix.Open(fdDir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		if isTooManyOpenFiles(err) {
			return false, false, err
		}
		return false, false, nil
	}
	dirFile := os.NewFile(uintptr(dirFD), fdDir)
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		if isTooManyOpenFiles(rErr) {
			return false, false, rErr //nolint:wrapcheck // caller inspects EMFILE/ENFILE directly
		}
		return false, false, nil
	}
	if !slices.Contains(names, strconv.Itoa(dirFD)) {
		return false, false, nil
	}
	for _, name := range names {
		candFD, pErr := strconv.Atoi(name)
		if pErr == nil && candFD != dirFD && externalFDMatchesStat(candFD, ignoreFD, dev, ino) {
			return true, true, nil
		}
	}
	return false, true, nil
}

//nolint:gochecknoglobals // overridable in tests to simulate chroots lacking both /proc/self/fd and /dev/fd
var processFDDirs = []string{"/proc/self/fd", "/dev/fd"}

func scanProcessFDDirs(ignoreFD int, dev, ino uint64) (bool, bool, error) {
	var lastEMFILE error
	for _, fdDir := range processFDDirs {
		matched, complete, fdErr := inspectProcessFDDir(fdDir, ignoreFD, dev, ino)
		if complete {
			return matched, true, nil
		}
		if fdErr != nil {
			lastEMFILE = fdErr
		}
	}
	return false, false, lastEMFILE
}

// checkExternalHolderForOpen inspects open descriptors in this process for an
// external handle on (dev, ino), propagating EMFILE/ENFILE so callers can
// reclaim idle cached descriptors and retry. When neither /proc/self/fd nor
// /dev/fd is mounted (e.g. a minimal chroot), open paths fall back to named
// reserved-lock checks and quarantine-slot-protected openPinnedLeafDirectUnix
// while close/reclaim paths remain fail-closed via processMayHoldLockOnInode.
func checkExternalHolderForOpen(ignoreFD int, dev, ino uint64) (bool, error) {
	if dev == 0 && ino == 0 {
		return true, nil
	}
	matched, complete, emfileErr := scanProcessFDDirs(ignoreFD, dev, ino)
	if complete {
		return matched, nil
	}
	if emfileErr != nil {
		return false, emfileErr
	}
	return false, nil
}

// processMayHoldLockOnInode reports whether the current process holds any open
// descriptor outside go-svn's own reader/quarantine tables that refers to
// (dev, ino), enumerating verified process descriptor directories first and
// failing closed on close/reclaim paths when complete inspection is unavailable.
//
// POSIX design boundary: IEEE Std 1003.1 fcntl(F_SETLK) binds advisory locks to
// (PID, inode) and provides no atomic "close-only-if-unlocked" syscall. All
// in-process go-svn lock operations coordinate through lockfile.go; as in
// Apache Subversion (libsvn_fs_fs) and SQLite, uncoordinated foreign code in
// the same OS process acquiring raw fcntl(F_SETLK) locks while concurrently
// relinking/renaming repository files across an in-flight close(2) syscall is
// outside what POSIX allows user space to close atomically.
func processMayHoldLockOnInode(ignoreFD int, dev, ino uint64) bool {
	if dev == 0 && ino == 0 {
		return true
	}
	matched, complete, emfileErr := scanProcessFDDirs(ignoreFD, dev, ino)
	return !complete || emfileErr != nil || matched
}

func canSafelyCloseQuarantinedFD(rawFD int, dev, ino uint64) bool {
	if rawFD < 0 || (dev == 0 && ino == 0) {
		return false
	}
	var st unix.Stat_t
	// Require Nlink == 0 BEFORE checking open descriptors: once an inode has
	// zero filesystem links, no caller (including raw open+fcntl callers) can
	// open a new descriptor to it between the descriptor scan and close(2).
	if waitLock(func() error { return unix.Fstat(rawFD, &st) }) != nil || st.Nlink != 0 {
		return false
	}
	return !processMayHoldLockOnInode(-1, dev, ino)
}

func reclaimUnlockedQuarantineFDs() bool {
	racedAliasQuarantine.reclaimMu.Lock()
	defer racedAliasQuarantine.reclaimMu.Unlock()

	racedAliasQuarantine.mu.Lock()
	snap := slices.Clone(racedAliasQuarantine.parked)
	racedAliasQuarantine.mu.Unlock()

	var reclaimSeqs []uint64
	for _, e := range snap {
		if canSafelyCloseQuarantinedFD(e.fd, e.dev, e.ino) {
			reclaimSeqs = append(reclaimSeqs, e.seq)
		}
	}
	if len(reclaimSeqs) == 0 {
		return false
	}
	reclaimSet := make(map[uint64]struct{}, len(reclaimSeqs))
	for _, seq := range reclaimSeqs {
		reclaimSet[seq] = struct{}{}
	}
	var toClose []int
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.parked = slices.DeleteFunc(racedAliasQuarantine.parked, func(e parkedFDEntry) bool {
		if _, ok := reclaimSet[e.seq]; ok {
			delete(racedAliasQuarantine.quarantinedFDs, e.fd)
			toClose = append(toClose, e.fd)
			return true
		}
		return false
	})
	racedAliasQuarantine.mu.Unlock()
	for _, fd := range toClose {
		_ = unix.Close(fd)
	}
	return len(toClose) > 0
}

func reclaimUnlockedQuarantineFiles() bool {
	racedAliasQuarantine.reclaimMu.Lock()
	defer racedAliasQuarantine.reclaimMu.Unlock()

	racedAliasQuarantine.mu.Lock()
	snap := slices.Clone(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()

	var reclaimSeqs []uint64
	for _, e := range snap {
		if e.file != nil && canSafelyCloseQuarantinedFD(int(e.file.Fd()), e.dev, e.ino) {
			reclaimSeqs = append(reclaimSeqs, e.seq)
		}
	}
	if len(reclaimSeqs) == 0 {
		return false
	}
	reclaimSet := make(map[uint64]struct{}, len(reclaimSeqs))
	for _, seq := range reclaimSeqs {
		reclaimSet[seq] = struct{}{}
	}
	var toClose []*os.File
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.parkedFiles = slices.DeleteFunc(racedAliasQuarantine.parkedFiles, func(e parkedFileEntry) bool {
		if _, ok := reclaimSet[e.seq]; ok {
			if e.file != nil {
				delete(racedAliasQuarantine.quarantinedFDs, int(e.file.Fd()))
				toClose = append(toClose, e.file)
			}
			return true
		}
		return false
	})
	racedAliasQuarantine.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
	return len(toClose) > 0
}

func registerRevFileCachePlatform(c *revFileCache) {
	if c == nil {
		return
	}
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.caches = slices.DeleteFunc(racedAliasQuarantine.caches, func(wp weak.Pointer[revFileCache]) bool {
		return wp.Value() == nil
	})
	racedAliasQuarantine.caches = append(racedAliasQuarantine.caches, weak.Make(c))
	racedAliasQuarantine.mu.Unlock()
}

func snapshotLiveRevCaches() []*revFileCache {
	racedAliasQuarantine.mu.Lock()
	defer racedAliasQuarantine.mu.Unlock()
	live := make([]*revFileCache, 0, len(racedAliasQuarantine.caches))
	racedAliasQuarantine.caches = slices.DeleteFunc(racedAliasQuarantine.caches, func(wp weak.Pointer[revFileCache]) bool {
		c := wp.Value()
		if c == nil {
			return true
		}
		live = append(live, c)
		return false
	})
	return live
}

func (c *revFileCache) popIdleVictim() *cachedRevFile {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range slices.Backward(c.entries) {
		if e.refs == 0 && !e.aliased {
			copy(c.entries[i:], c.entries[i+1:])
			c.entries[len(c.entries)-1] = nil
			c.entries = c.entries[:len(c.entries)-1]
			e.closed = true
			return e
		}
	}
	return nil
}

func reclaimOneIdleRevCacheSlot() bool {
	for _, c := range snapshotLiveRevCaches() {
		if victim := c.popIdleVictim(); victim != nil {
			_ = retireRevFileHandlePlatform(victim.dbDir, victim.key, victim.dbDev, victim.dbIno, victim.file, victim.aliased, victim.hasSlot)
			return true
		}
	}
	return false
}

func tryReserveRevRetentionSlotOnce() bool {
	racedAliasQuarantine.mu.Lock()
	defer racedAliasQuarantine.mu.Unlock()
	if len(racedAliasQuarantine.parkedFiles)+racedAliasQuarantine.openRevSlots >= maxParkedAliasedFiles {
		return false
	}
	racedAliasQuarantine.openRevSlots++
	return true
}

func reserveRevRetentionSlot() bool {
	if tryReserveRevRetentionSlotOnce() {
		return true
	}
	if reclaimUnlockedQuarantineFiles() && tryReserveRevRetentionSlotOnce() {
		return true
	}
	for reclaimOneIdleRevCacheSlot() {
		if tryReserveRevRetentionSlotOnce() {
			return true
		}
	}
	return false
}

func tryReserveAliasQuarantineOnce() bool {
	racedAliasQuarantine.mu.Lock()
	defer racedAliasQuarantine.mu.Unlock()
	if len(racedAliasQuarantine.parked)+racedAliasQuarantine.inFlight >= maxParkedRacedAliasFDs {
		return false
	}
	racedAliasQuarantine.inFlight++
	return true
}

func reserveAliasQuarantineSlot() bool {
	if tryReserveAliasQuarantineOnce() {
		return true
	}
	if reclaimUnlockedQuarantineFDs() {
		return tryReserveAliasQuarantineOnce()
	}
	return false
}

func releaseAliasQuarantineSlot() {
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.inFlight--
	racedAliasQuarantine.mu.Unlock()
}

func commitAliasQuarantineSlot(fd int, dev, ino uint64) {
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.inFlight--
	racedAliasQuarantine.nextSeq++
	seq := racedAliasQuarantine.nextSeq
	if racedAliasQuarantine.quarantinedFDs == nil {
		racedAliasQuarantine.quarantinedFDs = make(map[int]struct{}, 16)
	}
	racedAliasQuarantine.quarantinedFDs[fd] = struct{}{}
	racedAliasQuarantine.parked = append(racedAliasQuarantine.parked, parkedFDEntry{seq: seq, fd: fd, dev: dev, ino: ino})
	racedAliasQuarantine.mu.Unlock()
}

func releaseRevRetentionSlotPlatform(hasSlot bool) {
	if !hasSlot {
		return
	}
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.openRevSlots--
	racedAliasQuarantine.mu.Unlock()
}

func commitRevRetentionFile(f *os.File, dev, ino uint64, hasSlot bool) {
	rawFD := -1
	if f != nil {
		rawFD = int(f.Fd())
	}
	racedAliasQuarantine.mu.Lock()
	if hasSlot {
		racedAliasQuarantine.openRevSlots--
	}
	racedAliasQuarantine.nextSeq++
	seq := racedAliasQuarantine.nextSeq
	if rawFD >= 0 {
		delete(racedAliasQuarantine.ownReaderFDs, rawFD)
		if racedAliasQuarantine.quarantinedFDs == nil {
			racedAliasQuarantine.quarantinedFDs = make(map[int]struct{}, 16)
		}
		racedAliasQuarantine.quarantinedFDs[rawFD] = struct{}{}
	}
	racedAliasQuarantine.parkedFiles = append(racedAliasQuarantine.parkedFiles, parkedFileEntry{seq: seq, file: f, dev: dev, ino: ino})
	racedAliasQuarantine.mu.Unlock()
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

func (s *reservedInodeSet) addID(id unixFileID) {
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

func (s *reservedInodeSet) addStat(st *unix.Stat_t) {
	s.addID(unixFileID{dev: statU64(st.Dev), ino: statU64(st.Ino)})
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

func (s *reservedInodeSet) containsDevIno(dev, ino uint64) bool {
	return s.containsID(unixFileID{dev: dev, ino: ino})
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
		if errors.Is(lErr, os.ErrNotExist) {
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
	if errors.Is(stErr, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("inspect locks/write-lock: %w", stErr)
}

func recordProtorevLocksInDirFD(dbFD int, set *reservedInodeSet) error {
	fd, err := openatNoFollowModeEINTR(dbFD, "txn-protorevs", os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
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
			} else if !errors.Is(sErr, os.ErrNotExist) {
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
		if errors.Is(err, os.ErrNotExist) {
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
		if errors.Is(tErr, os.ErrNotExist) {
			return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
		}
		return -1, fmt.Errorf("open transactions directory: %w", tErr)
	}
	for _, txnName := range txnDirs {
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
			set.addStat(&lkSt)
		} else if !errors.Is(sErr, os.ErrNotExist) {
			_ = unix.Close(txnsFD)
			return -1, fmt.Errorf("inspect transactions/%s/rev-lock: %w", txnName, sErr)
		}
	}
	_ = unix.Close(txnsFD)
	return reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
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
			set.addStat(&st)
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		return fmt.Errorf("inspect %s: %w", name, err)
	}
	return recordLocksSubdirInDirFD(dbFD, set)
}

// openPinnedDBFixedReserved opens dbDir with a search-only descriptor and scans
// only the fixed direct lock and rep-cache paths (without enumerating
// txn-protorevs or transactions, so read-only principals with private 0700
// transaction directories can still open and read committed revisions).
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

// scanTxnLocksIntoReserved enumerates txn-protorevs/*.rev-lock and
// transactions/*.txn/rev-lock (keeping peak transient descriptors <= 2) when a
// candidate is alias-capable (symlink or Nlink > 1), failing closed on errors.
func scanTxnLocksIntoReserved(dbDir string, dbStat *unix.Stat_t, set *reservedInodeSet) error {
	if dbDir == "" {
		return nil
	}
	dbFD, err := reopenSameDBFD(dbDir, dbStat, svn.NewError(svn.ErrFSCorrupt, "repository db changed during scan"))
	if err != nil {
		return err
	}
	if pErr := recordProtorevLocksInDirFD(dbFD, set); pErr != nil {
		_ = unix.Close(dbFD)
		return pErr
	}
	txnDirs, lErr := listLegacyTxnDirsInDirFD(dbFD)
	_ = unix.Close(dbFD)
	if lErr != nil || len(txnDirs) == 0 {
		return lErr
	}
	finalFD, recErr := recordLegacyTxnLocksLowFD(dbDir, dbStat, txnDirs, set)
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
	if tErr := scanTxnLocksIntoReserved(dbRealDir, &dbStat, &reserved); tErr != nil {
		return true
	}
	return reserved.containsDevIno(statU64(entrySt.Dev), statU64(entrySt.Ino))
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
func stepFromDirFDNoFollow(curFD int, relDir string) (int, error) {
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
			return -1, svn.NewError(svn.ErrFSCorrupt, revNotRegularMsg)
		}
		nextFD, stepErr := openatNoFollowModeEINTR(curFD, seg, openNoFollowDirMode)
		_ = unix.Close(curFD)
		if stepErr != nil {
			if errors.Is(stepErr, os.ErrNotExist) || errors.Is(stepErr, os.ErrPermission) || isTooManyOpenFiles(stepErr) {
				return -1, stepErr
			}
			return -1, svn.Wrap(svn.ErrFSCorrupt, revNotRegularMsg, stepErr)
		}
		curFD = nextFD
	}
	return curFD, nil
}

func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)
}

func checkPinnedStat(postSt, preSt *unix.Stat_t, reserved *reservedInodeSet, retryOnReplace, hasVerifyAfterPin bool) error {
	if postSt.Mode&unix.S_IFMT != unix.S_IFREG || reserved.containsStat(postSt) {
		return errNotRegularMetadataFile
	}
	if postSt.Dev == preSt.Dev && postSt.Ino == preSt.Ino {
		if postSt.Nlink <= preSt.Nlink || hasVerifyAfterPin {
			return nil
		}
		return errNotRegularMetadataFile
	}
	if retryOnReplace {
		return errMetadataReplacedRetry
	}
	return errNotRegularMetadataFile
}

func statPinnedUnixFile(f *os.File, postSt *unix.Stat_t, hasSlot *bool) (*os.File, os.FileInfo, error) {
	slot := false
	if hasSlot != nil {
		slot = *hasSlot
	}
	dev, ino := statU64(postSt.Dev), statU64(postSt.Ino)
	info, statErr := f.Stat()
	if statErr != nil {
		commitRevRetentionFile(f, dev, ino, slot)
		if hasSlot != nil {
			*hasSlot = false
		}
		return nil, nil, statErr //nolint:wrapcheck // callers classify ErrPermission directly
	}
	if !info.Mode().IsRegular() {
		commitRevRetentionFile(f, dev, ino, slot)
		if hasSlot != nil {
			*hasSlot = false
		}
		return nil, nil, errNotRegularMetadataFile
	}
	return f, info, nil
}

func parkDirectPinErr(fd int, postSt *unix.Stat_t, pErr error) error {
	racedAliasQuarantine.openScanMu.RLock()
	unregisterOwnReaderFD(fd)
	commitAliasQuarantineSlot(fd, statU64(postSt.Dev), statU64(postSt.Ino))
	racedAliasQuarantine.openScanMu.RUnlock()
	return pErr
}

func verifyPinnedLeafStat(
	pinFD int,
	postSt, preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	retryOnReplace bool,
	verifyAfterPin func(*unix.Stat_t) error,
	hasSlot *bool,
) error {
	if pErr := checkPinnedStat(postSt, preSt, reserved, retryOnReplace, verifyAfterPin != nil); pErr != nil {
		if hasSlot == nil && errors.Is(pErr, errMetadataReplacedRetry) && processMayHoldLockOnInode(pinFD, statU64(postSt.Dev), statU64(postSt.Ino)) {
			return errNotRegularMetadataFile
		}
		return pErr
	}
	if hasSlot != nil && *hasSlot {
		held, hErr := checkExternalHolderForOpen(pinFD, statU64(postSt.Dev), statU64(postSt.Ino))
		if hErr != nil {
			return hErr
		}
		if held {
			return errMetadataReplacedRetry
		}
	}
	if verifyAfterPin != nil {
		return verifyAfterPin(postSt)
	}
	return nil
}

// openPinnedLeafDirectUnix reserves a quarantine slot before opening base
// read-only with O_NOFOLLOW inside parentFD; TOCTOU replacements are parked
// without calling close(2) and reclaimed once unlinked (Nlink == 0) with no
// external process descriptors remaining.
func openPinnedLeafDirectUnix(
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	retryOnReplace bool,
	verifyAfterPin func(*unix.Stat_t) error,
	hasSlot *bool,
) (*os.File, os.FileInfo, error) {
	if !reserveAliasQuarantineSlot() {
		_ = unix.Close(parentFD)
		return nil, nil, errAliasQuarantineFull
	}
	racedAliasQuarantine.openScanMu.RLock()
	fd, err := openatNoFollowModeEINTR(parentFD, base, openRevFileFlags)
	if err == nil {
		registerOwnReaderFD(fd)
	}
	racedAliasQuarantine.openScanMu.RUnlock()
	_ = unix.Close(parentFD)
	if err != nil {
		releaseAliasQuarantineSlot()
		return nil, nil, err
	}
	var postSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(fd, &postSt) }); fErr != nil {
		return nil, nil, parkDirectPinErr(fd, &unix.Stat_t{}, errNotRegularMetadataFile)
	}
	if vErr := verifyPinnedLeafStat(fd, &postSt, preSt, reserved, retryOnReplace, verifyAfterPin, hasSlot); vErr != nil {
		return nil, nil, parkDirectPinErr(fd, &postSt, vErr)
	}
	releaseAliasQuarantineSlot()
	f := os.NewFile(uintptr(fd), displayName)
	return statPinnedUnixFile(f, &postSt, hasSlot)
}

func lstatSingleLinkAtRelKey(dbRealDir, relKey string) (unix.Stat_t, bool) {
	if dbRealDir == "" || relKey == "" {
		return unix.Stat_t{}, false
	}
	cur := dbRealDir
	cleanRel := filepath.ToSlash(filepath.Clean(relKey))
	parts := strings.Split(cleanRel, "/")
	for i, seg := range parts {
		if !validSingleSegmentName(seg) {
			return unix.Stat_t{}, false
		}
		cur = filepath.Join(cur, seg)
		var st unix.Stat_t
		if waitLock(func() error { return unix.Lstat(cur, &st) }) != nil {
			return unix.Stat_t{}, false
		}
		if i < len(parts)-1 {
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				return unix.Stat_t{}, false
			}
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return unix.Stat_t{}, false
		}
		return st, true
	}
	return unix.Stat_t{}, false
}

func lookupRelKeyStatNoFollowFD(dbRealDir, relKey string) (unix.Stat_t, bool) {
	if dbRealDir == "" || relKey == "" {
		return unix.Stat_t{}, false
	}
	relDir := filepath.Dir(relKey)
	base := filepath.Base(relKey)
	for attempt := range 2 {
		dbFD, err := openDirSearchUnix(dbRealDir)
		if err != nil {
			if attempt == 0 && isTooManyOpenFiles(err) && reclaimOneIdleRevCacheSlot() {
				continue
			}
			return unix.Stat_t{}, false
		}
		parentFD, stepErr := stepFromDirFDNoFollow(dbFD, relDir)
		if stepErr != nil {
			if attempt == 0 && isTooManyOpenFiles(stepErr) && reclaimOneIdleRevCacheSlot() {
				continue
			}
			return unix.Stat_t{}, false
		}
		var st unix.Stat_t
		fErr := fstatatNoFollowChecked(parentFD, base, &st)
		_ = unix.Close(parentFD)
		if fErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			return unix.Stat_t{}, false
		}
		return st, true
	}
	return unix.Stat_t{}, false
}

func provablyUnaliasedSingleLinkRevClose(dbDir, relKey string, dbDev, dbIno uint64, liveSt *unix.Stat_t) bool {
	if liveSt.Nlink != 1 || dbDir == "" || relKey == "" || dbDev == 0 {
		return false
	}
	var curDBSt unix.Stat_t
	if waitLock(func() error { return unix.Stat(dbDir, &curDBSt) }) != nil {
		return false
	}
	if statU64(curDBSt.Dev) != dbDev || statU64(curDBSt.Ino) != dbIno {
		return false
	}
	st, ok := lstatSingleLinkAtRelKey(resolvePinnedDBPath(dbDir), relKey)
	return ok && st.Nlink == 1 && st.Dev == liveSt.Dev && st.Ino == liveSt.Ino
}

func provablyUnaliasedSingleLinkRevRevalidate(dbDir, relKey string, dbDev, dbIno uint64, liveSt *unix.Stat_t) bool {
	if liveSt.Nlink != 1 || dbDir == "" || relKey == "" || dbDev == 0 {
		return false
	}
	var curDBSt unix.Stat_t
	if waitLock(func() error { return unix.Stat(dbDir, &curDBSt) }) != nil {
		return false
	}
	if statU64(curDBSt.Dev) != dbDev || statU64(curDBSt.Ino) != dbIno {
		return false
	}
	st, ok := lookupRelKeyStatNoFollowFD(resolvePinnedDBPath(dbDir), relKey)
	return ok && st.Nlink == 1 && st.Dev == liveSt.Dev && st.Ino == liveSt.Ino
}

func dbStatDiffersFromExpected(dbStat *unix.Stat_t, wantDBDev, wantDBIno uint64) bool {
	return (wantDBDev != 0 || wantDBIno != 0) && (statU64(dbStat.Dev) != wantDBDev || statU64(dbStat.Ino) != wantDBIno)
}

func revFileCheckSlowUnix(dbRealDir, relKey string, entry *cachedRevFile, liveInfo os.FileInfo, liveSt *unix.Stat_t) (bool, bool) {
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil {
		return false, liveSt.Nlink > 1 || entry.dbDev != 0 || entry.dbIno != 0
	}
	if dbFD < 0 {
		return false, entry.dbDev != 0 || entry.dbIno != 0
	}
	if dbStatDiffersFromExpected(&dbStat, entry.dbDev, entry.dbIno) {
		_ = unix.Close(dbFD)
		return false, true
	}
	entryDev, entryIno := statU64(liveSt.Dev), statU64(liveSt.Ino)
	if reserved.containsDevIno(entryDev, entryIno) {
		_ = unix.Close(dbFD)
		return false, true
	}
	parentFD, err := stepFromDirFDNoFollow(dbFD, filepath.Dir(relKey))
	if err != nil {
		return false, false
	}
	var st unix.Stat_t
	stErr := fstatatNoFollowChecked(parentFD, filepath.Base(relKey), &st)
	_ = unix.Close(parentFD)
	if liveSt.Nlink >= 1 && (liveSt.Nlink > 1 || stErr != nil || st.Nlink > 1 || statU64(st.Dev) != entryDev || statU64(st.Ino) != entryIno) {
		if tErr := scanTxnLocksIntoReserved(dbRealDir, &dbStat, &reserved); tErr != nil || reserved.containsDevIno(entryDev, entryIno) {
			return false, true
		}
	}
	if stErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, false
	}
	if reserved.containsStat(&st) {
		return false, statU64(st.Dev) == entryDev && statU64(st.Ino) == entryIno
	}
	matches := statU64(st.Dev) == entryDev &&
		statU64(st.Ino) == entryIno &&
		st.Size == entry.size &&
		liveInfo.ModTime().Equal(entry.info.ModTime())
	return matches, false
}

func revFileCheckPlatform(dbDir, relKey string, entry *cachedRevFile) (bool, bool) {
	if entry == nil || entry.info == nil || entry.file == nil {
		return false, false
	}
	liveInfo, sErr := entry.file.Stat()
	if sErr != nil {
		return false, true
	}
	var liveSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(int(entry.file.Fd()), &liveSt) }); fErr != nil {
		return false, true
	}
	// Fast descriptor-confined O_NOFOLLOW path: when the open descriptor still
	// has Nlink == 1 inside the unchanged db directory and descriptor-relative
	// O_NOFOLLOW traversal at relKey resolves to that exact single-linked regular
	// inode, confinement is preserved and no other link can exist anywhere.
	if provablyUnaliasedSingleLinkRevRevalidate(dbDir, relKey, entry.dbDev, entry.dbIno, &liveSt) {
		matches := liveInfo.Size() == entry.size && liveInfo.ModTime().Equal(entry.info.ModTime())
		return matches, false
	}
	return revFileCheckSlowUnix(resolvePinnedDBPath(dbDir), relKey, entry, liveInfo, &liveSt)
}

func checkRevFileAliasesReservedUnix(dbDir string, wantDBDev, wantDBIno uint64, f *os.File) (bool, error) {
	var freshSt unix.Stat_t
	if fErr := waitLock(func() error { return unix.Fstat(int(f.Fd()), &freshSt) }); fErr != nil {
		return true, fErr
	}
	if processMayHoldLockOnInode(int(f.Fd()), statU64(freshSt.Dev), statU64(freshSt.Ino)) {
		return true, nil
	}
	if dbDir == "" {
		return wantDBDev != 0 || wantDBIno != 0, nil
	}
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, err := openPinnedDBFixedReserved(dbRealDir)
	if err != nil {
		return false, err
	}
	if dbFD < 0 {
		return wantDBDev != 0 || wantDBIno != 0, nil
	}
	_ = unix.Close(dbFD)
	if dbStatDiffersFromExpected(&dbStat, wantDBDev, wantDBIno) {
		return true, nil
	}
	if freshSt.Nlink >= 1 {
		if tErr := scanTxnLocksIntoReserved(dbRealDir, &dbStat, &reserved); tErr != nil {
			return false, tErr
		}
	}
	return reserved.containsStat(&freshSt), nil
}

func shouldRetainRevFileOnClose(dbDir, relKey string, dbDev, dbIno uint64, f *os.File, knownAliased bool) (bool, uint64, uint64) {
	var liveSt unix.Stat_t
	if waitLock(func() error { return unix.Fstat(int(f.Fd()), &liveSt) }) != nil {
		return true, 0, 0
	}
	dev, ino := statU64(liveSt.Dev), statU64(liveSt.Ino)
	if knownAliased || processMayHoldLockOnInode(int(f.Fd()), dev, ino) {
		return true, dev, ino
	}
	if provablyUnaliasedSingleLinkRevClose(dbDir, relKey, dbDev, dbIno, &liveSt) {
		return false, dev, ino
	}
	aliased, scanErr := checkRevFileAliasesReservedUnix(dbDir, dbDev, dbIno, f)
	return scanErr != nil || aliased, dev, ino
}

// retireRevFileHandlePlatform closes f when safe or retains it in the bounded
// quarantine when aliased to a repository lock or external process descriptor.
// Note: under POSIX fcntl(F_SETLK), uncoordinated foreign threads in the same
// OS process must not relink/lock repository inodes concurrently with close(2);
// see DESIGN.md §6.3 ("POSIX advisory-lock boundary").
func retireRevFileHandlePlatform(dbDir, relKey string, dbDev, dbIno uint64, f *os.File, knownAliased, hasSlot bool) error {
	if f == nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil
	}
	retain, dev, ino := shouldRetainRevFileOnClose(dbDir, relKey, dbDev, dbIno, f, knownAliased)
	if retain {
		commitRevRetentionFile(f, dev, ino, hasSlot)
		return nil
	}
	releaseRevRetentionSlotPlatform(hasSlot)
	return closeOwnReaderFile(f)
}

func provablyUnaliasedSingleLinkMetadata(dbDir, cleanName string, hasDB bool, dbDev, dbIno uint64, liveSt *unix.Stat_t) bool {
	if liveSt.Nlink != 1 || cleanName == "" {
		return false
	}
	var curSt unix.Stat_t
	if waitLock(func() error { return unix.Lstat(cleanName, &curSt) }) != nil {
		return false
	}
	if curSt.Mode&unix.S_IFMT != unix.S_IFREG || curSt.Nlink != 1 || curSt.Dev != liveSt.Dev || curSt.Ino != liveSt.Ino {
		return false
	}
	var curDBSt unix.Stat_t
	dbErr := waitLock(func() error { return unix.Stat(dbDir, &curDBSt) })
	if !hasDB {
		return errors.Is(dbErr, os.ErrNotExist) || errors.Is(dbErr, unix.ENOTDIR)
	}
	return dbErr == nil && statU64(curDBSt.Dev) == dbDev && statU64(curDBSt.Ino) == dbIno
}

func checkMetadataAliasesReservedUnix(dbDir string, hasDB bool, dbDev, dbIno uint64, f *os.File) bool {
	var freshSt unix.Stat_t
	if waitLock(func() error { return unix.Fstat(int(f.Fd()), &freshSt) }) != nil {
		return true
	}
	if processMayHoldLockOnInode(int(f.Fd()), statU64(freshSt.Dev), statU64(freshSt.Ino)) {
		return true
	}
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, err := openPinnedDBFixedReserved(dbRealDir)
	if err != nil {
		return true
	}
	if (dbFD >= 0) != hasDB {
		if dbFD >= 0 {
			_ = unix.Close(dbFD)
		}
		return true
	}
	if !hasDB {
		return false
	}
	_ = unix.Close(dbFD)
	if dbStatDiffersFromExpected(&dbStat, dbDev, dbIno) || reserved.containsStat(&freshSt) {
		return true
	}
	if freshSt.Nlink >= 1 {
		if scanTxnLocksIntoReserved(dbRealDir, &dbStat, &reserved) != nil {
			return true
		}
		return reserved.containsStat(&freshSt)
	}
	return false
}

func shouldRetainMetadataOnClose(dbDir, cleanName string, hasDB bool, dbDev, dbIno uint64, f *os.File) (bool, uint64, uint64) {
	var liveSt unix.Stat_t
	if waitLock(func() error { return unix.Fstat(int(f.Fd()), &liveSt) }) != nil {
		return true, 0, 0
	}
	dev, ino := statU64(liveSt.Dev), statU64(liveSt.Ino)
	if dbDir == "" {
		return false, dev, ino
	}
	if processMayHoldLockOnInode(int(f.Fd()), dev, ino) {
		return true, dev, ino
	}
	if provablyUnaliasedSingleLinkMetadata(dbDir, cleanName, hasDB, dbDev, dbIno, &liveSt) {
		return false, dev, ino
	}
	return checkMetadataAliasesReservedUnix(dbDir, hasDB, dbDev, dbIno, f), dev, ino
}

func retireMetadataHandleUnix(dbDir, cleanName string, hasDB bool, dbDev, dbIno uint64, f *os.File, hasSlot bool) error {
	if f == nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil
	}
	retain, dev, ino := shouldRetainMetadataOnClose(dbDir, cleanName, hasDB, dbDev, dbIno, f)
	if retain {
		commitRevRetentionFile(f, dev, ino, hasSlot)
		return nil
	}
	releaseRevRetentionSlotPlatform(hasSlot)
	return closeOwnReaderFile(f)
}

func openVerifiedLeafWithFallback(
	reopenParent func() (int, error),
	parentFD int,
	base, displayName string,
	preSt *unix.Stat_t,
	reserved *reservedInodeSet,
	retryOnReplace bool,
	verifyAfterPin func(*unix.Stat_t) error,
	hasSlot *bool,
) (*os.File, os.FileInfo, error) {
	f, info, err := openPinnedLeafReadOnly(parentFD, base, displayName, preSt, reserved, retryOnReplace, verifyAfterPin, hasSlot)
	if !errors.Is(err, errProcFSUnavailable) {
		return f, info, err
	}
	nextParentFD, pErr := reopenParent()
	if pErr != nil {
		return nil, nil, pErr
	}
	return openPinnedLeafDirectUnix(nextParentFD, base, displayName, preSt, reserved, retryOnReplace, verifyAfterPin, hasSlot)
}

func rescanPostPinReserved(dbRealDir string, dbStat, postSt *unix.Stat_t, includeTxnLocks bool) error {
	reDBFD, reStat, fresh, rErr := openPinnedDBFixedReserved(dbRealDir)
	if rErr != nil {
		return rErr
	}
	if reDBFD < 0 || reStat.Dev != dbStat.Dev || reStat.Ino != dbStat.Ino {
		if reDBFD >= 0 {
			_ = unix.Close(reDBFD)
		}
		return errDBRootSwitched
	}
	_ = unix.Close(reDBFD)
	if fresh.containsStat(postSt) {
		return errNotRegularMetadataFile
	}
	if includeTxnLocks {
		if tErr := scanTxnLocksIntoReserved(dbRealDir, dbStat, &fresh); tErr != nil {
			return tErr
		}
		if fresh.containsStat(postSt) {
			return errNotRegularMetadataFile
		}
	}
	return nil
}

func verifyPinnedRevisionInDB(dbDir, dbRealDir, relPath string, dbStat, preSt, postSt *unix.Stat_t) error {
	if preSt.Nlink == 1 && postSt.Nlink == 1 && postSt.Dev == preSt.Dev && postSt.Ino == preSt.Ino {
		if provablyUnaliasedSingleLinkRevClose(dbDir, relPath, statU64(dbStat.Dev), statU64(dbStat.Ino), postSt) {
			return nil
		}
	}
	return rescanPostPinReserved(dbRealDir, dbStat, postSt, preSt.Nlink > 1 || postSt.Nlink > 1 || postSt.Dev != preSt.Dev || postSt.Ino != preSt.Ino)
}

func scanMultiLinkTxnLocksAndReopen(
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
	if err := scanTxnLocksIntoReserved(dbRealDir, dbStat, reserved); err != nil {
		return -1, err
	}
	return reopenParent()
}

const revNotRegularMsg = "revision file is not a regular file"

func classifyRevOpenErr(err error) error {
	if isNoFollowRejectErr(err) || errors.Is(err, errNotRegularMetadataFile) || errors.Is(err, errDBRootSwitched) || errors.Is(err, svn.ErrFSCorrupt) {
		return corruptIndex(revNotRegularMsg)
	}
	return err
}

func openRevisionPlatformOnce(dbDir, relPath string, retries int) (*os.File, uint64, uint64, bool, bool, error) {
	if !reserveRevRetentionSlot() {
		return nil, 0, 0, false, false, errAliasQuarantineFull
	}
	hasSlot := true
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil || dbFD < 0 {
		releaseRevRetentionSlotPlatform(hasSlot)
		if resErr != nil {
			return nil, 0, 0, false, false, resErr
		}
		return nil, 0, 0, false, false, os.ErrNotExist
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
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, 0, 0, false, false, classifyRevOpenErr(err)
	}
	base := filepath.Base(relPath)
	var preSt unix.Stat_t
	if fErr := fstatatNoFollowChecked(parentFD, base, &preSt); fErr != nil || preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(parentFD)
		releaseRevRetentionSlotPlatform(hasSlot)
		if fErr != nil {
			return nil, 0, 0, false, false, classifyRevOpenErr(fErr)
		}
		return nil, 0, 0, false, false, corruptIndex(revNotRegularMsg)
	}
	parentFD, err = scanMultiLinkTxnLocksAndReopen(dbRealDir, parentFD, &preSt, &dbStat, &reserved, reopenParent)
	if err != nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, 0, 0, false, false, classifyRevOpenErr(err)
	}
	held, hErr := checkExternalHolderForOpen(-1, statU64(preSt.Dev), statU64(preSt.Ino))
	if hErr != nil {
		_ = unix.Close(parentFD)
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, 0, 0, false, false, classifyRevOpenErr(hErr)
	}
	if held {
		_ = unix.Close(parentFD)
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, 0, 0, false, retries < winMetadataOpenRetries, corruptIndex(revNotRegularMsg)
	}
	if reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, 0, 0, false, false, corruptIndex(revNotRegularMsg)
	}
	fullPath := filepath.Join(dbDir, relPath)
	verifyAfterPin := func(postSt *unix.Stat_t) error {
		return verifyPinnedRevisionInDB(dbDir, dbRealDir, relPath, &dbStat, &preSt, postSt)
	}
	f, _, openErr := openVerifiedLeafWithFallback(reopenParent, parentFD, base, fullPath, &preSt, &reserved, false, verifyAfterPin, &hasSlot)
	if openErr != nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		if errors.Is(openErr, errMetadataReplacedRetry) {
			return nil, 0, 0, false, retries < winMetadataOpenRetries, corruptIndex(revNotRegularMsg)
		}
		return nil, 0, 0, false, false, classifyRevOpenErr(openErr)
	}
	return f, statU64(dbStat.Dev), statU64(dbStat.Ino), hasSlot, false, nil
}

type metadataDBPinContext struct {
	dbDir     string
	dbRealDir string
	hasDB     bool
	dbStat    unix.Stat_t
}

func (m *metadataDBPinContext) verifyAfterPin(cleanName string, viaSymlink bool, preSt, postSt *unix.Stat_t) error {
	if !dbDirStillMatches(m.dbDir, m.hasDB, &m.dbStat) {
		return errDBRootSwitched
	}
	if !m.hasDB {
		return nil
	}
	if !viaSymlink && preSt.Nlink == 1 && postSt.Nlink == 1 {
		if provablyUnaliasedSingleLinkMetadata(m.dbDir, cleanName, true, statU64(m.dbStat.Dev), statU64(m.dbStat.Ino), postSt) {
			return nil
		}
	}
	return rescanPostPinReserved(m.dbRealDir, &m.dbStat, postSt, true)
}

func classifyMetadataLeafErr(cleanName string, err error, retries int) (bool, error) {
	if errors.Is(err, errDBRootSwitched) || errors.Is(err, errMetadataReplacedRetry) {
		return retries < winMetadataOpenRetries, errNotRegularMetadataFile
	}
	if isNoFollowRejectErr(err) || errors.Is(err, errNotRegularMetadataFile) || errors.Is(err, svn.ErrFSCorrupt) {
		return false, errNotRegularMetadataFile
	}
	return checkPlatformMetadataOpenError(cleanName, err, retries)
}

func openResolvedMetadataTarget(
	targetPath, cleanName string,
	viaSymlink bool,
	pinCtx *metadataDBPinContext,
	reserved *reservedInodeSet,
	hasSlot *bool,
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
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	if pinCtx.hasDB && (viaSymlink || preSt.Nlink > 1) {
		_ = unix.Close(parentFD)
		if tErr := scanTxnLocksIntoReserved(pinCtx.dbRealDir, &pinCtx.dbStat, reserved); tErr != nil {
			retry, finalErr := classifyMetadataLeafErr(cleanName, tErr, retries)
			return nil, nil, retry, finalErr
		}
		var reopenErr error
		parentFD, reopenErr = reopenParent()
		if reopenErr != nil {
			retry, finalErr := classifyMetadataLeafErr(cleanName, reopenErr, retries)
			return nil, nil, retry, finalErr
		}
	}
	if pinCtx.hasDB {
		held, hErr := checkExternalHolderForOpen(-1, statU64(preSt.Dev), statU64(preSt.Ino))
		if hErr != nil {
			_ = unix.Close(parentFD)
			retry, finalErr := classifyMetadataLeafErr(cleanName, hErr, retries)
			return nil, nil, retry, finalErr
		}
		if held {
			_ = unix.Close(parentFD)
			return nil, nil, retries < winMetadataOpenRetries, errNotRegularMetadataFile
		}
	}
	if reserved.containsStat(&preSt) {
		_ = unix.Close(parentFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	if hook := metadataAfterPreStatHook; hook != nil {
		hook(cleanName)
	}
	verifyAfterPin := func(postSt *unix.Stat_t) error {
		return pinCtx.verifyAfterPin(cleanName, viaSymlink, &preSt, postSt)
	}
	f, info, openErr := openVerifiedLeafWithFallback(reopenParent, parentFD, base, cleanName, &preSt, reserved, true, verifyAfterPin, hasSlot)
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
	hasSlot *bool,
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
		linkTarget, lErr := os.Readlink(filepath.Join(pinCtx.dbRealDir, base))
		if lErr != nil {
			retry, finalErr := classifyMetadataLeafErr(cleanName, lErr, retries)
			return nil, nil, retry, finalErr
		}
		if !filepath.IsAbs(linkTarget) {
			linkTarget = filepath.Join(pinCtx.dbRealDir, linkTarget)
		}
		return openResolvedMetadataTarget(linkTarget, cleanName, true, pinCtx, reserved, hasSlot, retries)
	}
	if preSt.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(dbFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	reopenParent := func() (int, error) {
		return reopenSameDBFD(pinCtx.dbRealDir, &pinCtx.dbStat, errNotRegularMetadataFile)
	}
	var scanErr error
	dbFD, scanErr = scanMultiLinkTxnLocksAndReopen(pinCtx.dbRealDir, dbFD, &preSt, &pinCtx.dbStat, reserved, reopenParent)
	if scanErr != nil {
		retry, finalErr := classifyMetadataLeafErr(cleanName, scanErr, retries)
		return nil, nil, retry, finalErr
	}
	held, hErr := checkExternalHolderForOpen(-1, statU64(preSt.Dev), statU64(preSt.Ino))
	if hErr != nil {
		_ = unix.Close(dbFD)
		retry, finalErr := classifyMetadataLeafErr(cleanName, hErr, retries)
		return nil, nil, retry, finalErr
	}
	if held {
		_ = unix.Close(dbFD)
		return nil, nil, retries < winMetadataOpenRetries, errNotRegularMetadataFile
	}
	if reserved.containsStat(&preSt) {
		_ = unix.Close(dbFD)
		return nil, nil, false, errNotRegularMetadataFile
	}
	if hook := metadataAfterPreStatHook; hook != nil {
		hook(cleanName)
	}
	verifyAfterPin := func(postSt *unix.Stat_t) error {
		return pinCtx.verifyAfterPin(cleanName, false, &preSt, postSt)
	}
	f, info, openErr := openVerifiedLeafWithFallback(reopenParent, dbFD, base, cleanName, &preSt, reserved, true, verifyAfterPin, hasSlot)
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

func externalMetadataViaSymlink(dbRealDir, cleanName string) bool {
	if dbRealDir == "" {
		return false
	}
	var st unix.Stat_t
	if waitLock(func() error { return unix.Lstat(cleanName, &st) }) != nil {
		return true
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return true
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(cleanName))
	if err != nil {
		return true
	}
	return parentReal == dbRealDir || strings.HasPrefix(parentReal, dbRealDir+string(filepath.Separator))
}

func wrapMetadataOpenResult(
	dbDir, cleanName string,
	hasDB bool,
	dbStat *unix.Stat_t,
	f *os.File,
	info os.FileInfo,
	hasSlot bool,
	retry bool,
	err error,
) (*os.File, os.FileInfo, func() error, bool, error) {
	if err != nil || retry || f == nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, nil, nil, retry, err
	}
	if dbDir == "" {
		racedAliasQuarantine.openScanMu.RLock()
		unregisterOwnReaderFD(int(f.Fd()))
		racedAliasQuarantine.openScanMu.RUnlock()
		releaseRevRetentionSlotPlatform(hasSlot)
		return f, info, f.Close, false, nil
	}
	var dbDev, dbIno uint64
	if hasDB {
		dbDev, dbIno = statU64(dbStat.Dev), statU64(dbStat.Ino)
	}
	closeFn := func() error {
		return retireMetadataHandleUnix(dbDir, cleanName, hasDB, dbDev, dbIno, f, hasSlot)
	}
	return f, info, closeFn, false, nil
}

func openVerifiedMetadataPlatformOnce(dbDir, cleanName string, retries int) (*os.File, os.FileInfo, func() error, bool, error) {
	hasSlot := false
	if dbDir != "" {
		if !reserveRevRetentionSlot() {
			return nil, nil, nil, false, errAliasQuarantineFull
		}
		hasSlot = true
	}
	dbRealDir := resolvePinnedDBPath(dbDir)
	dbFD, dbStat, reserved, resErr := openPinnedDBFixedReserved(dbRealDir)
	if resErr != nil {
		releaseRevRetentionSlotPlatform(hasSlot)
		return nil, nil, nil, false, resErr
	}
	hasDB := dbFD >= 0
	pinCtx := metadataDBPinContext{
		dbDir:     dbDir,
		dbRealDir: dbRealDir,
		hasDB:     hasDB,
		dbStat:    dbStat,
	}
	if hasDB && filepath.Dir(cleanName) == filepath.Clean(dbDir) {
		f, info, retry, err := openMetadataInPinnedDB(&pinCtx, dbFD, &reserved, cleanName, &hasSlot, retries)
		return wrapMetadataOpenResult(dbDir, cleanName, true, &dbStat, f, info, hasSlot, retry, err)
	}
	if hasDB {
		_ = unix.Close(dbFD)
	}
	viaSymlink := externalMetadataViaSymlink(dbRealDir, cleanName)
	f, info, retry, err := openResolvedMetadataTarget(cleanName, cleanName, viaSymlink, &pinCtx, &reserved, &hasSlot, retries)
	return wrapMetadataOpenResult(dbDir, cleanName, hasDB, &dbStat, f, info, hasSlot, retry, err)
}
