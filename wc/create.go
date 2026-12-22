package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

// CreateOptions specifies the repository, checkout depth and working copy format.
type CreateOptions struct {
	Format         int
	StorePristine  *bool
	RepositoryRoot string
	RepositoryUUID string
	RepositoryPath string
	Revision       svn.Revnum
	Depth          svn.Depth
	SQLiteDriver   string
}

// Create initializes a writable working copy with an incomplete root node.
func Create(ctx context.Context, rootPath string, options CreateOptions) (*Database, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.RepositoryRoot == "" || options.RepositoryUUID == "" || !options.Revision.IsValid() {
		return nil, svn.NewError(svn.ErrIncorrectParams, "repository root, UUID, and revision are required")
	}
	if _, err := url.ParseRequestURI(options.RepositoryRoot); err != nil {
		return nil, svn.Wrap(svn.ErrRAIllegalURL, "repository root: "+err.Error(), err)
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	absolute, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, fmt.Errorf("resolve working copy root %q: %w", rootPath, err)
	}
	format, err := checkoutFormat(options.Format, options.StorePristine)
	if err != nil {
		return nil, err
	}
	adminPath := filepath.Join(absolute, ".svn")
	if err = createAdminArea(adminPath); err != nil {
		return nil, err
	}
	databasePath := filepath.Join(adminPath, "wc.db")
	dsn := sqliteDSNForOS(databasePath, "rwc", runtime.GOOS)
	handle, err := sql.Open(sqliteDriverName(options.SQLiteDriver), dsn)
	if err != nil {
		return nil, fmt.Errorf("open new working copy database %q: %w", databasePath, err)
	}
	if _, err = handle.ExecContext(ctx, schema31); err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("create working copy schema: %w", err)
	}
	err = insertWorkingCopyRoot(ctx, handle, format, options)
	closeErr := handle.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close new working copy database %q: %w", databasePath, closeErr)
	}
	return Open(ctx, absolute, Options{Writable: true, SQLiteDriver: options.SQLiteDriver})
}

func createAdminArea(adminPath string) error {
	if _, err := os.Lstat(adminPath); err == nil {
		return svn.ErrWCObstructedUpdate
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check working copy admin directory: %w", err)
	}
	for _, name := range []string{"pristine", "tmp"} {
		if err := os.MkdirAll(filepath.Join(adminPath, name), 0o755); err != nil { //nolint:gosec // G301: Shared working copy directories respect the user's umask.
			return fmt.Errorf("create working copy admin directory: %w", err)
		}
	}
	for _, name := range []string{"format", "entries"} {
		if err := os.WriteFile(filepath.Join(adminPath, name), []byte("12\n"), 0o644); err != nil { //nolint:gosec // G306: SVN clients share these public format markers, subject to umask.
			return fmt.Errorf("write working copy format marker: %w", err)
		}
	}
	return nil
}

func insertWorkingCopyRoot(ctx context.Context, handle *sql.DB, format int, options CreateOptions) error {
	transaction, err := handle.BeginTx(ctx, nil)
	if err != nil {
		return rootTransactionError("begin working copy initialization", err)
	}
	defer func() { _ = transaction.Rollback() }()
	result, err := transaction.ExecContext(ctx, `INSERT INTO REPOSITORY (root, uuid) VALUES (?, ?)`, strings.TrimSuffix(options.RepositoryRoot, "/"), options.RepositoryUUID)
	if err != nil {
		return rootTransactionError("insert working copy repository", err)
	}
	repositoryID, _ := result.LastInsertId()
	result, err = transaction.ExecContext(ctx, `INSERT INTO WCROOT (local_abspath) VALUES (NULL)`)
	if err != nil {
		return rootTransactionError("insert working copy root", err)
	}
	wcID, _ := result.LastInsertId()
	if format == MaxFormat {
		if _, err = transaction.ExecContext(ctx, upgrade32); err == nil && options.StorePristine != nil && !*options.StorePristine {
			_, err = transaction.ExecContext(ctx, "UPDATE SETTINGS SET store_pristine=0 WHERE wc_id=?", wcID)
		}
		if err != nil {
			return rootTransactionError("initialize format 32 settings", err)
		}
	}
	_, err = transaction.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties, depth, changed_revision)
		VALUES (?, '', 0, NULL, ?, ?, ?, 'incomplete', 'dir', X'2829', ?, ?)`,
		wcID, repositoryID, strings.Trim(options.RepositoryPath, "/"), options.Revision, options.Depth.String(), options.Revision)
	if err != nil {
		return rootTransactionError("insert initial working copy node", err)
	}
	if err = transaction.Commit(); err != nil {
		return rootTransactionError("commit working copy initialization", err)
	}
	return nil
}

func rootTransactionError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%s: %w", operation, err)
}
