package wc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

const (
	revertClearSavepoint             = "SAVEPOINT revert_clear"
	revertClearRollback              = "ROLLBACK TO SAVEPOINT revert_clear"
	revertClearRelease               = "RELEASE SAVEPOINT revert_clear"
	execPermissionBits   os.FileMode = 0o111
)

// Revert restores local working-copy modifications at targetPath to their base state.
func (database *Database) Revert(ctx context.Context, targetPath string, options RevertOptions) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthEmpty
	}
	paths, err := database.revertPaths(ctx, relpath, options.Depth)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", absolutePath(targetPath)))
	}
	if options.Depth == svn.DepthInfinity && len(options.Changelists) == 0 {
		if err = database.checkRevertParent(ctx, targetPath, relpath); err != nil {
			return err
		}
	}
	selected, changed, conflicts, err := database.selectRevertTargets(ctx, relpath, paths, options)
	if err != nil {
		return err
	}
	if err = database.rejectSymlinkParents(selected); err != nil {
		return err
	}
	if err = database.fetchTextBases(ctx, relpath, selected, options); err != nil {
		return err
	}
	raised, err := database.resolveRevertConflicts(ctx, conflicts, options.Depth)
	if err != nil {
		return err
	}
	addedPaths, copiedDirs, err := database.clearRevertedNodes(ctx, relpath, selected, options)
	if err != nil {
		return err
	}
	if err = database.removeRevertedAdditions(ctx, addedPaths, copiedDirs); err != nil {
		return err
	}
	if err = database.restoreRevertedNodes(ctx, selected, options); err != nil {
		return err
	}
	if err = database.RunWorkQueue(ctx); err != nil {
		return err
	}
	database.emitRevertNotifications(changed, raised, options)
	return nil
}

