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

	"github.com/otuschhoff/go-svn/internal/errctx"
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
	root, err := FindRoot(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	database, err := OpenDatabase(ctx, filepath.Join(root, ".svn", "wc.db"), options)
	if err != nil {
		return nil, err
	}
	if err := database.loadRoot(ctx, root); err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

// FindRoot searches targetPath and its ancestors for a working copy database.
func FindRoot(ctx context.Context, targetPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", errctx.Wrap("find working copy root", err)
	}
	absolute, err := rootSearchStart(targetPath)
	if err != nil {
		return "", err
	}
	for current := absolute; ; current = filepath.Dir(current) {
		if err := ctx.Err(); err != nil {
			return "", errctx.Wrap("search working copy ancestors", err)
		}
		if info, err := os.Stat(filepath.Join(current, ".svn", "wc.db")); err == nil && !info.IsDir() {
			return current, nil
		}
		if entries, err := os.Stat(filepath.Join(current, ".svn", "entries")); err == nil {
			return "", missingDatabaseError(current, entries.Size())
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
	}
	return "", fmt.Errorf("%w: %s", svn.ErrWCNotWorkingCopy, targetPath)
}

func rootSearchStart(targetPath string) (string, error) {
	absolute, err := filepath.Abs(targetPath)
	if err != nil {
		return "", errctx.Wrap("resolve working copy target", err)
	}
	info, err := os.Stat(absolute)
	if err == nil {
		if !info.IsDir() {
			absolute = filepath.Dir(absolute)
		}
		return absolute, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", errctx.Wrap("stat working copy target", err)
	}
	for {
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
	if format == 12 && entriesSize == 3 {
		return &svn.Error{Code: svn.ErrWCCorrupt, Message: fmt.Sprintf("The working copy database at '%s' is missing", root)}
	}
	return formatError(root, format)
}

func (database *Database) loadRoot(ctx context.Context, discoveredRoot string) error {
	prepared, err := database.prepare(ctx, stmtWCROOT) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return err
	}
	var configured sql.NullString
	if scanErr := prepared.QueryRowContext(ctx).Scan(&database.wcID, &configured); scanErr != nil {
		return fmt.Errorf("%w: WCROOT: %w", svn.ErrWCCorrupt, scanErr)
	}
	if database.format == MaxFormat {
		if scanErr := database.sql.QueryRowContext(ctx, "SELECT store_pristine=0 FROM SETTINGS WHERE wc_id=?", database.wcID).Scan(&database.optional); scanErr != nil {
			return fmt.Errorf("%w: settings: %w", svn.ErrWCCorrupt, scanErr)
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
		return fmt.Errorf("%w: repository metadata: %w", svn.ErrWCCorrupt, err)
	}
	if parsedRoot, parseErr := url.Parse(database.repository.Root); parseErr == nil {
		database.repositoryURL = parsedRoot
	}
	return nil
}

// RootPath returns the local path of the working copy root.
func (database *Database) RootPath() string { return database.wcRoot }

// RepositoryRoot returns the root URL of the working copy repository.
func (database *Database) RepositoryRoot() string { return database.repository.Root }

// Relocate updates repository references to a new root URL with the same UUID.
func (database *Database) Relocate(ctx context.Context, repositoryRoot string) error {
	repositoryRoot = strings.TrimSuffix(repositoryRoot, "/")
	parsed, err := url.Parse(repositoryRoot)
	if err != nil || parsed.Scheme == "" {
		return fmt.Errorf("%w: %s", svn.ErrRAIllegalURL, repositoryRoot)
	}
	// File externals can already reference the destination repository row.
	tx, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin repository relocation", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO REPOSITORY(root,uuid) VALUES(?,?)`, repositoryRoot, database.repository.UUID); err != nil {
		return errctx.Wrap("insert relocation destination", err)
	}
	var dst int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM REPOSITORY WHERE root=? AND uuid=?`, repositoryRoot, database.repository.UUID).Scan(&dst); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return svn.ErrRAUUIDMismatch
		}
		return errctx.Wrap("look up relocation destination", err)
	}
	for _, query := range []string{
		"UPDATE NODES SET repos_id=? WHERE repos_id=?",
		"UPDATE EXTERNALS SET repos_id=? WHERE repos_id=?",
		"UPDATE LOCK SET repos_id=? WHERE repos_id=?",
	} {
		if _, err := tx.ExecContext(ctx, query, dst, database.repository.ID); err != nil {
			return errctx.Wrap("relocate repository references", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return errctx.Wrap("commit repository relocation", err)
	}
	database.repository.ID, database.repository.Root, database.repositoryURL = dst, repositoryRoot, parsed
	return nil
}

// RepositoryUUID returns the UUID of the working copy repository.
func (database *Database) RepositoryUUID() string { return database.repository.UUID }

func (database *Database) localRelpath(targetPath string) (string, error) {
	absolute, err := filepath.Abs(targetPath)
	if err != nil {
		return "", errctx.Wrap("resolve working copy path", err)
	}
	relative, err := filepath.Rel(database.wcRoot, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s is outside %s", svn.ErrWCPathNotFound, targetPath, database.wcRoot)
	}
	if relative == "." {
		return "", nil
	}
	return filepath.ToSlash(relative), nil
}
