package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	emptySHA1Hex            = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	repCompareChunkLen      = 32 << 10
	defaultSQLiteDriverName = "sqlite"
	repCacheSchemaV1        = "1"
	repCacheSchemaV2        = "2"
)

type repCompareScratch struct {
	a, b [repCompareChunkLen]byte
}

//nolint:gochecknoglobals // reusable 64 KiB buffer pair avoiding heap escape in compareRepContents
var repComparePool = sync.Pool{
	New: func() any { return new(repCompareScratch) },
}

func lstatRegularInRoot(targetRoot *os.Root, relName string) (os.FileInfo, bool, error) {
	info, err := targetRoot.Lstat(relName)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", relName, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	return info, true, nil
}

func checkRepCacheSidecarsInRoot(targetRoot *os.Root, relName string) error {
	for _, suffix := range [...]string{"-journal", "-wal", "-shm"} {
		if _, _, err := lstatRegularInRoot(targetRoot, relName+suffix); err != nil {
			return err
		}
	}
	return nil
}

func verifyRepCacheFilesInRoot(path string) (os.FileInfo, error) {
	cleanPath := filepath.Clean(path)
	targetRoot, err := os.OpenRoot(filepath.Dir(cleanPath))
	if err != nil {
		return nil, fmt.Errorf("open rep-cache parent root: %w", err)
	}
	defer func() { _ = targetRoot.Close() }()
	relName := filepath.Base(cleanPath)
	info, exists, err := lstatRegularInRoot(targetRoot, relName)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is missing")
	}
	if err := checkRepCacheSidecarsInRoot(targetRoot, relName); err != nil {
		return nil, err
	}
	return info, nil
}

//nolint:gochecknoglobals // process-wide guard preventing mixed SQLite VFS/custom-driver and creation-fd F_SETLK clobbering
var (
	repCacheModeMu                sync.Mutex
	repCacheActiveModes           = make(map[string]*activeRepCacheMode)
	repCacheCreateCloseWindowHook func() func()
	repCacheAfterOpenDirRootHook  func()
	repCacheAfterRegisterVFSHook  func()
)

type activeRepCacheMode struct {
	initMu sync.Mutex
	mode   string
	refs   int
}

func acquireRepCacheMode(dbID, mode string) (*activeRepCacheMode, func(), error) {
	repCacheModeMu.Lock()
	defer repCacheModeMu.Unlock()
	cur := repCacheActiveModes[dbID]
	if cur != nil && cur.mode != mode {
		return nil, nil, svn.NewError(svn.ErrSQLiteError, fmt.Sprintf("conflicting representation cache driver modes (%s vs %s) on repository", cur.mode, mode))
	}
	if cur == nil {
		cur = &activeRepCacheMode{mode: mode}
		repCacheActiveModes[dbID] = cur
	}
	cur.refs++
	return cur, sync.OnceFunc(func() {
		repCacheModeMu.Lock()
		cur.refs--
		if cur.refs <= 0 && repCacheActiveModes[dbID] == cur {
			delete(repCacheActiveModes, dbID)
		}
		repCacheModeMu.Unlock()
	}), nil
}

func canonicalizeRepCacheDir(dir string) (string, error) {
	abs, err := filepath.Abs(normalizeSQLiteURIPath(dir))
	if err != nil {
		return "", fmt.Errorf("resolve rep-cache directory %q: %w", dir, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

type repCacheConnector struct {
	drv       driver.Driver
	inner     driver.Connector
	dsn       string
	path      string
	initMu    *sync.Mutex
	onCloseFn func() error
}

func newRepCacheConnector(driverName, dsn, path string, initMu *sync.Mutex, onCloseFn func() error) (*repCacheConnector, error) {
	probe, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("resolve representation cache driver %q: %w", driverName, err)
	}
	drv := probe.Driver()
	_ = probe.Close()
	c := &repCacheConnector{drv: drv, dsn: dsn, path: path, initMu: initMu, onCloseFn: onCloseFn}
	if dctx, ok := drv.(driver.DriverContext); ok {
		inner, connErr := dctx.OpenConnector(dsn)
		if connErr != nil {
			return nil, fmt.Errorf("open representation cache connector %s: %w", path, connErr)
		}
		c.inner = inner
	}
	return c, nil
}

func (c *repCacheConnector) Driver() driver.Driver { return c.drv }

func (c *repCacheConnector) Close() error {
	var closeErr error
	if closer, ok := c.inner.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			closeErr = fmt.Errorf("close representation cache connector: %w", err)
		}
	}
	if c.onCloseFn != nil {
		closeErr = errors.Join(closeErr, c.onCloseFn())
	}
	return closeErr
}

