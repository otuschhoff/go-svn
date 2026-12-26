package wc

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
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
	if database == nil || database.sql == nil {
		return nil, svn.ErrIncorrectParams
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !database.writable {
		return nil, svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	transaction, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, sqlTargetError("begin working-copy lock transaction for", targetPath, err)
	}
	defer func() { _ = transaction.Rollback() }()
	rows, err := transaction.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("list working-copy locks for", targetPath, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var existing string
		var existingLevels int
		if err := rows.Scan(&existing, &existingLevels); err != nil {
			return nil, sqlTargetError("scan working-copy lock for", targetPath, err)
		}
		if lockCovers(existing, existingLevels, relpath) || lockCovers(relpath, levels, existing) {
			owner := svn.NewError(svn.ErrWCLocked, fmt.Sprintf("'%s' is already locked.", filepath.Join(database.wcRoot, filepath.FromSlash(existing))))
			return nil, svn.Wrap(svn.ErrWCLocked, fmt.Sprintf("Working copy '%s' locked.", absolutePath(targetPath)), owner)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, sqlTargetError("iterate working-copy locks for", targetPath, err)
	}
	if err := rows.Close(); err != nil {
		return nil, sqlTargetError("close working-copy lock query for", targetPath, err)
	}
	if _, err := transaction.ExecContext(ctx, `INSERT INTO WC_LOCK (wc_id, local_dir_relpath, locked_levels) VALUES (?, ?, ?)`, database.wcID, relpath, levels); err != nil {
		return nil, svn.Wrap(svn.ErrWCLocked, err.Error(), err)
	}
	if err := transaction.Commit(); err != nil {
		return nil, sqlTargetError("commit working-copy lock for", targetPath, err)
	}
	return &WCLock{database: database, relpath: relpath}, nil
}

// LockDirectory returns the directory to lock for a change of targetPath: the directory itself or the nearest one above it.
// With anchor that of a directory is its parent, unless it is switched or the root of the working copy.
// Ported from libsvn_wc/lock.c: svn_wc__acquire_write_lock.
func (database *Database) LockDirectory(ctx context.Context, targetPath string, anchor bool) (string, error) {
	if database == nil || database.sql == nil {
		return "", svn.ErrIncorrectParams
	}
	if ctx == nil {
		ctx = context.Background()
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return "", err
	}
	for relpath != "" {
		info, err := database.InfoIncludingConflicts(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return "", err
		}
		if err == nil && info.Kind == svn.NodeDir && (!anchor || database.isSwitched(ctx, info)) {
			break
		}
		relpath, anchor = svnpath.RelpathDirname(relpath), false
	}
	return filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), nil
}

// WithLock runs operation while it holds the write lock of LockDirectory and everything below it.
func (database *Database) WithLock(ctx context.Context, targetPath string, anchor bool, operation func() error) (resultErr error) {
	if operation == nil {
		return svn.ErrIncorrectParams
	}
	if ctx == nil {
		ctx = context.Background()
	}
	directory, err := database.LockDirectory(ctx, targetPath, anchor)
	if err != nil {
		return err
	}
	lock, err := database.AcquireLock(ctx, directory, -1)
	if err != nil {
		return err
	}
	defer func() {
		if releaseErr := lock.Release(context.WithoutCancel(ctx)); releaseErr != nil && resultErr == nil {
			resultErr = releaseErr
		}
	}()
	return operation()
}

// Release drops the write lock. Releasing an already released lock is a no-op.
func (lock *WCLock) Release(ctx context.Context) error {
	if lock == nil || lock.released {
		return nil
	}
	if lock.database == nil || lock.database.sql == nil {
		return svn.ErrIncorrectParams
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := lock.database.sql.ExecContext(ctx, `DELETE FROM WC_LOCK WHERE wc_id = ? AND local_dir_relpath = ?`, lock.database.wcID, lock.relpath)
	if err != nil {
		return sqlTargetError("release working-copy lock for", lock.relpath, err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return svn.NewError(svn.ErrWCNotLocked, lock.relpath)
	}
	lock.released = true
	return nil
}

func lockCovers(lockPath string, levels int, candidate string) bool {
	if lockPath == candidate {
		return true
	}
	remainder := candidate
	if lockPath != "" {
		if len(candidate) <= len(lockPath) || candidate[len(lockPath)] != '/' || !strings.HasPrefix(candidate, lockPath) {
			return false
		}
		remainder = candidate[len(lockPath)+1:]
	}
	distance := strings.Count(path.Clean(remainder), "/") + 1
	return levels < 0 || distance <= levels
}
