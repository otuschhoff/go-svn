package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// CurrentFormat and MaxFormat specify the supported WC-NG SQLite schema versions.
const (
	CurrentFormat = 31 // Default format for new working copies.
	MaxFormat     = 32

	sqliteErrCorrupt  = 11
	sqliteErrCantOpen = 14
	sqliteErrNotADB   = 26
)

// Options controls working copy access and SQLite driver selection.
type Options struct {
	AllowNewerFormat bool
	AllowFormat32    bool // Deprecated: format 32 is always supported.
	Callbacks        *ra.Callbacks
	Writable         bool
	// SQLiteDriver selects the database/sql driver name for .svn/wc.db.
	// Empty defaults to "sqlite". Build with -tags gosvn_no_modernc to omit
	// the default modernc.org/sqlite import when supplying your own driver.
	SQLiteDriver string
}

func sqliteDriverName(name string) string {
	if name == "" {
		return "sqlite"
	}
	return name
}

type statement string

const (
	stmtWCROOT statement = `SELECT id, local_abspath FROM WCROOT ORDER BY id LIMIT 1`
	stmtRepos  statement = `SELECT r.id, r.root, r.uuid
		FROM REPOSITORY r JOIN NODES n ON n.repos_id = r.id
		WHERE n.wc_id = ? AND n.local_relpath = '' AND n.op_depth = 0`
	stmtNodeCurrent      statement = `SELECT ` + nodeColumns + ` FROM NODES_CURRENT WHERE wc_id = ? AND local_relpath = ?`
	stmtNodeBase         statement = `SELECT ` + nodeColumns + ` FROM NODES_BASE WHERE wc_id = ? AND local_relpath = ?`
	stmtNodeLower        statement = `SELECT ` + nodeColumns + ` FROM NODES WHERE wc_id = ? AND local_relpath = ? AND op_depth > 0 AND op_depth < ? ORDER BY op_depth DESC LIMIT 1`
	stmtNodeHiddenDelete statement = `SELECT EXISTS(SELECT 1 FROM NODES WHERE wc_id = ? AND local_relpath = ? AND op_depth < ? AND presence = 'base-deleted')`
	stmtNodeMovedFrom    statement = `SELECT local_relpath FROM NODES WHERE wc_id = ? AND moved_to = ? ORDER BY op_depth DESC LIMIT 1`
	stmtActual           statement = `SELECT properties, conflict_old, conflict_new, conflict_working, prop_reject, changelist, tree_conflict_data, conflict_data FROM ACTUAL_NODE WHERE wc_id = ? AND local_relpath = ?`
	stmtLock             statement = `SELECT lock_token, COALESCE(lock_owner, ''), lock_comment, lock_date FROM LOCK WHERE repos_id = ? AND repos_relpath = ?`
	stmtWorkQueueBatch   statement = `SELECT id, work FROM WORK_QUEUE ORDER BY id LIMIT ?`
	stmtWorkQueueDelete  statement = `DELETE FROM WORK_QUEUE WHERE id = ?`
	stmtInsertWorkQueue  statement = `INSERT INTO WORK_QUEUE (work) VALUES (?)`
	stmtInsertPristine   statement = `INSERT OR IGNORE INTO PRISTINE (checksum, compression, size, refcount, md5_checksum) VALUES (?, NULL, ?, 0, ?)`
	stmtSaveFileInfo     statement = `UPDATE NODES SET translated_size = ?, last_mod_time = ? WHERE wc_id = ? AND local_relpath = ? AND op_depth = (SELECT MAX(op_depth) FROM NODES WHERE wc_id = ? AND local_relpath = ?)`
	stmtUpsertFileNode   statement = `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties, checksum, changed_revision, changed_date, changed_author)
		VALUES (?, ?, 0, ?, ?, ?, ?, 'normal', 'file', ?, ?, COALESCE(?, ?), ?, ?)
		ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET repos_id=excluded.repos_id, repos_path=excluded.repos_path,
		revision=excluded.revision, presence='normal', kind='file', properties=excluded.properties, checksum=excluded.checksum,
		changed_revision=COALESCE(?, NODES.changed_revision), changed_date=COALESCE(excluded.changed_date, NODES.changed_date),
		changed_author=COALESCE(excluded.changed_author, NODES.changed_author), translated_size=NULL, last_mod_time=NULL`
	stmtSubtreeTableState statement = `SELECT
		EXISTS(SELECT 1 FROM NODES WHERE wc_id = ? AND op_depth > 0),
		EXISTS(SELECT 1 FROM ACTUAL_NODE WHERE wc_id = ?),
		EXISTS(SELECT 1 FROM LOCK)`
	// Lean 9-column query for non-verbose Status/diff/commit on pure-BASE
	// working copies (no working layers, ACTUAL_NODE, LOCK, or WC_LOCK rows).
	stmtStatusPureBase statement = `SELECT
		local_relpath, COALESCE(repos_path, ''), kind, presence,
		COALESCE(properties, X''), COALESCE(translated_size, -1), COALESCE(last_mod_time, 0), COALESCE(file_external, 0)
		FROM NODES
		WHERE wc_id = ? AND op_depth = 0
		ORDER BY local_relpath`
	// Fastest subtree query when no working layers, ACTUAL_NODE rows, or LOCK
	// rows exist: scans NODES op_depth=0 directly with zero JOINs.
	stmtSubtreePureBase statement = `SELECT
		local_relpath, op_depth, COALESCE(repos_id, 0), COALESCE(repos_path, ''),
		COALESCE(revision, -1), presence, COALESCE(moved_here, 0), COALESCE(moved_to, ''), kind,
		COALESCE(properties, X''), COALESCE(depth, ''), COALESCE(checksum, ''), COALESCE(symlink_target, ''),
		COALESCE(changed_revision, -1), COALESCE(changed_date, 0), COALESCE(changed_author, ''),
		COALESCE(translated_size, -1), COALESCE(last_mod_time, 0), COALESCE(file_external, 0)
		FROM NODES
		WHERE wc_id = ? AND op_depth = 0
		ORDER BY local_relpath`
	// Fast-path subtree query when no op_depth > 0 working layers exist: avoids
	// NODES_CURRENT's per-row correlated MAX(op_depth) subquery and the NODES_BASE self-join.
	stmtSubtreeBaseOnly statement = `SELECT
		c.local_relpath, c.op_depth, COALESCE(c.repos_id, 0), COALESCE(c.repos_path, ''),
		COALESCE(c.revision, -1), c.presence, COALESCE(c.moved_here, 0), COALESCE(c.moved_to, ''), c.kind,
		COALESCE(c.properties, X''), COALESCE(c.depth, ''), COALESCE(c.checksum, ''), COALESCE(c.symlink_target, ''),
		COALESCE(c.changed_revision, -1), COALESCE(c.changed_date, 0), COALESCE(c.changed_author, ''),
		COALESCE(c.translated_size, -1), COALESCE(c.last_mod_time, 0), COALESCE(c.file_external, 0),
		a.local_relpath IS NOT NULL,
		a.properties, a.conflict_old, a.conflict_new, a.conflict_working, a.prop_reject, a.changelist, a.tree_conflict_data, a.conflict_data,
		l.lock_token IS NOT NULL,
		COALESCE(l.lock_token, ''), COALESCE(l.lock_owner, ''), l.lock_comment, l.lock_date
		FROM NODES c
		LEFT JOIN ACTUAL_NODE a ON a.wc_id = c.wc_id AND a.local_relpath = c.local_relpath
		LEFT JOIN LOCK l ON l.repos_id = COALESCE(c.repos_id, 0) AND l.repos_relpath = COALESCE(c.repos_path, '')
		WHERE c.wc_id = ? AND c.op_depth = 0
		ORDER BY c.local_relpath`
	stmtSubtreeNodes statement = `SELECT
		c.local_relpath, c.op_depth, COALESCE(c.repos_id, 0), COALESCE(c.repos_path, ''),
		COALESCE(c.revision, -1), c.presence, COALESCE(c.moved_here, 0), COALESCE(c.moved_to, ''), c.kind,
		COALESCE(c.properties, X''), COALESCE(c.depth, ''), COALESCE(c.checksum, ''), COALESCE(c.symlink_target, ''),
		COALESCE(c.changed_revision, -1), COALESCE(c.changed_date, 0), COALESCE(c.changed_author, ''),
		COALESCE(c.translated_size, -1), COALESCE(c.last_mod_time, 0), COALESCE(c.file_external, 0),
		b.local_relpath IS NOT NULL,
		COALESCE(b.local_relpath, ''), COALESCE(b.op_depth, 0), COALESCE(b.repos_id, 0), COALESCE(b.repos_path, ''),
		COALESCE(b.revision, -1), COALESCE(b.presence, ''), COALESCE(b.moved_here, 0), COALESCE(b.moved_to, ''), COALESCE(b.kind, ''),
		COALESCE(b.properties, X''), COALESCE(b.depth, ''), COALESCE(b.checksum, ''), COALESCE(b.symlink_target, ''),
		COALESCE(b.changed_revision, -1), COALESCE(b.changed_date, 0), COALESCE(b.changed_author, ''),
		COALESCE(b.translated_size, -1), COALESCE(b.last_mod_time, 0), COALESCE(b.file_external, 0),
		a.local_relpath IS NOT NULL,
		a.properties, a.conflict_old, a.conflict_new, a.conflict_working, a.prop_reject, a.changelist, a.tree_conflict_data, a.conflict_data,
		l.lock_token IS NOT NULL,
		COALESCE(l.lock_token, ''), COALESCE(l.lock_owner, ''), l.lock_comment, l.lock_date
		FROM NODES_CURRENT c
		LEFT JOIN NODES_BASE b ON b.wc_id = c.wc_id AND b.local_relpath = c.local_relpath
		LEFT JOIN ACTUAL_NODE a ON a.wc_id = c.wc_id AND a.local_relpath = c.local_relpath
		LEFT JOIN LOCK l ON l.repos_id = b.repos_id AND l.repos_relpath = b.repos_path
		WHERE c.wc_id = ?
		ORDER BY c.local_relpath`
)