// rejectSymlinkParents fails before any change. svn follows a symlink in the place of a directory,
// and so changes files elsewhere.
func (database *Database) rejectSymlinkParents(paths []string) error {
	for _, current := range paths {
		if current == "" { // The working copy itself may be reached through a symlink.
			continue
		}
		if _, err := database.resolveWorkPath(current); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) selectRevertTargets(ctx context.Context, relpath string, paths []string, options RevertOptions) ([]string, []string, []string, error) {
	var changed, conflicts, obstructions []string
	selected := paths[:0]
	for _, current := range paths {
		if hasPrefixDir(obstructions, current) {
			continue
		}
		keep, conflicted, modified, obstructed, err := database.evaluateRevertPath(ctx, relpath, current, options)
		if err != nil {
			return nil, nil, nil, err
		}
		if obstructed {
			obstructions = append(obstructions, current)
			continue
		}
		if !keep {
			continue
		}
		p := filepath.Join(database.wcRoot, filepath.FromSlash(current))
		selected = append(selected, current)
		if conflicted {
			conflicts = append(conflicts, p)
		}
		if modified && options.Notify != nil {
			changed = append(changed, p)
		}
	}
	return selected, changed, conflicts, nil
}

func (database *Database) evaluateRevertPath(ctx context.Context, relpath, current string, options RevertOptions) (bool, bool, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, false, false, err
	}
	p := filepath.Join(database.wcRoot, filepath.FromSlash(current))
	info, err := database.InfoIncludingConflicts(ctx, p)
	if err != nil {
		return false, false, false, false, err
	}
	// Nested working copies must be checked before matchesRevertFilter:
	// directories are excluded from changelists, so filtering first would
	// allow a --cl revert to descend into an obstructing checkout. Checking
	// every directory first also matches svn 1.15.0 on unreadable directories.
	nested, err := isNestedWorkingCopy(current, p, info)
	if err != nil {
		return false, false, false, false, err
	}
	if nested {
		if options.Skip != nil {
			options.Skip(p)
		}
		return false, false, false, true, nil
	}
	if info.Schedule == ScheduleDelete && info.Conflict == nil && info.OperationDepth < revertDepth(relpath, current, options) {
		// Deleted with a directory above the target: only property edits, which older versions kept, can be reverted.
		var edited bool
		err = database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=? AND properties IS NOT NULL)`, database.wcID, current).Scan(&edited)
		if err != nil {
			return false, false, false, false, sqlTargetError("check property edits of", current, err)
		}
		if !edited {
			return false, false, false, false, nil
		}
	}
	if !matchesRevertFilter(current, relpath, info, options) {
		return false, false, false, false, nil
	}
	if err = database.checkRevertAddedDirDepth(ctx, current, info, options.Depth); err != nil {
		return false, false, false, false, err
	}
	keep, modified, err := database.classifyRevertTarget(ctx, relpath, p, info, options)
	return keep, info.Conflict != nil, modified, false, err
}

// checkRevertParent rejects a target that a directory above it added, copied or deleted.
// Ported from libsvn_wc/wc_db.c: op_revert_recursive_txn.
func (database *Database) checkRevertParent(ctx context.Context, targetPath, relpath string) error {
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return err
	}
	if info.OperationDepth > 0 && info.OperationDepth != relpathDepth(relpath) {
		return svn.NewError(svn.ErrWCInvalidOperationDepth, fmt.Sprintf("Can't revert '%s' without reverting parent", info.Path))
	}
	return nil
}

// revertDepth is the lowest operation depth that the revert of current removes.
// A changelist filter reverts each node on its own, not as a part of the target.
func revertDepth(relpath, current string, options RevertOptions) int {
	if len(options.Changelists) != 0 {
		relpath = current
	}
	return max(1, relpathDepth(relpath))
}

func hasPrefixDir(roots []string, current string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return len(current) > len(root) && current[len(root)] == '/' && strings.HasPrefix(current, root)
	})
}

func isNestedWorkingCopy(current, p string, info *Info) (bool, error) {
	if current == "" {
		return false, nil
	}
	stat, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", p, err)
	}
	if !stat.IsDir() {
		return false, nil
	}
	nested, err := containsWorkingCopy(p)
	// svn reverts the metadata of a deleted or replaced file even if a working copy is in its place.
	return nested && (info.Kind == svn.NodeDir || info.Presence == PresenceNotPresent || info.Schedule == ScheduleNormal), err
}

// containsWorkingCopy reports whether a directory is the root of a working copy of any format.
func containsWorkingCopy(directory string) (bool, error) {
	for _, name := range []string{wcDBFileName, "entries"} {
		stat, err := os.Lstat(filepath.Join(directory, adminDirName, name))
		if err == nil && stat.Mode().IsRegular() {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false, fmt.Errorf("inspect directory %s: %w", directory, err)
		}
	}
	return false, nil
}

func matchesRevertFilter(current, relpath string, info *Info, options RevertOptions) bool {
	if len(options.Changelists) != 0 && !slices.Contains(options.Changelists, info.Changelist) {
		return false
	}
	return !info.FileExternal || current == relpath
}

func (database *Database) checkRevertAddedDirDepth(ctx context.Context, current string, info *Info, depth svn.Depth) error {
	if info.Kind != svn.NodeDir || info.OperationDepth <= 0 || info.Schedule == ScheduleDelete || info.OperationDepth != relpathDepth(current) || depth == svn.DepthInfinity {
		return nil
	}
	var children bool
	err := database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM NODES_CURRENT WHERE wc_id=? AND parent_relpath=? AND op_depth>0 AND presence!='base-deleted')`, database.wcID, current).Scan(&children)
	if err != nil {
		return sqlTargetError("check added dir children for", current, err)
	}
	if children {
		return svn.NewError(svn.ErrWCInvalidOperationDepth, "Try 'svn revert --depth infinity' instead?")
	}
	return nil
}

func (database *Database) classifyRevertTarget(ctx context.Context, relpath, p string, info *Info, options RevertOptions) (bool, bool, error) {
	if options.Notify == nil && len(info.BaseProperties[props.Keywords]) == 0 {
		return true, false, nil
	}
	st, err := database.statusForInfo(ctx, info)
	if err != nil {
		return false, false, err
	}
	modified := st.NodeStatus != StatusNormal || st.PropertyStatus != StatusNormal || st.Conflicted || info.Copied && info.OperationDepth >= revertDepth(relpath, info.RelativePath, options)
	if !modified && info.Kind == svn.NodeFile {
		skip, modeChanged := checkRevertFileMode(p, info)
		if skip {
			return false, false, nil
		}
		modified = modeChanged
	}
	if !modified && info.Checksum != nil && len(info.BaseProperties[props.Keywords]) != 0 && len(info.BaseProperties[props.Special]) == 0 {
		modified, err = database.expandedKeywordsModified(ctx, p)
		if err != nil {
			return false, false, err
		}
	}
	return true, modified, nil
}

func checkRevertFileMode(p string, info *Info) (bool, bool) {
	stat, err := os.Lstat(p)
	if err != nil || !stat.Mode().IsRegular() {
		return false, false
	}
	readonly := len(info.WorkingProperties[props.NeedsLock]) != 0 && info.Lock == nil && !info.Copied
	modeChanged := (stat.Mode()&writePermissionBits == 0) != readonly || (stat.Mode()&execPermissionBits != 0) != (len(info.WorkingProperties[props.Executable]) != 0)
	if modeChanged {
		return false, true
	}
	unchangedKeywords := info.OperationDepth == 0 && stat.Size() == info.TranslatedSize && !info.LastModified.IsZero() && stat.ModTime().UnixMicro() == info.LastModified.UnixMicro() && len(info.BaseProperties[props.Keywords]) != 0
	return unchangedKeywords, false
}