func (c *repCacheConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.initMu != nil {
		c.initMu.Lock()
		defer c.initMu.Unlock()
	}
	beforeInfo, err := verifyRepCacheFilesInRoot(c.path)
	if err != nil {
		return nil, err
	}
	var conn driver.Conn
	if c.inner != nil {
		conn, err = c.inner.Connect(ctx)
	} else {
		conn, err = c.drv.Open(c.dsn)
	}
	if err != nil {
		return nil, classifyRepCacheConnectErr(c.path, err)
	}
	afterInfo, verifyErr := verifyRepCacheFilesInRoot(c.path)
	if verifyErr != nil {
		_ = conn.Close()
		return nil, verifyErr
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		_ = conn.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db changed during open")
	}
	return conn, nil
}

func lstatRegularCurrentPerm(root *os.Root) (os.FileMode, error) {
	current, err := root.Lstat("current")
	if err != nil {
		return 0, fmt.Errorf("stat current: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.Mode().IsRegular() {
		return 0, svn.NewError(svn.ErrFSCorrupt, "db/current is not a regular file")
	}
	return current.Mode().Perm(), nil
}

func readCurrentPermFromRoots(dir string, sameDir bool, targetRoot *os.Root) (os.FileMode, error) {
	if sameDir {
		return lstatRegularCurrentPerm(targetRoot)
	}
	dbRoot, err := os.OpenRoot(dir)
	if err != nil {
		return 0, fmt.Errorf("open repository db root: %w", err)
	}
	perm, statErr := lstatRegularCurrentPerm(dbRoot)
	_ = dbRoot.Close()
	return perm, statErr
}

func ensureRepCacheFile(dir, path string) error {
	return ensureRepCacheFileInVerifiedRoot(dir, path, nil)
}

func ensureRepCacheFileInVerifiedRoot(dir, path string, wantDirInfo os.FileInfo) error {
	cleanPath := filepath.Clean(path)
	parentDir := filepath.Dir(cleanPath)
	targetRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return fmt.Errorf("open rep-cache parent root: %w", err)
	}
	defer func() { _ = targetRoot.Close() }()
	sameDir := filepath.Clean(dir) == parentDir
	if wantDirInfo != nil && sameDir {
		curDirInfo, statErr := targetRoot.Stat(".")
		if statErr != nil || !os.SameFile(wantDirInfo, curDirInfo) {
			return svn.NewError(svn.ErrFSCorrupt, "rep-cache db directory changed during initialization")
		}
	}
	relName := filepath.Base(cleanPath)
	_, exists, err := lstatRegularInRoot(targetRoot, relName)
	if err != nil {
		return err
	}
	if err = checkRepCacheSidecarsInRoot(targetRoot, relName); err != nil {
		return err
	}
	if exists {
		return nil
	}
	perm, err := readCurrentPermFromRoots(dir, sameDir, targetRoot)
	if err != nil {
		return err
	}
	if perm != 0 {
		// rep-cache.db is a mutable SQLite database opened O_RDWR immediately
		// after creation; ensure owner-write even if db/current was marked 0444,
		// without widening group/other bits or overriding an explicit 0000 mode.
		perm |= 0o200
	}
	f, err := targetRoot.OpenFile(relName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if errors.Is(err, os.ErrExist) {
		_, _, checkErr := lstatRegularInRoot(targetRoot, relName)
		return checkErr
	}
	if err != nil {
		return fmt.Errorf("create rep-cache.db: %w", err)
	}
	chmodErr := f.Chmod(perm)
	var afterClose func()
	if hook := repCacheCreateCloseWindowHook; hook != nil {
		afterClose = hook()
	}
	closeErr := f.Close()
	if afterClose != nil {
		afterClose()
	}
	if chmodErr != nil {
		_ = targetRoot.Remove(relName)
		return fmt.Errorf("chmod rep-cache.db: %w", chmodErr)
	}
	if closeErr != nil {
		_ = targetRoot.Remove(relName)
		return fmt.Errorf("close rep-cache.db: %w", closeErr)
	}
	return nil
}

func statRepCacheDirIdentity(canonDir string) (os.FileInfo, string, error) {
	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		return nil, "", fmt.Errorf("open rep-cache db root: %w", err)
	}
	if hook := repCacheAfterOpenDirRootHook; hook != nil {
		hook()
	}
	dirInfo, dbID, statErr := statDirHandleIdentity(canonDir, dbRoot)
	_ = dbRoot.Close()
	if statErr != nil {
		return nil, "", fmt.Errorf("stat rep-cache db root: %w", statErr)
	}
	return dirInfo, dbID, nil
}

