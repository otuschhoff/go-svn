//go:build !gosvn_no_modernc && !js && !wasip1

package fsfs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // Register default pure-Go SQLite driver unless built with gosvn_no_modernc.
	"modernc.org/sqlite/vfs"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	sqlitePendingByte      = 0x40000000
	sqliteReservedByte     = sqlitePendingByte + 1
	sqliteSharedFirstByte  = sqlitePendingByte + 2
	sqliteSharedSize       = 510
	sqliteHeaderProbeBytes = 20
	sqliteHeaderVersionWAL = 2
)

//nolint:gochecknoglobals // per-repository VFS registry and test race-window hook for db/rep-cache.db
var (
	repCacheVFSRegistryMu sync.Mutex
	repCacheVFSByDBID     = make(map[string]*repCacheRootVFS)
	repCacheVFSByPath     = make(map[string]*repCacheRootVFS)
	repCacheVFSTestHook   func(cleanName string, isMainDB bool) func()
)

func activeRepCacheVFSForRepo(canonDir string) *repCacheRootVFS {
	repCacheVFSRegistryMu.Lock()
	defer repCacheVFSRegistryMu.Unlock()
	return repCacheVFSByPath[canonDir]
}

func classifyRepCacheConnectErr(path string, connectErr error) error {
	cleanPath := filepath.Clean(path)
	dir, base := filepath.Dir(cleanPath), filepath.Base(cleanPath)
	inst := activeRepCacheVFSForRepo(dir)
	if inst == nil {
		return fmt.Errorf("connect representation cache %s: %w", path, connectErr)
	}
	inst.mu.Lock()
	existing := inst.dbs[cleanPath]
	if existing != nil {
		existing.refs++
	}
	inst.mu.Unlock()
	if existing != nil {
		verifyErr := inst.verifyExistingMainDB(dir, base, existing.f)
		_ = inst.releaseMainDB(existing)
		if errors.Is(verifyErr, svn.ErrFSCorrupt) {
			return errors.Join(verifyErr, connectErr)
		}
	}
	return fmt.Errorf("connect representation cache %s: %w", path, connectErr)
}

// registerRepCacheTarget binds each physical <repo>/db directory to its own
// dedicated modernc.org/sqlite/vfs registration for built-in "sqlite"
// connections so a crafted super-journal in repository A cannot reference
// repository B's db directory; custom database/sql drivers accept only plain
// file: URIs without modernc's ?vfs= parameter (see OpenOptions.RepCacheDriver).
func registerRepCacheTarget(u *url.URL, driverName, canonDir, dbID string, dirInfo os.FileInfo) (string, func() error, error) {
	if driverName != defaultSQLiteDriverName {
		return "driver:" + driverName, func() error { return nil }, nil
	}
	inst, err := acquireRepoVFS(canonDir, dbID, dirInfo)
	if err != nil {
		return "", func() error { return nil }, err
	}
	u.RawQuery = "vfs=" + inst.vfsName
	var relMu sync.Mutex
	decremented := false
	closed := false
	release := func() error {
		relMu.Lock()
		defer relMu.Unlock()
		if closed {
			return nil
		}
		var relErr error
		if !decremented {
			decremented = true
			relErr = releaseRepoVFS(inst)
		} else {
			relErr = retryCloseIdleRepoVFS(inst)
		}
		if relErr == nil {
			closed = true
		}
		return relErr
	}
	return "vfs:modernc", release, nil
}