func (database *Database) expandedKeywordsModified(ctx context.Context, p string) (bool, error) {
	// Status contracts keywords; revert must compare the expanded bytes.
	base, err := database.OpenTranslatedTextBase(ctx, p)
	if err != nil {
		return false, err
	}
	bufPtr := acquireCopyBuf()
	defer releaseCopyBuf(bufPtr)
	want := sha256.New()
	_, err = io.CopyBuffer(want, base, *bufPtr)
	_ = base.Close()
	if err != nil {
		return false, fmt.Errorf("hash translated base: %w", err)
	}
	file, err := os.Open(p) //nolint:gosec // validated WC path
	if err != nil {
		return false, fmt.Errorf("open working file %s: %w", p, err)
	}
	got := sha256.New()
	_, err = io.CopyBuffer(got, file, *bufPtr)
	_ = file.Close()
	if err != nil {
		return false, fmt.Errorf("hash working file %s: %w", p, err)
	}
	var wantSum, gotSum [sha256.Size]byte
	return !bytes.Equal(want.Sum(wantSum[:0]), got.Sum(gotSum[:0])), nil
}

func (database *Database) resolveRevertConflicts(ctx context.Context, conflicts []string, depth svn.Depth) ([]notify.Notify, error) {
	var raised []notify.Notify
	for _, p := range conflicts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if depth == svn.DepthEmpty {
			if err := database.collectMovedChildrenOnRevert(ctx, p, &raised); err != nil {
				return nil, err
			}
		}
		if err := database.resolveWithChoice(ctx, p, ConflictWorking); err != nil {
			return nil, err
		}
	}
	return raised, nil
}

func (database *Database) collectMovedChildrenOnRevert(ctx context.Context, p string, raised *[]notify.Notify) error {
	info, err := database.InfoIncludingConflicts(ctx, p)
	if err != nil {
		return err
	}
	if info.Kind != svn.NodeDir || info.Conflict == nil || !info.Conflict.hidesMoves() || info.Conflict.Operation != "update" {
		return nil
	}
	_, err = database.movedChildren(ctx, info.RelativePath, info.Revision, func(n notify.Notify) {
		*raised = append(*raised, n)
	})
	return err
}

// clearRevertedNodes clears NODES and ACTUAL_NODE rows inside a single
// SAVEPOINT so recursive reverts commit atomically in one SQLite fsync.
func (database *Database) clearRevertedNodes(ctx context.Context, relpath string, paths []string, options RevertOptions) ([]string, map[string]bool, error) {
	if err := database.acquireTxGate(ctx); err != nil {
		return nil, nil, err
	}
	defer database.releaseTxGate()
	if _, err := database.sql.ExecContext(ctx, revertClearSavepoint); err != nil {
		return nil, nil, sqlError("begin revert metadata clear", err)
	}
	committed := false
	defer func() {
		if !committed {
			noCancel := context.WithoutCancel(ctx)
			_, _ = database.sql.ExecContext(noCancel, revertClearRollback)
			_, _ = database.sql.ExecContext(noCancel, revertClearRelease)
		}
	}()
	var addedPaths []string
	copiedDirs := map[string]bool{}
	for _, current := range paths {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		minDepth := revertDepth(relpath, current, options)
		kind, added, err := database.queryRevertAddedKind(ctx, current, minDepth, options.RemoveAdded)
		if err != nil {
			return nil, nil, err
		}
		if added {
			copiedDirs[current] = kind == svn.NodeDir.String()
			addedPaths = append(addedPaths, current)
		}
		if err = database.clearRevertedRow(ctx, current, minDepth, options.Depth); err != nil {
			return nil, nil, err
		}
	}
	if _, err := database.sql.ExecContext(context.WithoutCancel(ctx), revertClearRelease); err != nil {
		return nil, nil, sqlError("commit revert metadata clear", err)
	}
	committed = true
	return addedPaths, copiedDirs, nil
}

func (database *Database) queryRevertAddedKind(ctx context.Context, current string, minDepth int, removeAdded bool) (string, bool, error) {
	// revert.c: remove copied directories bottom-up only if empty.
	var kind string
	err := database.sql.QueryRowContext(ctx, `SELECT kind FROM NODES_CURRENT n WHERE n.wc_id=? AND n.local_relpath=? AND n.op_depth>=?
 AND (? OR (n.presence='normal' AND n.repos_id IS NOT NULL))
 AND NOT EXISTS (SELECT 1 FROM NODES_BASE b WHERE b.wc_id=n.wc_id AND b.local_relpath=n.local_relpath)`,
		database.wcID, current, minDepth, removeAdded).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, sqlTargetError("query added node kind for", current, err)
	}
	return kind, true, nil
}