func resolveRepCacheDriver(name string) (string, error) {
	if name == "" {
		name = defaultSQLiteDriverName
	}
	if !slices.Contains(sql.Drivers(), name) {
		return "", svn.NewError(svn.ErrSQLiteError, fmt.Sprintf("SQLite driver %q for rep-cache.db is not registered", name))
	}
	return name, nil
}

// openConfinedRepCacheDB wires the os.OpenRoot-backed SQLite VFS when using the
// built-in modernc "sqlite" driver; for caller-supplied custom database/sql
// drivers or -tags gosvn_no_modernc builds (where driver.Driver takes only a
// DSN string), repCacheConnector enforces best-effort pre/post os.OpenRoot.Lstat
// and os.SameFile checks around Connect and before BeginTx.
func openConfinedRepCacheDB(ctx context.Context, driverName, rawDir string) (*sql.DB, string, error) {
	canonDir, err := canonicalizeRepCacheDir(rawDir)
	if err != nil {
		return nil, "", err
	}
	dirInfo, dbID, err := statRepCacheDirIdentity(canonDir)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(canonDir, "rep-cache.db")
	name := filepath.ToSlash(path)
	if name[0] != '/' {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name}
	modeTag, releaseVFS, err := registerRepCacheTarget(&u, driverName, canonDir, dbID, dirInfo)
	if err != nil {
		return nil, "", err
	}
	if hook := repCacheAfterRegisterVFSHook; hook != nil {
		hook()
	}
	modeEntry, releaseMode, err := acquireRepCacheMode(dbID, modeTag)
	if err != nil {
		_ = releaseVFS()
		return nil, "", err
	}
	releaseCallerMode := sync.OnceFunc(releaseMode)
	releaseAll := func() error {
		relErr := releaseVFS()
		releaseCallerMode()
		return relErr
	}
	// Serialize missing-file creation, WAL->TRUNCATE migration, and descriptor
	// closes with competing Connect calls per physical <repo>/db so closing a
	// setup fd can never drop POSIX F_SETLK record locks held by another *FS handle.
	modeEntry.initMu.Lock()
	ensureErr := ensureRepCacheFileInVerifiedRoot(canonDir, path, dirInfo)
	if ensureErr == nil {
		ensureErr = migrateWALRepCacheLocked(ctx, u, driverName, canonDir, dirInfo)
	}
	modeEntry.initMu.Unlock()
	if ensureErr != nil {
		_ = releaseAll()
		return nil, "", ensureErr
	}
	conn, err := newRepCacheConnector(driverName, u.String(), path, &modeEntry.initMu, releaseAll)
	if err != nil {
		_ = releaseAll()
		return nil, "", err
	}
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, path, nil
}