// hasWALRepCacheLocked inspects rep-cache.db's 20-byte SQLite header and -wal
// sidecar under os.OpenRoot while the caller holds modeEntry.initMu (before any
// SQLite connection opens on canonDir, so closing the probe fd cannot touch
// active F_SETLK locks).
func hasWALRepCacheLocked(canonDir string, wantDirInfo os.FileInfo) (bool, error) {
	if inst := activeRepCacheVFSForRepo(canonDir); inst != nil {
		cleanDB := filepath.Join(canonDir, "rep-cache.db")
		inst.mu.Lock()
		alreadyOpen := inst.dbs[cleanDB] != nil
		inst.mu.Unlock()
		if alreadyOpen {
			return false, nil
		}
	}
	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		return false, fmt.Errorf("open rep-cache db root: %w", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if wantDirInfo != nil {
		curInfo, statErr := dbRoot.Stat(".")
		if statErr != nil || !os.SameFile(wantDirInfo, curInfo) {
			return false, svn.NewError(svn.ErrFSCorrupt, "rep-cache db directory changed during initialization")
		}
	}
	if walInfo, walErr := dbRoot.Lstat("rep-cache.db-wal"); walErr == nil {
		if walInfo.Mode()&os.ModeSymlink != 0 || !walInfo.Mode().IsRegular() {
			return false, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
		}
		return true, nil
	} else if !errors.Is(walErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat rep-cache.db-wal: %w", walErr)
	}
	dbInfo, dbStatErr := dbRoot.Lstat("rep-cache.db")
	if dbStatErr != nil {
		return false, fmt.Errorf("stat rep-cache.db: %w", dbStatErr)
	}
	f, openErr := openExistingRepCacheEntry(dbRoot, "rep-cache.db", dbInfo, os.O_RDONLY, 0)
	if openErr != nil {
		return false, openErr
	}
	var hdr [sqliteHeaderProbeBytes]byte
	n, readErr := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return false, fmt.Errorf("read rep-cache.db header: %w", readErr)
	}
	if n == sqliteHeaderProbeBytes && (hdr[18] == sqliteHeaderVersionWAL || hdr[19] == sqliteHeaderVersionWAL) {
		return true, nil
	}
	return false, nil
}