func (database *Database) clearRevertedRow(ctx context.Context, current string, minDepth int, depth svn.Depth) error {
	// wc_db.c: a shallow revert makes each remaining delete a separate operation.
	if depth != svn.DepthInfinity && current != "" {
		if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET op_depth=op_depth+1 WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND op_depth=? AND presence='base-deleted'`, database.wcID, descendantPattern(current), relpathDepth(current)); err != nil {
			return sqlTargetError("shift shallow delete depth for", current, err)
		}
	}
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND moved_to=?`, database.wcID, current); err != nil {
		return sqlTargetError("clear moved_to for", current, err)
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth>=?`, database.wcID, current, minDepth); err != nil {
		return sqlTargetError("delete reverted nodes for", current, err)
	}
	if _, err := database.sql.ExecContext(ctx, `UPDATE ACTUAL_NODE SET properties=NULL, conflict_old=NULL, conflict_new=NULL,
		conflict_working=NULL, prop_reject=NULL, text_mod=NULL, tree_conflict_data=NULL, conflict_data=NULL,
		older_checksum=NULL, left_checksum=NULL, right_checksum=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, current); err != nil {
		return sqlTargetError("clear actual node for", current, err)
	}
	// Match svn 1.15.0: keep the changelist when any NODES row remains
	// (including a not-present BASE row from a previously committed deletion).
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=? AND (changelist IS NULL
 OR NOT EXISTS (SELECT 1 FROM NODES n WHERE n.wc_id=ACTUAL_NODE.wc_id AND n.local_relpath=ACTUAL_NODE.local_relpath))`, database.wcID, current); err != nil {
		return sqlTargetError("prune actual node for", current, err)
	}
	return nil
}

func (database *Database) removeRevertedAdditions(ctx context.Context, addedPaths []string, copiedDirs map[string]bool) error {
	if len(addedPaths) == 0 {
		return nil
	}
	root, err := os.OpenRoot(database.wcRoot)
	if err != nil {
		return fmt.Errorf("open wc root: %w", err)
	}
	defer func() { _ = root.Close() }()
	for _, added := range slices.Backward(addedPaths) {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := filepath.FromSlash(added)
		stat, err := root.Lstat(name)
		if err == nil && stat.IsDir() == copiedDirs[added] {
			err = root.Remove(name)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) && (!copiedDirs[added] || !errors.Is(err, os.ErrExist)) {
			return fmt.Errorf("remove reverted addition %s: %w", added, err)
		}
	}
	return nil
}

func (database *Database) restoreRevertedNodes(ctx context.Context, paths []string, options RevertOptions) error {
	var obstructions []string
	for _, current := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if hasPrefixDir(obstructions, current) {
			continue
		}
		var kind string
		err := database.sql.QueryRowContext(ctx, `SELECT kind FROM NODES_CURRENT WHERE wc_id=? AND local_relpath=? AND presence='normal'`, database.wcID, current).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return sqlTargetError("query restored node kind for", current, err)
		}
		blocked, err := database.clearRevertObstruction(ctx, current, kind == svn.NodeDir.String(), options.Skip)
		if err != nil {
			return err
		}
		if blocked {
			obstructions = append(obstructions, current)
			continue
		}
		if kind == svn.NodeDir.String() {
			if err = os.MkdirAll(filepath.Join(database.wcRoot, filepath.FromSlash(current)), workingDirectoryMode); err != nil {
				return fmt.Errorf("restore directory %s: %w", current, err)
			}
		} else if _, err = database.Enqueue(ctx, WorkItem(workFileInstall, current, "0", "1")); err != nil {
			return err
		}
	}
	return nil
}

// clearRevertObstruction removes an item of the wrong kind from the place of a restored node, with all
// its content. It reports whether an item stays: a symlink in the place of a directory, or a working copy.
//
// Ported from subversion/libsvn_wc/revert.c (1.15.0): revert_wc_data.
func (database *Database) clearRevertObstruction(ctx context.Context, relpath string, wantDir bool, skip func(string)) (bool, error) {
	name := database.absolutePath(relpath)
	stat, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect reverted path %s: %w", relpath, err)
	}
	if stat.IsDir() && relpath != "" {
		if blocked, inspectErr := containsWorkingCopy(name); blocked || inspectErr != nil {
			if blocked && skip != nil {
				skip(name)
			}
			return blocked, inspectErr
		}
	}
	symlink := stat.Mode()&os.ModeSymlink != 0
	if symlink && wantDir {
		return true, nil
	}
	// Windows cannot rename a file over a symlink that was made for a directory, whatever it points to now.
	if stat.IsDir() == wantDir && !symlink {
		return false, nil
	}
	return false, database.removeObstruction(ctx, relpath, wantDir)
}

// fetchTextBases fetches the text bases that the reverted files will have and that are not stored locally.
// It runs before any change, because nothing may be lost if it fails.
func (database *Database) fetchTextBases(ctx context.Context, relpath string, paths []string, options RevertOptions) error {
	if database.StorePristine() {
		return nil
	}
	for _, current := range paths {
		var serialized sql.NullString
		err := database.sql.QueryRowContext(ctx, `SELECT CASE WHEN presence='normal' THEN checksum END FROM NODES
 WHERE wc_id=? AND local_relpath=? AND op_depth<? ORDER BY op_depth DESC LIMIT 1`, database.wcID, current, revertDepth(relpath, current, options)).Scan(&serialized)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !serialized.Valid {
			continue
		}
		if err != nil {
			return sqlTargetError("query restored text base of", current, err)
		}
		checksum, err := svn.ParseChecksum(serialized.String)
		if err != nil {
			return svn.Wrap(svn.ErrWCCorrupt, err.Error(), err)
		}
		if err = database.storeTextBase(ctx, checksum); err != nil {
			return err
		}
	}
	return nil
}

// storeTextBase also stores a text base that is read from a working file, which the revert may change or remove.
func (database *Database) storeTextBase(ctx context.Context, checksum svn.Checksum) error {
	base, err := database.OpenPristine(ctx, checksum)
	if err != nil {
		return err
	}
	if _, inMemory := base.(memoryBase); inMemory {
		_, err = database.installPristineReader(ctx, base)
	}
	if closeErr := base.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("close text base: %w", closeErr)
	}
	return err
}

// closeTextBase only checks that a text base can be opened, which fetches it if necessary.
func closeTextBase(base io.ReadCloser, err error) error {
	if err != nil {
		return err
	}
	if err = base.Close(); err != nil {
		return fmt.Errorf("close text base: %w", err)
	}
	return nil
}

// removeObstruction stays inside of the working copy, even if a directory above is replaced meanwhile.
func (database *Database) removeObstruction(ctx context.Context, relpath string, wantDir bool) error {
	if !wantDir {
		if err := closeTextBase(database.OpenTextBase(ctx, database.absolutePath(relpath))); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(database.wcRoot)
	if err != nil {
		return fmt.Errorf("open wc root: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err = root.RemoveAll(filepath.FromSlash(relpath)); err != nil {
		return fmt.Errorf("remove obstruction of %s: %w", relpath, err)
	}
	return nil
}

func (database *Database) emitRevertNotifications(changed []string, raised []notify.Notify, options RevertOptions) {
	if options.Notify != nil {
		for _, p := range changed {
			options.Notify(p)
		}
	}
	if database.callbacks != nil && database.callbacks.Notify != nil {
		for _, n := range raised {
			database.callbacks.Notify(n)
		}
	}
}

func (database *Database) revertPaths(ctx context.Context, relpath string, depth svn.Depth) ([]string, error) {
	condition, arguments, err := revertPathFilter(database.wcID, relpath, depth)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // condition is chosen from a fixed set of parameterized SQL clauses in revertPathFilter
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath FROM (
 SELECT local_relpath,parent_relpath,kind FROM NODES_CURRENT WHERE wc_id=?
 UNION SELECT local_relpath,parent_relpath,'unknown' FROM ACTUAL_NODE WHERE wc_id=? AND conflict_data IS NOT NULL AND NOT EXISTS(SELECT 1 FROM NODES_CURRENT n WHERE n.wc_id=ACTUAL_NODE.wc_id AND n.local_relpath=ACTUAL_NODE.local_relpath)
 ) WHERE `+condition+` ORDER BY LENGTH(local_relpath), local_relpath`, append([]any{database.wcID}, arguments...)...)
	if err != nil {
		return nil, sqlTargetError("query revert paths for", relpath, err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var current string
		if err = rows.Scan(&current); err != nil {
			return nil, sqlTargetError("scan revert path for", relpath, err)
		}
		paths = append(paths, current)
	}
	if err = rows.Err(); err != nil {
		return nil, sqlTargetError("iterate revert paths for", relpath, err)
	}
	return paths, nil
}

