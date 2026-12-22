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

	"github.com/otuschhoff/go-svn/internal/errctx"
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

// Options controls how a working copy database is opened.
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
	stmtSubtreeNodes     statement = `SELECT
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
		LEFT JOIN LOCK l ON l.repos_id = CASE WHEN c.presence = 'base-deleted' AND b.local_relpath IS NOT NULL THEN COALESCE(b.repos_id, 0) ELSE COALESCE(c.repos_id, 0) END
		                AND l.repos_relpath = CASE WHEN c.presence = 'base-deleted' AND b.local_relpath IS NOT NULL THEN COALESCE(b.repos_path, '') ELSE COALESCE(c.repos_path, '') END
		WHERE c.wc_id = ?
		ORDER BY c.local_relpath`
)

// Database holds an open working copy database and its cached statements.
type Database struct {
	sql           *sql.DB
	path          string
	format        int
	optional      bool
	callbacks     *ra.Callbacks
	wcRoot        string
	wcID          int64
	repository    Repository
	repositoryURL *url.URL
	statements    map[statement]*sql.Stmt
	inherited     map[string][]InheritedProperties
	writable      bool
	mu            sync.Mutex
}

// OpenDatabase opens a wc.db file and checks its schema without loading the working copy root.
func OpenDatabase(ctx context.Context, databasePath string, options Options) (*Database, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("open working copy database", err)
	}
	absolute, err := filepath.Abs(databasePath)
	if err != nil {
		return nil, errctx.Wrap("resolve working copy database path", err)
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
	pragmas := []string{
		"PRAGMA foreign_keys = OFF",
		"PRAGMA locking_mode = NORMAL",
		"PRAGMA journal_mode = DELETE",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA case_sensitive_like = ON",
		"PRAGMA temp_store = MEMORY",
		"PRAGMA busy_timeout = 10000",
	}
	if !options.Writable {
		pragmas = append(pragmas, "PRAGMA query_only = ON")
	}
	for _, pragma := range pragmas {
		if _, err := database.sql.ExecContext(ctx, pragma); err != nil {
			if isCorruptDatabase(err) {
				return &svn.Error{Code: svn.ErrWCCorrupt, Message: fmt.Sprintf("The working copy database at '%s' is corrupt", filepath.Dir(filepath.Dir(database.path)))}
			}
			return fmt.Errorf("configure working copy database: %w", err)
		}
	}
	if err := database.sql.QueryRowContext(ctx, "PRAGMA user_version").Scan(&database.format); err != nil {
		return fmt.Errorf("read working copy format: %w", err)
	}
	if database.format == 0 {
		return &svn.Error{Code: svn.ErrSQLiteError, Message: "Working copy database has no schema"}
	}
	if database.format < CurrentFormat || database.format > MaxFormat && !options.AllowNewerFormat {
		return formatError(filepath.Dir(filepath.Dir(database.path)), database.format)
	}
	return nil
}

func isCorruptDatabase(err error) bool {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() & 0xff {
	case sqliteErrCorrupt, sqliteErrCantOpen, sqliteErrNotADB:
		return true
	}
	return false
}

func formatError(root string, format int) error {
	if format < 4 {
		return &svn.Error{Code: svn.ErrWCUnsupportedFormat, Message: fmt.Sprintf("Working copy format of '%s' is too old (%d); please check out your working copy again", root, format)}
	}
	if format > MaxFormat {
		return &svn.Error{Code: svn.ErrWCUnsupportedFormat, Message: fmt.Sprintf("This client is too old to work with the working copy at\n'%s' (format %d).\nYou need to get a newer Subversion client. For more details, see\n  https://subversion.apache.org/faq.html#working-copy-format-change\n", root, format)}
	}
	return &svn.Error{Code: svn.ErrWCUpgradeRequired, Message: fmt.Sprintf("The working copy at '%s'\nis too old (format %d) to work with client version '1.15.0 (r1937767)' (expects format 31 to 32). You need to upgrade the working copy first.\n", root, format)}
}

// StorePristine reports whether the working copy requires local pristine texts.
func (database *Database) StorePristine() bool { return !database.optional }

// DatabasePath returns the absolute path to wc.db.
func (database *Database) DatabasePath() string { return database.path }

// Format returns the working copy schema version.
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
		return nil, errctx.Wrap("prepare working copy statement", err)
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

// Close closes cached statements and the underlying database.
func (database *Database) Close() error {
	database.mu.Lock()
	defer database.mu.Unlock()
	var result error
	for query, prepared := range database.statements {
		result = errors.Join(result, prepared.Close())
		delete(database.statements, query)
	}
	return errors.Join(result, database.sql.Close())
}