// migrateWALRepCacheLocked converts a pre-existing WAL-mode rep-cache.db to
// Subversion's TRUNCATE journal mode through the confined VFS using
// locking_mode=EXCLUSIVE in the DSN (required by modernc.org/sqlite/vfs to open
// a WAL database without -shm shared memory) before normal locking_mode=NORMAL
// connections open. Caller holds modeEntry.initMu.
func migrateWALRepCacheLocked(ctx context.Context, baseURL url.URL, driverName, canonDir string, wantDirInfo os.FileInfo) error {
	if driverName != defaultSQLiteDriverName {
		return nil
	}
	isWAL, err := hasWALRepCacheLocked(canonDir, wantDirInfo)
	if err != nil || !isWAL {
		return err
	}
	walURL := baseURL
	walURL.RawQuery = baseURL.RawQuery + "&_pragma=busy_timeout(10000)&_pragma=locking_mode(EXCLUSIVE)"
	migDB, err := sql.Open(defaultSQLiteDriverName, walURL.String())
	if err != nil {
		return fmt.Errorf("open WAL representation cache for migration: %w", err)
	}
	migDB.SetMaxOpenConns(1)
	_, execErr := migDB.ExecContext(ctx, `PRAGMA journal_mode=TRUNCATE;`)
	closeErr := migDB.Close()
	if execErr != nil {
		return fmt.Errorf("migrate WAL representation cache to TRUNCATE: %w", execErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close migrated representation cache: %w", closeErr)
	}
	return nil
}

func acquireRepoVFS(canonDir, dbID string, dirInfo os.FileInfo) (*repCacheRootVFS, error) {
	// Pin the "vfs:modernc" mode reservation (and its initMu) for the full
	// registered lifetime of inst, including when releaseRepoVFS retains inst
	// at regRefs == 0 on vfs.ErrInUse. Acquire outside repCacheVFSRegistryMu so
	// repCacheModeMu and repCacheVFSRegistryMu never nest.
	_, unpinMode, err := acquireRepCacheMode(dbID, "vfs:modernc")
	if err != nil {
		return nil, err
	}
	repCacheVFSRegistryMu.Lock()
	if byPath := repCacheVFSByPath[canonDir]; byPath != nil && (byPath.dbID != dbID || !os.SameFile(byPath.dirInfo, dirInfo)) {
		repCacheVFSRegistryMu.Unlock()
		unpinMode()
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache db directory replaced while in use")
	}
	if existing := repCacheVFSByDBID[dbID]; existing != nil {
		if existing.canonDir != canonDir || !os.SameFile(existing.dirInfo, dirInfo) {
			repCacheVFSRegistryMu.Unlock()
			unpinMode()
			return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache db directory identity changed while in use")
		}
		existing.regRefs++
		repCacheVFSRegistryMu.Unlock()
		unpinMode()
		return existing, nil
	}
	inst := &repCacheRootVFS{
		canonDir:          canonDir,
		dbID:              dbID,
		dirInfo:           dirInfo,
		regRefs:           1,
		releasePinnedMode: unpinMode,
		dbs:               make(map[string]*repCacheHostDB),
		opening:           make(map[string]chan struct{}),
	}
	vfsName, vfsHandle, err := vfs.Register(inst)
	if err != nil {
		repCacheVFSRegistryMu.Unlock()
		unpinMode()
		return nil, fmt.Errorf("register confined rep-cache SQLite VFS: %w", err)
	}
	inst.vfsName = vfsName
	inst.vfsHandle = vfsHandle
	repCacheVFSByDBID[dbID] = inst
	repCacheVFSByPath[canonDir] = inst
	repCacheVFSRegistryMu.Unlock()
	return inst, nil
}

func releaseRepoVFS(inst *repCacheRootVFS) error {
	repCacheVFSRegistryMu.Lock()
	if inst.regRefs > 0 {
		inst.regRefs--
	}
	if inst.regRefs > 0 {
		repCacheVFSRegistryMu.Unlock()
		return nil
	}
	return closeIdleRepoVFSLocked(inst)
}

func retryCloseIdleRepoVFS(inst *repCacheRootVFS) error {
	repCacheVFSRegistryMu.Lock()
	if inst.regRefs > 0 || repCacheVFSByDBID[inst.dbID] != inst {
		repCacheVFSRegistryMu.Unlock()
		return nil
	}
	return closeIdleRepoVFSLocked(inst)
}

// closeIdleRepoVFSLocked requires repCacheVFSRegistryMu held and always unlocks it.
func closeIdleRepoVFSLocked(inst *repCacheRootVFS) error {
	// Close the VFS before removing registry entries or unpinning mode; if an
	// open SQLite handle causes vfs.FS.Close to return vfs.ErrInUse, retain
	// inst and its "vfs:modernc" mode reservation so custom-driver opens stay
	// blocked and built-in opens reuse the same VFS and initMu.
	if err := inst.vfsHandle.Close(); err != nil {
		repCacheVFSRegistryMu.Unlock()
		return fmt.Errorf("close rep-cache SQLite VFS %s: %w", inst.vfsName, err)
	}
	if repCacheVFSByDBID[inst.dbID] == inst {
		delete(repCacheVFSByDBID, inst.dbID)
	}
	if repCacheVFSByPath[inst.canonDir] == inst {
		delete(repCacheVFSByPath, inst.canonDir)
	}
	unpinMode := inst.releasePinnedMode
	inst.releasePinnedMode = nil
	repCacheVFSRegistryMu.Unlock()
	if unpinMode != nil {
		unpinMode()
	}
	return nil
}

func validRepCacheFileBase(base string) bool {
	return base == "rep-cache.db" || strings.HasPrefix(base, "rep-cache.db-")
}

func normalizeSQLiteURIPath(name string) string {
	// SQLite's sqlite3ParseUri leaves the third slash of "file:///D:/..." on zFile
	// for xFullPathname to strip (matching os_win.c:winFullPathname).
	if len(name) >= 3 && (name[0] == '/' || name[0] == '\\') &&
		((name[1] >= 'A' && name[1] <= 'Z') || (name[1] >= 'a' && name[1] <= 'z')) &&
		name[2] == ':' {
		return name[1:]
	}
	return name
}

func splitConfinedRepCachePath(name string) (string, string, error) {
	cleanName := filepath.Clean(normalizeSQLiteURIPath(name))
	base := filepath.Base(cleanName)
	if !validRepCacheFileBase(base) {
		return "", "", svn.NewError(svn.ErrFSCorrupt, "invalid rep-cache VFS target "+base)
	}
	return filepath.Dir(cleanName), base, nil
}

type repCacheHostDB struct {
	name        string
	f           *os.File
	extraPins   []*os.File
	refs        int
	locker      bool
	quarantined bool
}

type repCacheRootVFS struct {
	canonDir          string
	dbID              string
	dirInfo           os.FileInfo
	vfsName           string
	vfsHandle         *vfs.FS
	regRefs           int
	releasePinnedMode func()

	mu      sync.Mutex
	dbs     map[string]*repCacheHostDB
	opening map[string]chan struct{}
}

func (v *repCacheRootVFS) resolveAllowedTarget(name string) (string, string, error) {
	rawDir, base, err := splitConfinedRepCachePath(name)
	if err != nil {
		return "", "", err
	}
	canonDir, err := canonicalizeRepCacheDir(rawDir)
	if err != nil {
		return "", "", err
	}
	if canonDir != v.canonDir {
		return "", "", svn.NewError(svn.ErrFSCorrupt, "rep-cache VFS path escapes repository db directory")
	}
	return canonDir, base, nil
}

// openVerifiedAllowedRoot opens v.canonDir via os.OpenRoot and verifies via
// fstatat(".") on that open root descriptor that its physical directory
// identity still matches v.dirInfo, defeating post-validation <repo>/db
// directory-rename/symlink swaps.
func (v *repCacheRootVFS) openVerifiedAllowedRoot(dir string) (*os.Root, error) {
	if dir != v.canonDir || v.dirInfo == nil {
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache VFS path escapes repository db directory")
	}
	dbRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open rep-cache db root: %w", err)
	}
	curInfo, statErr := dbRoot.Stat(".")
	if statErr != nil || !os.SameFile(v.dirInfo, curInfo) {
		_ = dbRoot.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache db directory changed during open")
	}
	return dbRoot, nil
}