func revertPathFilter(wcID int64, relpath string, depth svn.Depth) (string, []any, error) {
	switch depth {
	case svn.DepthEmpty:
		return "local_relpath=?", []any{wcID, relpath}, nil
	case svn.DepthFiles:
		return "(local_relpath=? OR (parent_relpath=? AND kind!='dir'))", []any{wcID, relpath, relpath}, nil
	case svn.DepthImmediates:
		return "(local_relpath=? OR parent_relpath=?)", []any{wcID, relpath, relpath}, nil
	case svn.DepthInfinity:
		return "(local_relpath=? OR local_relpath LIKE ? ESCAPE '#')", []any{wcID, relpath, descendantPattern(relpath)}, nil
	case svn.DepthUnknown, svn.DepthExclude:
		return "", nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid revert depth %s", depth))
	}
	return "", nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid revert depth %s", depth))
}

// Resolve marks conflicts at targetPath as resolved using ConflictWorking.
func (database *Database) Resolve(ctx context.Context, targetPath string) error {
	return database.ResolveWithChoice(ctx, targetPath, ConflictWorking)
}

// ResolveWithChoice resolves text, property, and tree conflicts at targetPath
// according to choice.
func (database *Database) ResolveWithChoice(ctx context.Context, targetPath string, choice ConflictChoice) error {
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return err
	}
	if info.Conflict != nil && (info.Conflict.Text || info.Conflict.Property) { // Their files are next to the item.
		if err = database.rejectSymlinkParents([]string{info.RelativePath}); err != nil {
			return err
		}
	}
	if choice == ConflictWorking {
		if err = database.breakHiddenMoves(ctx, targetPath); err != nil {
			return err
		}
	}
	return database.resolveWithChoice(ctx, targetPath, choice)
}

