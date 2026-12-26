package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/svn"
)

// Repository identifies a repository row in the working copy database.
type Repository struct {
	ID   int64
	Root string
	UUID string
}

// Open finds the working copy containing targetPath and loads its root metadata.
func Open(ctx context.Context, targetPath string, options Options) (*Database, error) {
	ctx = nonNilContext(ctx)
	root, err := FindRoot(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	database, err := OpenDatabase(ctx, filepath.Join(root, ".svn", "wc.db"), options)
	if err != nil {
		return nil, err
	}
	if err := database.loadRoot(ctx, root); err != nil {
		_ = database.Close() // Preserve the metadata error; no writes were made.
		return nil, err
	}
	return database, nil
}

// absolutePath returns the form that svn uses for paths in errors.
func absolutePath(name string) string {
	if absolute, err := filepath.Abs(name); err == nil {
		return absolute
	}
	return name
}

// FindRoot searches targetPath and its ancestors for a working copy database.
func FindRoot(ctx context.Context, targetPath string) (string, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	current, err := rootSearchStart(ctx, targetPath)
	if err != nil {
		return "", err
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if info, err := os.Stat(filepath.Join(current, ".svn", "wc.db")); err == nil && !info.IsDir() {
			return current, nil
		}
		if entries, err := os.Stat(filepath.Join(current, ".svn", "entries")); err == nil {
			return "", missingDatabaseError(current, entries.Size())
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", absolutePath(targetPath)))
		}
		current = parent
	}
}

func rootSearchStart(ctx context.Context, targetPath string) (string, error) {
	absolute, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve working copy target %q: %w", targetPath, err)
	}
	info, err := os.Stat(absolute)
	if err == nil {
		if !info.IsDir() {
			return filepath.Dir(absolute), nil
		}
		return absolute, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", fmt.Errorf("locate working copy target: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		parent := filepath.Dir(absolute)
		if parent == absolute {
			return absolute, nil
		}
		absolute = parent
		if _, statErr := os.Stat(absolute); statErr == nil {
			return absolute, nil
		}
	}
}

func missingDatabaseError(root string, entriesSize int64) error {
	format, err := entriesFormat(root)
	if err != nil {
		return err
	}
	const (
		wcNGEntriesFormat = 12
		wcNGEntriesSize   = 3 // "12\n"
	)
	if format == wcNGEntriesFormat && entriesSize == wcNGEntriesSize {
		return svn.NewError(svn.ErrWCCorrupt, fmt.Sprintf("The working copy database at '%s' is missing", root))
	}
	return formatError(root, format)
}

func (database *Database) loadRoot(ctx context.Context, discoveredRoot string) error {
	prepared, err := database.prepare(ctx, stmtWCROOT) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return err
	}
	var configured sql.NullString
	if err = prepared.QueryRowContext(ctx).Scan(&database.wcID, &configured); err != nil {
		return svn.Wrap(svn.ErrWCCorrupt, "WCROOT: "+err.Error(), err)
	}
	if database.format == MaxFormat {
		if err = database.sql.QueryRowContext(ctx, "SELECT store_pristine=0 FROM SETTINGS WHERE wc_id=?", database.wcID).Scan(&database.optional); err != nil {
			return svn.Wrap(svn.ErrWCCorrupt, "settings: "+err.Error(), err)
		}
	}
	database.wcRoot = discoveredRoot
	if configured.Valid && configured.String != "" {
		database.wcRoot = filepath.Clean(configured.String)
	}
	prepared, err = database.prepare(ctx, stmtRepos) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return err
	}
	if err := prepared.QueryRowContext(ctx, database.wcID).Scan(&database.repository.ID, &database.repository.Root, &database.repository.UUID); err != nil {
		return svn.Wrap(svn.ErrWCCorrupt, "repository metadata: "+err.Error(), err)
	}
	if parsedRoot, parseErr := url.Parse(database.repository.Root); parseErr == nil {
		database.repositoryURL = parsedRoot
	}
	return nil
}

// RootPath returns the local path of the working copy root.
func (database *Database) RootPath() string {
	if database == nil {
		return ""
	}
	return database.wcRoot
}

// RepositoryRoot returns the root URL of the working copy's repository.
func (database *Database) RepositoryRoot() string {
	if database == nil {
		return ""
	}
	return database.repository.Root
}

// RepositoryUUID returns the UUID of the working copy's repository.
func (database *Database) RepositoryUUID() string {
	if database == nil {
		return ""
	}
	return database.repository.UUID
}

// Relocate updates working copy references to a new root URL for the same repository.
func (database *Database) Relocate(ctx context.Context, repositoryRoot string) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	repositoryRoot = strings.TrimSuffix(repositoryRoot, "/")
	parsed, err := url.Parse(repositoryRoot)
	if err != nil || parsed.Scheme == "" {
		return svn.NewError(svn.ErrRAIllegalURL, repositoryRoot)
	}
	// File externals can already reference the destination repository row.
	tx, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return sqlError("begin repository relocation", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO REPOSITORY(root,uuid) VALUES(?,?)`, repositoryRoot, database.repository.UUID); err != nil {
		return sqlError("insert relocation destination", err)
	}
	var dst int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM REPOSITORY WHERE root=? AND uuid=?`, repositoryRoot, database.repository.UUID).Scan(&dst); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return svn.ErrRAUUIDMismatch
		}
		return sqlError("look up relocation destination", err)
	}
	for _, query := range [...]string{
		`UPDATE NODES SET repos_id=? WHERE repos_id=?`,
		`UPDATE EXTERNALS SET repos_id=? WHERE repos_id=?`,
		`UPDATE LOCK SET repos_id=? WHERE repos_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, dst, database.repository.ID); err != nil {
			return sqlError("relocate repository references", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return sqlError("commit repository relocation", err)
	}
	database.repository.ID, database.repository.Root, database.repositoryURL = dst, repositoryRoot, parsed
	return nil
}

func (database *Database) localRelpath(targetPath string) (string, error) {
	absolute, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve working copy path %q: %w", targetPath, err)
	}
	relative, err := filepath.Rel(database.wcRoot, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("%s is outside %s", targetPath, database.wcRoot))
	}
	if relative == "." {
		return "", nil
	}
	return filepath.ToSlash(relative), nil
}