func (v *repCacheRootVFS) openInRepCacheRoot(dir, base string, flag int) (*os.File, error) {
	dbRoot, err := v.openVerifiedAllowedRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dbRoot.Close() }()
	perm := os.FileMode(txnTempFileMode)
	if cur, curErr := dbRoot.Stat("current"); curErr == nil {
		perm = cur.Mode().Perm()
		if perm != 0 {
			perm |= 0o200
		}
	}
	for range 2 {
		st, stErr := dbRoot.Lstat(base)
		if stErr == nil {
			return openExistingRepCacheEntry(dbRoot, base, st, flag, perm)
		}
		if !errors.Is(stErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", base, stErr)
		}
		if flag&os.O_CREATE == 0 {
			return nil, fmt.Errorf("open %s: %w", base, stErr)
		}
		// Always include O_EXCL when creating so neither Unix nor Windows follows
		// an in-root symlink (e.g. rep-cache.db-journal -> current) planted after Lstat.
		f, openErr := dbRoot.OpenFile(base, flag|os.O_EXCL|repCacheOpenExtraFlags, perm)
		if errors.Is(openErr, os.ErrExist) && flag&os.O_EXCL == 0 {
			continue
		}
		if openErr != nil {
			return nil, fmt.Errorf("open %s: %w", base, openErr)
		}
		return verifyOpenedRepCacheHandle(f, base, nil)
	}
	return nil, svn.NewError(svn.ErrFSCorrupt, "concurrent replacement of "+base)
}

func openExistingRepCacheEntry(dbRoot *os.Root, base string, lstatInfo os.FileInfo, flag int, _ os.FileMode) (*os.File, error) {
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	if flag&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL {
		return nil, fmt.Errorf("open %s: %w", base, os.ErrExist)
	}
	accessMode := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	f, openErr := openNoFollowInRoot(dbRoot, base, accessMode)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
		}
		return nil, fmt.Errorf("open %s: %w", base, openErr)
	}
	return verifyOpenedRepCacheHandle(f, base, lstatInfo)
}

func verifyOpenedRepCacheHandle(f *os.File, base string, lstatInfo os.FileInfo) (*os.File, error) {
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat open %s: %w", base, statErr)
	}
	if !info.Mode().IsRegular() || (lstatInfo != nil && !os.SameFile(lstatInfo, info)) {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	return f, nil
}

// verifyExistingMainDB checks that dir still resolves to the authorized dbRoot
// and that base on disk still refers to the exact file backing existing f
// without opening a second database descriptor (preserving POSIX F_SETLK locks).
func (v *repCacheRootVFS) verifyExistingMainDB(dir, base string, f *os.File) error {
	dbRoot, err := v.openVerifiedAllowedRoot(dir)
	if err != nil {
		return err
	}
	onDiskInfo, lstatErr := dbRoot.Lstat(base)
	_ = dbRoot.Close()
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is missing")
		}
		return fmt.Errorf("stat %s: %w", base, lstatErr)
	}
	if onDiskInfo.Mode()&os.ModeSymlink != 0 || !onDiskInfo.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	openInfo, fstatErr := f.Stat()
	if fstatErr != nil {
		return fmt.Errorf("stat open %s: %w", base, fstatErr)
	}
	if !os.SameFile(onDiskInfo, openInfo) {
		return svn.NewError(svn.ErrFSCorrupt, "rep-cache.db changed while open")
	}
	return nil
}