func (database *Database) resolveWithChoice(ctx context.Context, targetPath string, choice ConflictChoice) error {
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return err
	}
	if info.Conflict == nil {
		return database.clearConflict(ctx, info.RelativePath)
	}
	done, err := database.resolveTreeConflictChoice(ctx, info, choice)
	if err != nil || done {
		return err
	}
	markers := []string{info.Conflict.OldPath, info.Conflict.NewPath, info.Conflict.WorkingPath, info.Conflict.PropertyPath}
	if err = database.validateConflictMarkers(info, markers); err != nil {
		return err
	}
	if err = database.resolvePropertyConflictChoice(ctx, info, choice); err != nil {
		return err
	}
	selected, err := resolveTextConflictChoice(targetPath, info, choice)
	if err != nil {
		return err
	}
	if err = installConflictMarker(selected, info.Path); err != nil {
		return err
	}
	if err = removeConflictMarkers(slices.DeleteFunc(markers, database.behindSymlink)); err != nil {
		return err
	}
	return database.clearConflict(ctx, info.RelativePath)
}

func (database *Database) resolveTreeConflictChoice(ctx context.Context, info *Info, choice ConflictChoice) (bool, error) {
	if !info.Conflict.Tree {
		return false, nil
	}
	switch choice {
	case ConflictWorking, ConflictMine:
		if choice == ConflictWorking && info.Conflict.Operation == "update" && info.Conflict.TreeReason == "moved-away" && info.MovedTo != "" && !info.Conflict.Text && !info.Conflict.Property {
			return true, database.resolveMovedUpdate(ctx, info, true)
		}
		return false, nil
	case ConflictMineConflict:
		return true, database.resolveMovedUpdate(ctx, info, false)
	case ConflictTheirs:
		if info.Conflict.Operation == "merge" || info.Presence == PresenceNotPresent {
			return false, svn.ErrClientConflictOptionNotApplicable
		}
		return false, database.resolveTreeWithIncoming(ctx, info)
	case ConflictBase:
		return false, svn.NewError(svn.ErrClientConflictOptionNotApplicable, "base is not a tree-conflict resolution choice")
	case ConflictPostpone, ConflictTheirsConflict:
		return false, svn.NewError(svn.ErrClientConflictOptionNotApplicable, "unsupported resolution choice")
	}
	return false, svn.NewError(svn.ErrClientConflictOptionNotApplicable, "unsupported resolution choice")
}

func (database *Database) validateConflictMarkers(info *Info, markers []string) error {
	// Info has already resolved these paths. Never use a marker outside the victim's directory.
	parent, prefix := filepath.Dir(info.Path), info.Path+"."
	if info.Kind == svn.NodeDir && (info.Path == database.wcRoot || filepath.Dir(info.Conflict.PropertyPath) == info.Path) {
		parent, prefix = info.Path, dirConflictPrefix(info.Path, info.Conflict.PropertyPath)
	}
	for _, marker := range markers {
		if marker != "" && (filepath.Dir(marker) != parent || !strings.HasPrefix(marker, prefix)) {
			return svn.ErrWCCorrupt
		}
	}
	return nil
}

