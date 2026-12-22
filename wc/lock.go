package wc

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// WCLock holds a working-copy write lock until Release.
type WCLock struct { //nolint:revive // The public WCLock name distinguishes working-copy locks from repository locks.
	database *Database
	relpath  string
	released bool
}

// AcquireLock locks targetPath and up to levels of descendants. Negative levels lock the entire subtree.
func (database *Database) AcquireLock(ctx context.Context, targetPath string, levels int) (*WCLock, error) {
	if !database.writable {
		return nil, fmt.Errorf("%w: database is read-only", svn.ErrWCNotLocked)
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	transaction, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, errctx.Wrap("begin working-copy lock transaction", err)
	}
	defer func() { _ = transaction.Rollback() }()
	rows, err := transaction.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return nil, errctx.Wrap("list working-copy locks", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var existing string
		var existingLevels int
		if err := rows.Scan(&existing, &existingLevels); err != nil {
			return nil, errctx.Wrap("read working-copy lock", err)
		}
		if lockCovers(existing, existingLevels, relpath) || lockCovers(relpath, levels, existing) {
			return nil, fmt.Errorf("%w: %s", svn.ErrWCLocked, targetPath)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, errctx.Wrap("iterate working-copy locks", err)
	}
	if err := rows.Close(); err != nil {
		return nil, errctx.Wrap("close working-copy lock query", err)
	}
	if _, err := transaction.ExecContext(ctx, `INSERT INTO WC_LOCK (wc_id, local_dir_relpath, locked_levels) VALUES (?, ?, ?)`, database.wcID, relpath, levels); err != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrWCLocked, err)
	}
	if err := transaction.Commit(); err != nil {
		return nil, errctx.Wrap("commit working-copy lock", err)
	}
	return &WCLock{database: database, relpath: relpath}, nil
}

// Release drops the write lock. Releasing a lock more than once is harmless.
func (lock *WCLock) Release(ctx context.Context) error {
	if lock == nil || lock.released {
		return nil
	}
	result, err := lock.database.sql.ExecContext(ctx, `DELETE FROM WC_LOCK WHERE wc_id = ? AND local_dir_relpath = ?`, lock.database.wcID, lock.relpath)
	if err != nil {
		return errctx.Wrap("release working-copy lock", err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return fmt.Errorf("%w: %s", svn.ErrWCNotLocked, lock.relpath)
	}
	lock.released = true
	return nil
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