// acquireMainDB serializes initial descriptor creation and final descriptor
// close per cleanName via v.opening so concurrent opens never open or close a
// duplicate descriptor while POSIX process-owned F_SETLK locks are active.
func (v *repCacheRootVFS) acquireMainDB(cleanName, dir, base string, openFlags int) (*repCacheHostDB, error) {
	exclCreate := openFlags&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL
	v.mu.Lock()
	for {
		if waitCh := v.opening[cleanName]; waitCh != nil {
			v.mu.Unlock()
			<-waitCh
			v.mu.Lock()
			continue
		}
		if existing := v.dbs[cleanName]; existing != nil {
			if existing.quarantined {
				v.mu.Unlock()
				return nil, errors.New("rep-cache database lock state is quarantined pending descriptor close")
			}
			if exclCreate {
				v.mu.Unlock()
				return nil, fmt.Errorf("open %s: %w", base, os.ErrExist)
			}
			existing.refs++
			v.mu.Unlock()
			if err := v.verifyExistingMainDB(dir, base, existing.f); err != nil {
				return nil, errors.Join(err, v.releaseMainDB(existing))
			}
			return existing, nil
		}
		waitCh := make(chan struct{})
		v.opening[cleanName] = waitCh
		v.mu.Unlock()

		f, err := v.openInRepCacheRoot(dir, base, os.O_RDWR|openFlags)

		v.mu.Lock()
		delete(v.opening, cleanName)
		if err != nil {
			close(waitCh)
			v.mu.Unlock()
			return nil, err
		}
		d := &repCacheHostDB{name: cleanName, f: f, refs: 1}
		v.dbs[cleanName] = d
		close(waitCh)
		v.mu.Unlock()
		return d, nil
	}
}

func (v *repCacheRootVFS) releaseMainDB(d *repCacheHostDB) error {
	v.mu.Lock()
	d.refs--
	if d.refs > 0 {
		v.mu.Unlock()
		return nil
	}
	// Block concurrent acquireMainDB callers via v.opening until d.f.Close()
	// completes so closing the retiring descriptor cannot release POSIX F_SETLK
	// locks placed on a newly opened descriptor for the same database.
	closeCh := make(chan struct{})
	v.opening[d.name] = closeCh
	extraPins := d.extraPins
	d.extraPins = nil
	delete(v.dbs, d.name)
	v.mu.Unlock()

	closeErr := d.f.Close()
	for _, pin := range extraPins {
		if pErr := pin.Close(); pErr != nil && closeErr == nil {
			closeErr = pErr
		}
	}

	v.mu.Lock()
	delete(v.opening, d.name)
	close(closeCh)
	v.mu.Unlock()

	if closeErr != nil {
		return fmt.Errorf("close rep-cache handle: %w", closeErr)
	}
	return nil
}

// closeRetainedDBHandle transfers f to the active repCacheHostDB's extraPins
// when f aliases an open rep-cache.db inode so closing f cannot release active
// SQLite POSIX F_SETLK record locks while any connection holds the database;
// otherwise it closes f under the rep-cache opening barrier.
func closeRetainedDBHandle(dbDir string, f *os.File) error {
	fInfo, statErr := f.Stat()
	canonDir, dirErr := canonicalizeRepCacheDir(dbDir)
	inst := (*repCacheRootVFS)(nil)
	if statErr == nil && dirErr == nil {
		inst = activeRepCacheVFSForRepo(canonDir)
	}
	if inst == nil {
		if err := f.Close(); err != nil {
			return fmt.Errorf("close retained db handle: %w", err)
		}
		return nil
	}
	cleanDB := filepath.Join(canonDir, "rep-cache.db")
	inst.mu.Lock()
	for waitCh := inst.opening[cleanDB]; waitCh != nil; waitCh = inst.opening[cleanDB] {
		inst.mu.Unlock()
		<-waitCh
		inst.mu.Lock()
	}
	if existing := inst.dbs[cleanDB]; existing != nil {
		if exInfo, exErr := existing.f.Stat(); exErr == nil && os.SameFile(fInfo, exInfo) {
			existing.extraPins = append(existing.extraPins, f)
			inst.mu.Unlock()
			return nil
		}
	}
	closeCh := make(chan struct{})
	inst.opening[cleanDB] = closeCh
	inst.mu.Unlock()

	closeErr := f.Close()

	inst.mu.Lock()
	delete(inst.opening, cleanDB)
	close(closeCh)
	inst.mu.Unlock()

	if closeErr != nil {
		return fmt.Errorf("close retained db handle: %w", closeErr)
	}
	return nil
}