// behindSymlink reports whether a conflict file would be found through a symlink in the place of a directory.
// svn removes the file of that name in the target of the symlink.
func (database *Database) behindSymlink(marker string) bool {
	if marker == "" {
		return false
	}
	relpath, err := filepath.Rel(database.wcRoot, marker)
	if err == nil {
		_, err = database.resolveWorkPath(relpath)
	}
	return errors.Is(err, errTraversesSymlink)
}

func dirConflictPrefix(dirPath, propPath string) string {
	base := filepath.Base(propPath)
	if number, ok := strings.CutPrefix(base, "dir_conflicts."); ok && strings.HasSuffix(number, ".prej") {
		if _, err := strconv.ParseUint(strings.TrimSuffix(number, ".prej"), 10, 64); err == nil {
			return propPath
		}
	}
	return filepath.Join(dirPath, "dir_conflicts.prej")
}

func (database *Database) resolvePropertyConflictChoice(ctx context.Context, info *Info, choice ConflictChoice) error {
	c := info.Conflict
	if !c.Property || (choice != ConflictBase && choice != ConflictTheirs && choice != ConflictTheirsConflict) {
		return nil
	}
	values := c.propertyIncoming
	if choice == ConflictBase {
		values = c.propertyBase
	}
	if values == nil {
		return svn.ErrWCCorrupt
	}
	for _, name := range c.PropertyNames {
		value, ok := values[name]
		if ok && value == nil {
			value = []byte{}
		}
		if err := database.SetProperty(ctx, info.Path, name, value, true); err != nil {
			return err
		}
	}
	return nil
}

func resolveTextConflictChoice(targetPath string, info *Info, choice ConflictChoice) (string, error) {
	if !info.Conflict.Text {
		return "", nil
	}
	switch choice {
	case ConflictWorking:
		return "", nil
	case ConflictMine:
		return info.Conflict.WorkingPath, nil
	case ConflictBase:
		return info.Conflict.OldPath, nil
	case ConflictTheirs:
		return info.Conflict.NewPath, nil
	case ConflictMineConflict, ConflictTheirsConflict:
		return "", resolveTextConflictHunksInPlace(targetPath, info, choice == ConflictMineConflict)
	case ConflictPostpone:
		return "", svn.NewError(svn.ErrClientConflictOptionNotApplicable, "unsupported resolution choice")
	}
	return "", svn.NewError(svn.ErrClientConflictOptionNotApplicable, "unsupported resolution choice")
}

func resolveTextConflictHunksInPlace(targetPath string, info *Info, chooseMine bool) error {
	st, err := os.Lstat(targetPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", targetPath, err)
	}
	if !st.Mode().IsRegular() || props.IsBinaryMIMEType(string(info.WorkingProperties[props.MIMEType])) {
		return svn.ErrClientConflictOptionNotApplicable
	}
	contents, err := os.ReadFile(targetPath) //nolint:gosec // validated WC target path
	if err != nil {
		return fmt.Errorf("read %s: %w", targetPath, err)
	}
	contents = ResolveConflictHunks(contents, chooseMine)
	if err = os.WriteFile(targetPath, contents, 0o644); err != nil { //nolint:gosec // validated WC target path
		return fmt.Errorf("write %s: %w", targetPath, err)
	}
	return nil
}

func installConflictMarker(selected, destination string) error {
	if selected == "" {
		return nil
	}
	marker, err := os.Lstat(selected)
	if err != nil {
		return fmt.Errorf("stat conflict marker %s: %w", selected, err)
	}
	if !marker.Mode().IsRegular() {
		return svn.ErrWCCorrupt
	}
	if err = svnio.Rename(selected, destination); err != nil {
		return fmt.Errorf("install conflict marker %s: %w", destination, err)
	}
	return nil
}

func removeConflictMarkers(markers []string) error {
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("remove conflict marker %s: %w", marker, err)
		}
	}
	return nil
}

