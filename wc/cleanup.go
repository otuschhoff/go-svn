package wc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	vacuumPristinesSavepoint = "SAVEPOINT vacuum_pristines"
	vacuumPristinesRollback  = "ROLLBACK TO SAVEPOINT vacuum_pristines"
	vacuumPristinesRelease   = "RELEASE SAVEPOINT vacuum_pristines"
)

// CleanupOptions selects the cleanup target, removal policy and notifications.
type CleanupOptions struct {
	RemoveUnversioned bool
	RemoveIgnored     bool
	VacuumPristines   bool
	IncludeExternals  bool
	KeepLocks         bool // fail when another client has locked the target; implied by the removals
	Target            string
	Notify            func(path string, external bool)
}

// Cleanup recovers interrupted operations and removes unreferenced pristines.
func (database *Database) Cleanup(ctx context.Context) error {
	return database.CleanupWithOptions(ctx, CleanupOptions{VacuumPristines: true})
}

func (database *Database) cleanupTarget(ctx context.Context, target string) (string, error) {
	if !database.writable {
		return "", svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	if target == "" {
		target = database.wcRoot
	}
	info, err := database.Info(ctx, target)
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && info.Kind != svn.NodeDir {
		return "", svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy directory", absolutePath(target)))
	}
	return target, err
}

// CleanupWithOptions recovers the working copy or removes selected paths under a write lock.
func (database *Database) CleanupWithOptions(ctx context.Context, options CleanupOptions) (result error) {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	target, err := database.cleanupTarget(ctx, options.Target)
	if err != nil {
		return err
	}
	removing := options.RemoveUnversioned || options.RemoveIgnored
	root, err := database.cleanupRoot(ctx, target, !removing && !options.KeepLocks)
	if err != nil {
		return err
	}
	lock, err := database.AcquireLock(ctx, root, -1)
	if err != nil {
		return err
	}
	defer func() {
		if err := lock.Release(withoutCancel(ctx)); err != nil {
			result = errors.Join(result, err)
		}
	}()
	if err := database.recoverWorkingCopy(ctx, root); err != nil {
		return err
	}
	if removing || options.IncludeExternals {
		if err := database.cleanupPaths(ctx, target, options); err != nil {
			return err
		}
	}
	// Another client can add texts while it holds the lock of another directory.
	if options.VacuumPristines && lock.relpath == "" {
		return database.vacuumPristines(ctx)
	}
	return nil
}

// cleanupRoot returns the directory to lock for a cleanup of target: the parent whose
// lock covers target, or target. It can break the locks there and below
// (libsvn_wc/cleanup.c: cleanup_internal).
func (database *Database) cleanupRoot(ctx context.Context, target string, breakLocks bool) (string, error) {
	relpath, err := database.localRelpath(target)
	if err != nil {
		return "", err
	}
	root := relpath
	rows, err := database.sql.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return "", sqlTargetError("list working-copy locks for", target, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var levels int
		if err := rows.Scan(&name, &levels); err != nil {
			return "", sqlTargetError("scan working-copy lock for", target, err)
		}
		if len(name) < len(root) && lockCovers(name, levels, relpath) {
			root = name
		}
	}
	if err := rows.Err(); err != nil {
		return "", sqlTargetError("iterate working-copy locks for", target, err)
	}
	if err := rows.Close(); err != nil {
		return "", sqlTargetError("close working-copy lock query for", target, err)
	}
	if breakLocks {
		if _, err := database.sql.ExecContext(ctx, `DELETE FROM WC_LOCK WHERE wc_id = ?1 AND (?2 = '' OR local_dir_relpath = ?2 OR substr(local_dir_relpath, 1, length(?2) + 1) = ?2 || '/')`, database.wcID, root); err != nil {
			return "", fmt.Errorf("clear working copy locks: %w", err)
		}
	}
	return filepath.Join(database.wcRoot, filepath.FromSlash(root)), nil
}

func (database *Database) recoverWorkingCopy(ctx context.Context, target string) error {
	if err := os.MkdirAll(filepath.Join(database.wcRoot, adminDirName, adminTmpDirName), workingDirectoryMode); err != nil {
		return fmt.Errorf("create admin tmp dir: %w", err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		return err
	}
	return database.repairTimestamps(ctx, target)
}

func (database *Database) cleanupPaths(ctx context.Context, target string, options CleanupOptions) error {
	var removals, externals []string
	statusOptions := StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}
	if database.callbacks != nil {
		statusOptions.Config = database.callbacks.Config
	}
	err := database.Status(ctx, target, statusOptions, func(status *Status) error {
		switch {
		case status.NodeStatus == StatusUnversioned && options.RemoveUnversioned,
			status.NodeStatus == StatusIgnored && options.RemoveIgnored:
			removals = append(removals, status.Path)
		case status.NodeStatus == StatusExternal && options.IncludeExternals:
			externals = append(externals, status.Path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(removals, func(left, right string) int { return cmp.Compare(len(right), len(left)) })
	for _, name := range removals {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.RemoveAll(name); err != nil {
			return fmt.Errorf("remove unversioned or ignored path: %w", err)
		}
		if options.Notify != nil {
			options.Notify(name, false)
		}
	}
	return database.cleanupExternals(ctx, externals, options)
}

func (database *Database) cleanupExternals(ctx context.Context, externals []string, options CleanupOptions) error {
	for _, name := range externals {
		if err := ctx.Err(); err != nil {
			return err
		}
		external, err := Open(ctx, name, Options{Writable: true, Callbacks: database.callbacks})
		if err != nil {
			return err
		}
		if options.Notify != nil {
			options.Notify(name, true)
		}
		options.Target = name
		err = external.CleanupWithOptions(ctx, options)
		if closeErr := external.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// vacuumPristines unlinks unreferenced .svn-base files before deleting their
// PRISTINE rows in a single SAVEPOINT so large cleanups avoid N journal fsyncs
// while never orphaning an untracked file on disk if an unlink fails.
func (database *Database) vacuumPristines(ctx context.Context) error {
	checksums, err := database.listUnreferencedPristines(ctx)
	if err != nil || len(checksums) == 0 {
		return err
	}
	removed := make([]string, 0, len(checksums))
	var unlinkErr error
	for _, serialized := range checksums {
		if ctxErr := ctx.Err(); ctxErr != nil {
			unlinkErr = ctxErr
			break
		}
		if err := database.unlinkPristineFile(serialized); err != nil {
			unlinkErr = err
			break
		}
		removed = append(removed, serialized)
	}
	if err := database.deleteVacuumedPristineRows(ctx, removed); err != nil {
		if unlinkErr != nil {
			return unlinkErr
		}
		return err
	}
	return unlinkErr
}

func (database *Database) listUnreferencedPristines(ctx context.Context) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT checksum FROM PRISTINE WHERE refcount <= 0`)
	if err != nil {
		return nil, fmt.Errorf("query unreferenced pristines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var checksums []string
	for rows.Next() {
		var checksum string
		if err := rows.Scan(&checksum); err != nil {
			return nil, fmt.Errorf("scan unreferenced pristine checksum: %w", err)
		}
		checksums = append(checksums, checksum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unreferenced pristines: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close unreferenced pristine rows: %w", err)
	}
	return checksums, nil
}

func (database *Database) unlinkPristineFile(serialized string) error {
	checksum, err := svn.ParseChecksum(serialized)
	if err != nil {
		return nil //nolint:nilerr // corrupt PRISTINE row has no valid file path; still delete the row
	}
	pristineFile := database.pristinePath(checksum)
	if removeErr := os.Remove(pristineFile); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("remove unreferenced pristine %q: %w", pristineFile, removeErr)
	}
	return nil
}

func (database *Database) deleteVacuumedPristineRows(ctx context.Context, removed []string) error {
	if len(removed) == 0 {
		return nil
	}
	noCancel := withoutCancel(ctx)
	if err := database.acquireTxGate(noCancel); err != nil {
		return err
	}
	defer database.releaseTxGate()
	if _, err := database.sql.ExecContext(noCancel, vacuumPristinesSavepoint); err != nil {
		return sqlError("begin pristine vacuum", err)
	}
	stmt, err := database.sql.PrepareContext(noCancel, `DELETE FROM PRISTINE WHERE checksum = ? AND refcount <= 0`)
	if err != nil {
		_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRollback)
		_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRelease)
		return sqlError("prepare pristine vacuum delete", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, serialized := range removed {
		if _, err := stmt.ExecContext(noCancel, serialized); err != nil {
			_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRollback)
			_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRelease)
			return sqlError("delete unreferenced pristine", err)
		}
	}
	if _, err := database.sql.ExecContext(noCancel, vacuumPristinesRelease); err != nil {
		_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRollback)
		_, _ = database.sql.ExecContext(noCancel, vacuumPristinesRelease)
		return sqlError("commit pristine vacuum", err)
	}
	return nil
}