func (v *repCacheRootVFS) finishLockerClose(d *repCacheHostDB, unlockErr error) error {
	v.mu.Lock()
	if unlockErr != nil {
		// Leave d.locker = true and quarantine d until all references release and
		// d.f.Close() clears OS locks at the kernel level (see vfs.Locker contract).
		d.quarantined = true
	} else {
		d.locker = false
	}
	v.mu.Unlock()
	return errors.Join(unlockErr, v.releaseMainDB(d))
}

//nolint:ireturn // required by modernc.org/sqlite/vfs.VFS
func (v *repCacheRootVFS) Open(name string, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return nil, 0, err
	}
	cleanName := filepath.Join(dir, base)
	if hook := repCacheVFSTestHook; hook != nil {
		if restore := hook(cleanName, flags&vfs.OpenMainDB != 0); restore != nil {
			defer restore()
		}
	}
	var createFlags int
	if flags&vfs.OpenCreate != 0 {
		createFlags |= os.O_CREATE
	}
	if flags&vfs.OpenExclusive != 0 {
		createFlags |= os.O_EXCL
	}
	if flags&vfs.OpenMainDB != 0 {
		d, dbErr := v.acquireMainDB(cleanName, dir, base, createFlags)
		if dbErr != nil {
			return nil, 0, dbErr
		}
		return &repCacheVFSFile{v: v, d: d, f: d.f}, flags, nil
	}
	flag := os.O_RDWR | createFlags
	if flags&vfs.OpenReadOnly != 0 {
		flag = os.O_RDONLY | createFlags
	}
	f, openErr := v.openInRepCacheRoot(dir, base, flag)
	if openErr != nil {
		return nil, 0, openErr
	}
	var deleteDir, deleteBase string
	if flags&vfs.OpenDeleteOnClose != 0 {
		deleteDir, deleteBase = dir, base
	}
	return &repCacheVFSFile{v: v, f: f, deleteDir: deleteDir, deleteBase: deleteBase}, flags, nil
}

func (v *repCacheRootVFS) Delete(name string, syncDir bool) error {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return err
	}
	dbRoot, err := v.openVerifiedAllowedRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	if remErr := dbRoot.Remove(base); remErr != nil {
		return fmt.Errorf("remove %s: %w", base, remErr)
	}
	if syncDir {
		return syncRepCacheRootDir(dbRoot)
	}
	return nil
}

func (v *repCacheRootVFS) Access(name string, _ vfs.AccessFlag) (bool, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return false, err
	}
	dbRoot, err := v.openVerifiedAllowedRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	info, statErr := dbRoot.Lstat(base)
	_ = dbRoot.Close()
	if errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("stat %s: %w", base, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	return true, nil
}

func (v *repCacheRootVFS) FullPathname(name string) (string, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, base), nil
}

//nolint:ireturn // required by modernc.org/sqlite/vfs.LockOpener
func (v *repCacheRootVFS) OpenLock(name string) (vfs.Locker, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return nil, err
	}
	cleanName := filepath.Join(dir, base)
	d, err := v.acquireMainDB(cleanName, dir, base, 0)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	if d.locker || d.quarantined {
		v.mu.Unlock()
		return nil, errors.Join(errors.New("rep-cache database lock already open in this VFS"), v.releaseMainDB(d))
	}
	d.locker = true
	v.mu.Unlock()
	return newPlatformRepCacheLocker(v, d), nil
}

