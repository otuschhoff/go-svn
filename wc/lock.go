package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

// WCLock holds a working-copy write lock until Release.
type WCLock struct { //nolint:revive // Preserve the exported WCLock name for API compatibility.
	database *Database
	relpath  string
	released bool
}

// AcquireLock locks targetPath and up to levels of descendants for writing.
// Negative levels lock the entire subtree.
func (database *Database) AcquireLock(ctx context.Context, targetPath string, levels int) (*WCLock, error) {
	if !database.writable {
		return nil, svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	transaction, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, lockSQLError("begin working-copy lock transaction", targetPath, err)
	}
	defer func() { _ = transaction.Rollback() }()
	rows, err := transaction.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return nil, lockSQLError("list working-copy locks", targetPath, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var existing string
		var existingLevels int
		if err := rows.Scan(&existing, &existingLevels); err != nil {
			return nil, lockSQLError("scan working-copy lock", targetPath, err)
		}
		if lockCovers(existing, existingLevels, relpath) || lockCovers(relpath, levels, existing) {
			return nil, svn.NewError(svn.ErrWCLocked, targetPath)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, lockSQLError("iterate working-copy locks", targetPath, err)
	}
	if err := rows.Close(); err != nil {
		return nil, lockSQLError("close working-copy lock query", targetPath, err)
	}
	if _, err := transaction.ExecContext(ctx, `INSERT INTO WC_LOCK (wc_id, local_dir_relpath, locked_levels) VALUES (?, ?, ?)`, database.wcID, relpath, levels); err != nil {
		return nil, svn.Wrap(svn.ErrWCLocked, err.Error(), err)
	}
	if err := transaction.Commit(); err != nil {
		return nil, lockSQLError("commit working-copy lock", targetPath, err)
	}
	return &WCLock{database: database, relpath: relpath}, nil
}

// Release drops the write lock. Releasing an already released lock is a no-op.
func (lock *WCLock) Release(ctx context.Context) error {
	if lock == nil || lock.released {
		return nil
	}
	result, err := lock.database.sql.ExecContext(ctx, `DELETE FROM WC_LOCK WHERE wc_id = ? AND local_dir_relpath = ?`, lock.database.wcID, lock.relpath)
	if err != nil {
		return lockSQLError("release working-copy lock", lock.relpath, err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return svn.NewError(svn.ErrWCNotLocked, lock.relpath)
	}
	lock.released = true
	return nil
}

func lockSQLError(operation, target string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return fmt.Errorf("%s for %q: %w", operation, target, err)
}

func lockCovers(lockPath string, levels int, candidate string) bool {
	if lockPath == candidate {
		return true
	}
	prefix := lockPath
	if prefix != "" {
		prefix += "/"
	}
	if !strings.HasPrefix(candidate, prefix) {
		return false
	}
	remainder := strings.TrimPrefix(candidate, prefix)
	distance := strings.Count(path.Clean(remainder), "/") + 1
	return levels < 0 || distance <= levels
}