func (database *Database) clearConflict(ctx context.Context, relpath string) error {
	_, err := database.sql.ExecContext(ctx, `UPDATE ACTUAL_NODE SET conflict_old=NULL, conflict_new=NULL, conflict_working=NULL,
		prop_reject=NULL, tree_conflict_data=NULL, conflict_data=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
	if err != nil {
		return fmt.Errorf("clear conflict %s: %w", relpath, err)
	}
	return nil
}

// ResolveConflictHunks resolves diff3 conflict markers in contents by keeping
// either the mine or theirs side of each conflicted hunk.
func ResolveConflictHunks(contents []byte, chooseMine bool) []byte {
	lines := bytes.SplitAfter(contents, []byte("\n"))
	result := make([]byte, 0, len(contents))
	for index := 0; index < len(lines); {
		if !bytes.HasPrefix(lines[index], []byte("<<<<<<<")) {
			result = append(result, lines[index]...)
			index++
			continue
		}
		mineEnd, theirsStart, end, ok := findConflictHunk(lines, index+1)
		if !ok {
			return contents
		}
		if chooseMine {
			result = append(result, bytes.Join(lines[index+1:mineEnd], nil)...)
		} else {
			result = append(result, bytes.Join(lines[theirsStart:end], nil)...)
		}
		index = end + 1
	}
	return result
}

func findConflictHunk(lines [][]byte, mineStart int) (int, int, int, bool) {
	mineEnd, sepIdx := findConflictSeparator(lines, mineStart)
	if mineEnd < 0 || sepIdx < 0 {
		return 0, 0, 0, false
	}
	end := findLinePrefix(lines, sepIdx+1, []byte(">>>>>>>"))
	if end < 0 {
		return 0, 0, 0, false
	}
	return mineEnd, sepIdx + 1, end, true
}

func findConflictSeparator(lines [][]byte, start int) (int, int) {
	for i := start; i < len(lines); i++ {
		if bytes.HasPrefix(lines[i], []byte("|||||||")) {
			return i, findLinePrefix(lines, i+1, []byte("======="))
		}
		if bytes.HasPrefix(lines[i], []byte("=======")) {
			return i, i
		}
	}
	return -1, -1
}

func findLinePrefix(lines [][]byte, start int, prefix []byte) int {
	for i := start; i < len(lines); i++ {
		if bytes.HasPrefix(lines[i], prefix) {
			return i
		}
	}
	return -1
}

func (database *Database) resolveTreeWithIncoming(ctx context.Context, info *Info) error {
	if err := database.rejectSymlinkParents([]string{info.RelativePath}); err != nil {
		return err
	}
	baseCount, err := database.clearTreeConflictLayers(ctx, info.RelativePath)
	if err != nil {
		return err
	}
	if err = os.RemoveAll(info.Path); err != nil {
		return fmt.Errorf("remove %s: %w", info.Path, err)
	}
	if baseCount == 0 {
		return nil
	}
	return database.restoreBaseSubtree(ctx, info.RelativePath)
}

func (database *Database) clearTreeConflictLayers(ctx context.Context, relpath string) (int, error) {
	transaction, finishTx, err := database.beginTx(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin tree conflict resolve: %w", err)
	}
	defer finishTx()
	pattern := descendantPattern(relpath)
	if _, err = transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND
		(local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth>0`, database.wcID, relpath, pattern); err != nil {
		return 0, fmt.Errorf("delete working layers: %w", err)
	}
	var baseCount int
	if err = transaction.QueryRowContext(ctx, `SELECT COUNT(*) FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=0`, database.wcID, relpath).Scan(&baseCount); err != nil {
		return 0, fmt.Errorf("count base nodes: %w", err)
	}
	query := `UPDATE ACTUAL_NODE SET properties=NULL WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`
	if baseCount == 0 {
		query = `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`
	}
	if _, err = transaction.ExecContext(ctx, query, database.wcID, relpath, pattern); err != nil {
		return 0, fmt.Errorf("update actual nodes: %w", err)
	}
	if err = transaction.Commit(); err != nil {
		return 0, fmt.Errorf("commit tree conflict resolve: %w", err)
	}
	return baseCount, nil
}

func (database *Database) restoreBaseSubtree(ctx context.Context, relpath string) error {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, kind FROM NODES_BASE WHERE wc_id=? AND
		(local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`, database.wcID, relpath, descendantPattern(relpath))
	if err != nil {
		return fmt.Errorf("query base subtree: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type baseNode struct{ relpath, kind string }
	var nodes []baseNode
	for rows.Next() {
		var node baseNode
		if err = rows.Scan(&node.relpath, &node.kind); err != nil {
			return fmt.Errorf("scan base node: %w", err)
		}
		nodes = append(nodes, node)
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate base subtree: %w", err)
	}
	for _, node := range nodes {
		if node.kind == svn.NodeDir.String() {
			if err = os.MkdirAll(filepath.Join(database.wcRoot, filepath.FromSlash(node.relpath)), workingDirectoryMode); err != nil {
				return fmt.Errorf("restore dir %s: %w", node.relpath, err)
			}
		} else if _, err = database.Enqueue(ctx, WorkItem(workFileInstall, node.relpath, "0", "1")); err != nil {
			return err
		}
	}
	return database.RunWorkQueue(ctx)
}