type repCacheVFSFile struct {
	v          *repCacheRootVFS
	d          *repCacheHostDB
	f          *os.File
	deleteDir  string
	deleteBase string
}

func (f *repCacheVFSFile) ReadAt(p []byte, off int64) (int, error) {
	return f.f.ReadAt(p, off) //nolint:wrapcheck // vfs.File contract inspects io.EOF directly
}

func (f *repCacheVFSFile) WriteAt(p []byte, off int64) (int, error) {
	return f.f.WriteAt(p, off) //nolint:wrapcheck // vfs.File contract maps WriteAt errors
}

func (f *repCacheVFSFile) Truncate(size int64) error {
	return f.f.Truncate(size) //nolint:wrapcheck // vfs.File contract
}

func (f *repCacheVFSFile) Sync(vfs.SyncFlag) error {
	return syncFile(f.f)
}

func (f *repCacheVFSFile) Size() (int64, error) {
	info, err := f.f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat rep-cache file: %w", err)
	}
	return info.Size(), nil
}

func (f *repCacheVFSFile) Close() error {
	if f.d != nil {
		return f.v.releaseMainDB(f.d)
	}
	closeErr := f.f.Close()
	if f.deleteBase != "" {
		if dbRoot, rErr := f.v.openVerifiedAllowedRoot(f.deleteDir); rErr == nil {
			_ = dbRoot.Remove(f.deleteBase)
			_ = dbRoot.Close()
		}
	}
	if closeErr != nil {
		return fmt.Errorf("close rep-cache sidecar: %w", closeErr)
	}
	return nil
}

// nonBusyLockErr wraps err without exposing vfs.ErrBusy to errors.Is so
// modernc.org/sqlite/vfs treats partial lock-transition or rollback failures as
// unknown-state I/O errors (triggering Unlock(LockNone) recovery) rather than
// clean contention refusals.
func nonBusyLockErr(op string, err error) error {
	if errors.Is(err, vfs.ErrBusy) {
		return errors.New(op + ": lock busy during rollback")
	}
	return fmt.Errorf("%s: %w", op, err)
}

type sqliteRangeProbe struct {
	lockFn   func(exclusive bool, offset, length uint32) error
	unlockFn func(offset, length uint32) error
	closeFn  func() error
}

// sqliteRangeLockState implements SQLite's 5-state byte-range locking protocol
// (os_win.c winLock/winUnlock) over explicit per-handle lockFn/unlockFn
// primitives where kernel locks do not coalesce across shared/exclusive modes.
// Every acquired range is recorded before the next fallible operation and
// cleared only after unlockFn succeeds so Unlock(LockNone) / Close can always
// retry releasing any remaining kernel locks. CheckReserved probes via a
// short-lived handle closed on every exit path so a failed probe release never
// strands sqliteReservedByte on the retained database handle.
type sqliteRangeLockState struct {
	lockFn      func(exclusive bool, offset, length uint32) error
	unlockFn    func(offset, length uint32) error
	openProbeFn func() (sqliteRangeProbe, error)
	shared      bool
	reserved    bool
	pending     bool
	exclusive   bool
}

func (l *sqliteRangeLockState) Lock(level vfs.LockLevel) error {
	switch level {
	case vfs.LockNone:
		return nil
	case vfs.LockShared:
		return l.lockShared()
	case vfs.LockReserved:
		if l.reserved || l.pending || l.exclusive {
			return nil
		}
		if err := l.lockFn(true, sqliteReservedByte, 1); err != nil {
			return err
		}
		l.reserved = true
		return nil
	case vfs.LockPending:
		if l.pending || l.exclusive {
			return nil
		}
		if err := l.lockFn(true, sqlitePendingByte, 1); err != nil {
			return err
		}
		l.pending = true
		return nil
	case vfs.LockExclusive:
		if l.exclusive {
			return nil
		}
		return l.upgradeExclusive()
	default:
		return fmt.Errorf("unsupported SQLite lock level %d", level)
	}
}

func (l *sqliteRangeLockState) lockShared() error {
	if l.shared || l.exclusive {
		return nil
	}
	if err := l.lockFn(false, sqlitePendingByte, 1); err != nil {
		return err
	}
	l.pending = true
	err := l.lockFn(false, sqliteSharedFirstByte, sqliteSharedSize)
	if err == nil {
		l.shared = true
	}
	if uerr := l.unlockFn(sqlitePendingByte, 1); uerr != nil {
		return nonBusyLockErr("release temporary pending rep-cache lock", uerr)
	}
	l.pending = false
	return err
}