// Database holds a working copy database and its cached statements.
type Database struct {
	sql             *sql.DB
	path            string
	format          int
	optional        bool
	callbacks       *ra.Callbacks
	wcRoot          string
	wcID            int64
	repository      Repository
	repositoryURL   *url.URL
	statements      map[statement]*sql.Stmt
	inherited       map[string][]InheritedProperties
	writable        bool
	mu              sync.Mutex
	txGateOnce      sync.Once
	txGate          chan struct{}
	workQueueMu     sync.Mutex
	hydrateMu       sync.Mutex
	hydrateSessions map[string][]ra.Session
	caseOnce        sync.Once
	ignoresCase     bool      // The file system does; read it with ignoresFileCase.
	newestFile      time.Time // The latest modification time that saveFileInfo recorded.
}

// OpenDatabase opens an existing WC-NG database file, read-only unless Writable is set.
func OpenDatabase(ctx context.Context, databasePath string, options Options) (*Database, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(databasePath)
	if err != nil {
		return nil, fmt.Errorf("resolve working copy database path: %w", err)
	}
	mode := "ro"
	if options.Writable {
		mode = "rw"
	}
	dsn := sqliteDSNForOS(absolute, mode, runtime.GOOS)
	handle, err := sql.Open(sqliteDriverName(options.SQLiteDriver), dsn)
	if err != nil {
		return nil, fmt.Errorf("open working copy database: %w", err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	database := &Database{sql: handle, path: absolute, callbacks: options.Callbacks, statements: make(map[statement]*sql.Stmt), inherited: make(map[string][]InheritedProperties), writable: options.Writable}
	if err := database.initialize(ctx, options); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return database, nil
}

func sqliteDSNForOS(name, mode, goos string) string {
	path := name
	if goos == "windows" {
		path = strings.ReplaceAll(path, `\`, "/")
	} else {
		path = filepath.ToSlash(path)
	}
	if len(path) >= 2 && path[1] == ':' && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode}).String()
}

func (database *Database) initialize(ctx context.Context, options Options) error {
	pragmaBatch := "PRAGMA foreign_keys = OFF;" +
		"PRAGMA locking_mode = NORMAL;" +
		"PRAGMA journal_mode = DELETE;" +
		"PRAGMA synchronous = NORMAL;" +
		"PRAGMA case_sensitive_like = ON;" +
		"PRAGMA temp_store = MEMORY;" +
		"PRAGMA busy_timeout = 10000;" +
		"PRAGMA cache_size = -16384;" +
		"PRAGMA mmap_size = 67108864;"
	if !options.Writable {
		pragmaBatch += "PRAGMA query_only = ON;"
	}
	if _, err := database.sql.ExecContext(ctx, pragmaBatch); err != nil {
		return database.configurationError(err)
	}
	if err := database.sql.QueryRowContext(ctx, "PRAGMA user_version").Scan(&database.format); err != nil {
		return fmt.Errorf("read working copy format: %w", err)
	}
	if database.format == 0 {
		return svn.NewError(svn.ErrSQLiteError, "Working copy database has no schema")
	}
	if database.format < CurrentFormat || database.format > MaxFormat && !options.AllowNewerFormat {
		return formatError(filepath.Dir(filepath.Dir(database.path)), database.format)
	}
	return nil
}

// sqlError wraps a SQL boundary failure with operation context while passing
// nil, cancellation, and database/sql sentinel errors through directly.
func sqlError(operation string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone) || errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return fmt.Errorf("%s: %w", operation, err)
}

// sqlTargetError wraps a target-scoped SQL boundary failure while preserving
// cancellation and database/sql sentinels.
func sqlTargetError(operation, target string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone) || errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return fmt.Errorf("%s %q: %w", operation, target, err)
}

func (database *Database) configurationError(err error) error {
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqliteErrCorrupt, sqliteErrCantOpen, sqliteErrNotADB:
			return svn.NewError(svn.ErrWCCorrupt, fmt.Sprintf("The working copy database at '%s' is corrupt", filepath.Dir(filepath.Dir(database.path))))
		}
	}
	return sqlError("configure working copy database", err)
}

func formatError(root string, format int) error {
	if format < 4 {
		return svn.NewError(svn.ErrWCUnsupportedFormat, fmt.Sprintf("Working copy format of '%s' is too old (%d); please check out your working copy again", root, format))
	}
	if format > MaxFormat {
		return svn.NewError(svn.ErrWCUnsupportedFormat, fmt.Sprintf("This client is too old to work with the working copy at\n'%s' (format %d).\nYou need to get a newer Subversion client. For more details, see\n  https://subversion.apache.org/faq.html#working-copy-format-change\n", root, format))
	}
	return svn.NewError(svn.ErrWCUpgradeRequired, fmt.Sprintf("The working copy at '%s'\nis too old (format %d) to work with client version '1.15.0 (r1937767)' (expects format 31 to 32). You need to upgrade the working copy first.\n", root, format))
}

// StorePristine reports whether the working copy requires local pristine files.
func (database *Database) StorePristine() bool { return !database.optional }

// DatabasePath returns the absolute path of the SQLite file.
func (database *Database) DatabasePath() string { return database.path }

// Format returns the schema version read when opening the database.
func (database *Database) Format() int { return database.format }

func (database *Database) prepare(ctx context.Context, query statement) (*sql.Stmt, error) {
	database.mu.Lock()
	if prepared := database.statements[query]; prepared != nil {
		database.mu.Unlock()
		return prepared, nil
	}
	database.mu.Unlock()

	prepared, err := database.sql.PrepareContext(ctx, string(query))
	if err != nil {
		return nil, sqlError("prepare working copy statement", err)
	}

	database.mu.Lock()
	if existing := database.statements[query]; existing != nil {
		database.mu.Unlock()
		defer func() { _ = prepared.Close() }()
		return existing, nil
	}
	database.statements[query] = prepared
	database.mu.Unlock()
	return prepared, nil
}

// acquireTxGate serializes top-level SQLite transactions, savepoints, and
// work-queue replays on database's single SQLite connection while honoring ctx
// cancellation and deadlines.
func (database *Database) acquireTxGate(ctx context.Context) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	gate := database.getTxGate()
	select {
	case gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (database *Database) tryAcquireTxGate() bool {
	gate := database.getTxGate()
	select {
	case gate <- struct{}{}:
		return true
	default:
		return false
	}
}

func (database *Database) releaseTxGate() {
	<-database.getTxGate()
}

func (database *Database) getTxGate() chan struct{} {
	database.txGateOnce.Do(func() {
		database.txGate = make(chan struct{}, 1)
	})
	return database.txGate
}

// beginTx acquires the context-aware transaction gate and starts a *sql.Tx.
// Callers must defer the returned cleanup function, which rolls back any
// uncommitted transaction and releases the gate.
func (database *Database) beginTx(ctx context.Context) (*sql.Tx, func(), error) {
	if err := database.acquireTxGate(ctx); err != nil {
		return nil, nil, err
	}
	tx, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		database.releaseTxGate()
		return nil, nil, sqlError("begin transaction", err)
	}
	return tx, func() {
		_ = tx.Rollback()
		database.releaseTxGate()
	}, nil
}

// beginImmediate acquires txGate and starts a SQLite BEGIN IMMEDIATE
// transaction so work-queue replay on the same Database handle cannot
// interleave with or join another goroutine's transaction on the single SQLite
// connection.
func (database *Database) beginImmediate(ctx context.Context) error {
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		database.releaseTxGate()
		return sqlError("begin immediate transaction", err)
	}
	return nil
}

func (database *Database) commitImmediate(ctx context.Context) error {
	if _, err := database.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return sqlError("commit immediate transaction", err)
	}
	database.releaseTxGate()
	return nil
}

func (database *Database) rollbackImmediate(ctx context.Context) {
	_, _ = database.sql.ExecContext(withoutCancel(ctx), "ROLLBACK")
	database.releaseTxGate()
}

const (
	// fineTimestampTick exceeds the ~15.6 ms Windows system timer granularity.
	fineTimestampTick   = 20 * time.Millisecond
	coarseTimestampTick = time.Second
)

// timestampWait is svn_io_sleep_for_timestamps: status takes a file with the recorded size and time as unchanged,
// so an edit must not get the time of the newest recorded file again.
func timestampWait(newest, now time.Time) time.Duration {
	if newest.IsZero() || newest.After(now) {
		return 0
	}
	tick := fineTimestampTick
	if newest.Nanosecond() == 0 { // The filesystem may store only seconds.
		tick = coarseTimestampTick
	}
	return newest.Add(tick).Sub(now)
}

// Close releases cached statements and closes the database.
// Callers must ensure no operations on database are still running concurrently.
// It may wait a moment, so that a later edit gives a file another timestamp.
func (database *Database) Close() error {
	database.hydrateMu.Lock()
	var hydrateErr error
	for root, sessions := range database.hydrateSessions {
		for _, sess := range sessions {
			hydrateErr = errors.Join(hydrateErr, sess.Close())
		}
		delete(database.hydrateSessions, root)
	}
	database.hydrateMu.Unlock()

	database.mu.Lock()
	newest := database.newestFile
	var result error
	for query, prepared := range database.statements {
		result = errors.Join(result, prepared.Close())
		delete(database.statements, query)
	}
	closeErr := database.sql.Close()
	database.mu.Unlock()

	// Sleep after releasing locks and OS handles so concurrent teardown or
	// Windows file deletion is never stalled behind the timestamp wait.
	if wait := timestampWait(newest, time.Now()); wait > 0 {
		time.Sleep(wait)
	}
	return errors.Join(hydrateErr, result, closeErr)
}