// rep-cache.c:123. Caller holds cacheMu through the SQLite operation.
func (fs *FS) openRepCache(ctx context.Context) error {
	if fs.cache != nil {
		return nil
	}
	driverName, err := resolveRepCacheDriver(fs.repCacheDriver)
	if err != nil {
		return err
	}
	db, path, err := openConfinedRepCacheDB(ctx, driverName, filepath.Join(fs.path, "db"))
	if err != nil {
		return err
	}
	// libsvn_subr/sqlite.c: svn_sqlite__open.
	_, err = db.ExecContext(ctx, `PRAGMA busy_timeout=10000; PRAGMA case_sensitive_like=1;
 PRAGMA synchronous=OFF; PRAGMA recursive_triggers=ON; PRAGMA foreign_keys=OFF;
 PRAGMA locking_mode=NORMAL; PRAGMA journal_mode=TRUNCATE; PRAGMA temp_store=MEMORY;
 PRAGMA cache_size=-16384; PRAGMA mmap_size=67108864;`)
	var version int
	if err == nil {
		err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	}
	if err == nil && version <= 0 {
		suffix := "; PRAGMA user_version=" + repCacheSchemaV1 + ";"
		if fs.format.Number >= minLZ4Format {
			suffix = " WITHOUT ROWID; PRAGMA user_version=" + repCacheSchemaV2 + ";"
		}
		_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS rep_cache (
 hash TEXT NOT NULL PRIMARY KEY, revision INTEGER NOT NULL, offset INTEGER NOT NULL,
 size INTEGER NOT NULL, expanded_size INTEGER NOT NULL)`+suffix)
	}
	var lookup, insert *sql.Stmt
	if err == nil {
		lookup, err = db.PrepareContext(ctx, `SELECT revision,offset,size,expanded_size FROM rep_cache WHERE hash=?`)
	}
	if err == nil {
		insert, err = db.PrepareContext(ctx, `INSERT OR IGNORE INTO rep_cache (hash,revision,offset,size,expanded_size) VALUES (?,?,?,?,?)`)
	}
	var cacheInfo os.FileInfo
	if err == nil {
		cacheInfo, err = verifyRepCacheFilesInRoot(path)
	}
	if err != nil {
		if lookup != nil {
			_ = lookup.Close()
		}
		if insert != nil {
			_ = insert.Close()
		}
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return fmt.Errorf("initialize representation cache %s: %w", path, err)
	}
	fs.cache = db
	fs.cacheInfo = cacheInfo
	fs.cacheLookup = lookup
	fs.cacheInsert = insert
	// Older FS callers have no Close method in their interface.
	fs.cacheCleanup = runtime.AddCleanup(fs, func(db *sql.DB) { _ = db.Close() }, db)
	return nil
}

// Close releases the filesystem's open revision file cache and lazy representation cache.
func (fs *FS) Close() error {
	if fs == nil {
		return nil
	}
	fs.cacheMu.Lock()
	defer fs.cacheMu.Unlock()
	if fs.revFiles != nil {
		fs.revFileCleanup.Stop()
		fs.revFiles.closeAll()
		// Clear revFiles so any subsequent read re-arms runtime.AddCleanup.
		fs.revFiles = nil
	}
	return fs.closeRepCache()
}

func (fs *FS) releaseIdleRepCache() error {
	if fs == nil || fs.keepRepCacheOpen {
		return nil
	}
	return fs.closeRepCacheHandle()
}

func (fs *FS) closeRepCacheHandle() error {
	if fs == nil {
		return nil
	}
	fs.cacheMu.Lock()
	defer fs.cacheMu.Unlock()
	return fs.closeRepCache()
}

func (fs *FS) closeRepCache() error {
	if fs.cacheLookup != nil {
		_ = fs.cacheLookup.Close()
		fs.cacheLookup = nil
	}
	if fs.cacheInsert != nil {
		_ = fs.cacheInsert.Close()
		fs.cacheInsert = nil
	}
	if fs.cache == nil {
		return nil
	}
	fs.cacheCleanup.Stop()
	db := fs.cache
	fs.cache = nil
	fs.cacheInfo = nil
	if err := db.Close(); err != nil {
		return fmt.Errorf("close representation cache: %w", err)
	}
	return nil
}

// Like svn_fs_fs__commit, populate the cache only after publishing current
// and releasing write-lock. A concurrent writer may have won the same hash.
func (t *Transaction) cacheReps(ctx context.Context, reps []*Representation) (err error) {
	fs := t.filesystem
	fs.cacheMu.Lock()
	defer fs.cacheMu.Unlock()
	if err = fs.openRepCache(ctx); err != nil {
		return err
	}
	if len(reps) == 0 {
		return nil
	}
	curInfo, verifyErr := verifyRepCacheFilesInRoot(filepath.Join(fs.path, "db", "rep-cache.db"))
	if verifyErr == nil && fs.cacheInfo != nil && !os.SameFile(fs.cacheInfo, curInfo) {
		verifyErr = svn.NewError(svn.ErrFSCorrupt, "rep-cache.db changed while open")
	}
	if verifyErr != nil {
		_ = fs.closeRepCache()
		return verifyErr
	}
	tx, err := fs.cache.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin representation cache update: %w", err)
	}
	// transaction.c:4008: never reuse a connection after a failed rollback.
	defer func() {
		if rollback := tx.Rollback(); rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			err = errors.Join(err, rollback, fs.closeRepCache())
		}
	}()
	stmt := tx.StmtContext(ctx, fs.cacheInsert)
	defer func() {
		if closeErr := stmt.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close representation cache insert: %w", closeErr))
		}
	}()
	for _, r := range reps {
		if _, err = stmt.ExecContext(ctx, r.SHA1, r.Revision, r.Item, r.Length, r.ExpandedSize); err != nil {
			return fmt.Errorf("insert representation %s into cache: %w", r.SHA1, err)
		}
	}
	if err = tx.Commit(); err != nil {
		// database/sql marks the transaction done even on a failed COMMIT.
		return errors.Join(err, fs.closeRepCache())
	}
	return nil
}

type repCandidate struct {
	rep         *Representation
	offset, end int64  // protorev byte offset, not logical item number
	props       []byte // property containers are still in memory until finalize
}

// transaction.c: get_shared_rep. A failed SQLite lookup is a miss, but a
// successful lookup pointing beyond HEAD is corruption, not a miss.
func (t *Transaction) sharedRep(ctx context.Context, fresh repCandidate, props map[string]repCandidate) (repCandidate, error) {
	hash := fresh.rep.SHA1
	old, ok := props[hash]
	if !ok {
		var err error
		old, err = t.lookupRepCache(ctx, hash, props != nil)
		if err != nil {
			return repCandidate{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return repCandidate{}, err
	}
	if old.rep == nil {
		old = t.textReps[hash]
	}
	if old.rep == nil {
		return repCandidate{}, nil
	}
	// Check ExpandedSize before opening old's revision file or delta chain
	// (matching libsvn_fs_fs/transaction.c:get_shared_rep).
	if old.rep.ExpandedSize != fresh.rep.ExpandedSize {
		return repCandidate{}, nil
	}
	previous, closeOld, err := t.repReader(ctx, old)
	if err != nil {
		return repCandidate{}, err
	}
	defer closeOld()
	current, closeNew, err := t.repReader(ctx, fresh)
	if err != nil {
		return repCandidate{}, err
	}
	defer closeNew()
	if err = compareRepContents(ctx, previous, current, fresh.rep.ExpandedSize, hash); err != nil {
		return repCandidate{}, err
	}
	r := *old.rep
	r.MD5, r.Uniquifier = fresh.rep.MD5, fresh.rep.Uniquifier
	old.rep = &r
	return old, nil
}

type repCacheRow struct {
	revision                 svn.Revnum
	item, length, expandedSz int64
}

func (t *Transaction) queryRepCacheRow(ctx context.Context, hash string, properties bool) (repCacheRow, error) {
	var row repCacheRow
	fs := t.filesystem
	fs.cacheMu.Lock()
	err := fs.openRepCache(ctx)
	if err == nil {
		err = fs.cacheLookup.QueryRowContext(ctx, hash).Scan(&row.revision, &row.item, &row.length, &row.expandedSz)
	}
	// Property lookups always run inside Commit, even on a resumed txn.
	if !t.batchReps && !properties && !fs.keepRepCacheOpen {
		_ = fs.closeRepCache()
	}
	fs.cacheMu.Unlock()
	return row, err //nolint:wrapcheck // caller classifyRepCacheLookupErr inspects sql.ErrNoRows and cancellation
}

func classifyRepCacheLookupErr(ctx context.Context, failStop bool, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if failStop {
		return svn.Wrap(svn.ErrSQLiteError, "lookup representation cache: "+err.Error(), err)
	}
	// transaction.c:get_shared_rep treats SQLite lookup errors as cache misses when fail-stop is false.
	return nil
}

func (t *Transaction) lookupRepCache(ctx context.Context, hash string, properties bool) (repCandidate, error) {
	if err := ctx.Err(); err != nil {
		return repCandidate{}, err
	}
	fs := t.filesystem
	row, err := t.queryRepCacheRow(ctx, hash, properties)
	if err != nil {
		return repCandidate{}, classifyRepCacheLookupErr(ctx, fs.config.FailStop, err)
	}
	if !row.revision.IsValid() {
		return repCandidate{}, svn.NewError(svn.ErrFSCorrupt, "checksum "+hash+" in rep-cache is beyond HEAD")
	}
	if row.item < 0 || row.length < 0 || row.expandedSz < 0 {
		return repCandidate{}, svn.NewError(svn.ErrFSCorrupt, "invalid negative entry in rep-cache for "+hash)
	}
	// Any revision <= t.base is guaranteed <= HEAD without re-reading db/current.
	if row.revision > t.base {
		head, headErr := fs.YoungestRevision(ctx)
		if headErr != nil {
			return repCandidate{}, headErr
		}
		if row.revision > head {
			return repCandidate{}, svn.NewError(svn.ErrFSCorrupt, "checksum "+hash+" in rep-cache is beyond HEAD")
		}
	}
	// Legacy PLAIN reps used zero to denote an uncompressed payload.
	if row.expandedSz == 0 && hash != emptySHA1Hex {
		row.expandedSz = row.length
	}
	return repCandidate{rep: &Representation{
		SHA1:         hash,
		Revision:     row.revision,
		Item:         row.item,
		Length:       row.length,
		ExpandedSize: row.expandedSz,
	}}, nil
}

func nonEOFReadCause(err error) error {
	// Suppress only bare EOF sentinels returned directly by io.ReadFull so
	// corruption errors wrapping io.EOF (e.g. short delta base) stay intact.
	if err == nil || err == io.EOF || err == io.ErrUnexpectedEOF { //nolint:errorlint // bare sentinel match preserves wrapped domain errors
		return nil
	}
	return err
}

func checkRepCompareCancel(ctx context.Context, e, f error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return e
	}
	if errors.Is(f, context.Canceled) || errors.Is(f, context.DeadlineExceeded) {
		return f
	}
	return nil
}

func drainPreviousForVerify(ctx context.Context, previous io.Reader, scratch []byte, remaining int64) (bool, error) {
	// Drain remaining + 1 bytes so a verified baseStream reaches EOF and runs
	// its trailer/digest validation even when an earlier chunk differed.
	for rem := remaining + 1; rem > 0; {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		step := int(min(int64(len(scratch)), rem))
		n, rErr := previous.Read(scratch[:step])
		if cancelErr := checkRepCompareCancel(ctx, rErr, nil); cancelErr != nil {
			return true, cancelErr
		}
		if n > 0 {
			rem -= int64(n)
		}
		if rErr != nil {
			return false, nonEOFReadCause(rErr)
		}
		if n <= 0 {
			return false, nil
		}
	}
	return false, nil
}

func ambiguousRepCompareErr(ctx context.Context, previous io.Reader, scratch []byte, e, f error, remaining int64, hash string) error {
	cause := nonEOFReadCause(e)
	if cause == nil {
		cause = nonEOFReadCause(f)
	}
	if cause == nil && e == nil && remaining >= 0 {
		var canceled bool
		canceled, cause = drainPreviousForVerify(ctx, previous, scratch, remaining)
		if canceled {
			return cause
		}
	}
	if cause != nil {
		return svn.Wrap(svn.ErrFSAmbiguousChecksumRep, "SHA1 "+hash+" matches but contents differ: "+cause.Error(), cause)
	}
	return svn.NewError(svn.ErrFSAmbiguousChecksumRep, "SHA1 "+hash+" matches but contents differ")
}

func compareRepContents(ctx context.Context, previous, current io.Reader, left int64, hash string) error {
	if left < 0 {
		return svn.NewError(svn.ErrFSCorrupt, "negative representation expanded size")
	}
	// Compare fulltexts, not just digests: a corrupt cache or a SHA1 collision
	// must never turn into a noderev pointing at different contents.
	scratch, _ := repComparePool.Get().(*repCompareScratch)
	if scratch == nil {
		scratch = new(repCompareScratch)
	}
	defer repComparePool.Put(scratch)
	for {
		size := min(int64(len(scratch.a)), left)
		if size == 0 {
			size = 1
		}
		_, e := io.ReadFull(previous, scratch.a[:size])
		_, f := io.ReadFull(current, scratch.b[:size])
		if err := checkRepCompareCancel(ctx, e, f); err != nil {
			return err
		}
		if left == 0 && e == io.EOF && f == io.EOF {
			return nil
		}
		if left == 0 || e != nil || f != nil || !bytes.Equal(scratch.a[:size], scratch.b[:size]) {
			remaining := int64(-1)
			if left > 0 {
				remaining = left - size
			}
			return ambiguousRepCompareErr(ctx, previous, scratch.a[:], e, f, remaining, hash)
		}
		left -= size
	}
}

func (t *Transaction) repReader(ctx context.Context, c repCandidate) (io.Reader, func(), error) {
	if c.props != nil {
		return bytes.NewReader(c.props), func() {}, nil
	}
	var h representationHeader
	var err error
	if c.rep.Revision.IsValid() {
		h, err = t.filesystem.readRepresentation(ctx, c.rep)
	} else {
		h, err = t.openProtorevHeaderAt(c.offset, c.end, c.rep)
	}
	if err != nil {
		return nil, nil, err
	}
	stream, err := t.filesystem.openStream(ctx, c.rep, h)
	if err != nil {
		return nil, nil, err
	}
	stream.verify(c.rep)
	return stream, stream.close, nil
}