func (l *sqliteRangeLockState) releaseTempPending(took bool) error {
	if !took {
		return nil
	}
	if err := l.unlockFn(sqlitePendingByte, 1); err != nil {
		return nonBusyLockErr("release temporary pending rep-cache lock", err)
	}
	l.pending = false
	return nil
}

func (l *sqliteRangeLockState) upgradeExclusive() error {
	tookTempPending := false
	if !l.pending {
		if err := l.lockFn(true, sqlitePendingByte, 1); err != nil {
			return err
		}
		l.pending = true
		tookTempPending = true
	}
	if l.shared {
		if err := l.unlockFn(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			return errors.Join(nonBusyLockErr("release shared rep-cache lock for exclusive upgrade", err), l.releaseTempPending(tookTempPending))
		}
		l.shared = false
	}
	err := l.lockFn(true, sqliteSharedFirstByte, sqliteSharedSize)
	if err == nil {
		l.exclusive = true
		return nil
	}
	var cleanupErr error
	if rErr := l.lockFn(false, sqliteSharedFirstByte, sqliteSharedSize); rErr == nil {
		l.shared = true
	} else {
		cleanupErr = nonBusyLockErr("restore shared rep-cache lock", rErr)
	}
	cleanupErr = errors.Join(cleanupErr, l.releaseTempPending(tookTempPending))
	if cleanupErr != nil {
		return cleanupErr
	}
	return err
}

func (l *sqliteRangeLockState) Unlock(level vfs.LockLevel) error {
	if level == vfs.LockNone {
		return l.unlockAll()
	}
	if l.exclusive {
		if err := l.unlockFn(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			return nonBusyLockErr("release exclusive rep-cache lock", err)
		}
		l.exclusive = false
		if err := l.lockFn(false, sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			return nonBusyLockErr("downgrade exclusive rep-cache lock to shared", err)
		}
		l.shared = true
	}
	if l.pending {
		if err := l.unlockFn(sqlitePendingByte, 1); err != nil {
			return nonBusyLockErr("release pending rep-cache lock", err)
		}
		l.pending = false
	}
	if l.reserved {
		if err := l.unlockFn(sqliteReservedByte, 1); err != nil {
			return nonBusyLockErr("release reserved rep-cache lock", err)
		}
		l.reserved = false
	}
	return nil
}

func (l *sqliteRangeLockState) unlockAll() error {
	var firstErr error
	if l.exclusive {
		if err := l.unlockFn(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.exclusive = false
		}
	}
	if l.shared {
		if err := l.unlockFn(sqliteSharedFirstByte, sqliteSharedSize); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.shared = false
		}
	}
	if l.pending {
		if err := l.unlockFn(sqlitePendingByte, 1); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.pending = false
		}
	}
	if l.reserved {
		if err := l.unlockFn(sqliteReservedByte, 1); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else {
			l.reserved = false
		}
	}
	return firstErr
}

func (l *sqliteRangeLockState) CheckReserved() (bool, error) {
	if l.reserved || l.pending || l.exclusive {
		return false, nil
	}
	probe, err := l.openProbeFn()
	if err != nil {
		return false, err
	}
	lockErr := probe.lockFn(true, sqliteReservedByte, 1)
	var unlockErr error
	if lockErr == nil {
		unlockErr = probe.unlockFn(sqliteReservedByte, 1)
	}
	// Closing the disposable probe handle releases any per-handle Windows
	// LockFileEx range lock at the kernel level even if unlockFn failed, so
	// modernc's reserved() adapter returning SQLITE_IOERR_CHECKRESERVEDLOCK
	// without marking lockState unsure cannot strand sqliteReservedByte.
	closeErr := probe.closeFn()
	if errors.Is(lockErr, vfs.ErrBusy) {
		return true, nil
	}
	if lockErr != nil {
		return false, lockErr
	}
	if err = errors.Join(unlockErr, closeErr); err != nil {
		return false, nonBusyLockErr("release probed reserved rep-cache lock", err)
	}
	return false, nil
}
