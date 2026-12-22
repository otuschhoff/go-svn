package wc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const reparentTeardownTimeout = 5 * time.Second

func reparentRestore(ctx context.Context, session ra.Session, originalURL string) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reparentTeardownTimeout)
	defer cancel()
	if err := session.Reparent(restoreCtx, originalURL); err != nil {
		return fmt.Errorf("restore session URL %s: %w", originalURL, err)
	}
	return nil
}

func Checkout(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, options UpdateOptions) (*Database, error) {
	if session == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil RA session")
	}
	if !revision.IsValid() {
		var err error
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return nil, err
		}
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return nil, err
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	reposPath, ok := svnpath.URISkipAncestor(root, session.URL())
	if !ok {
		return nil, svn.NewError(svn.ErrRAIllegalURL, session.URL())
	}
	kind, err := session.CheckPath(ctx, "", revision)
	if err != nil {
		return nil, err
	}
	if kind == svn.NodeNone {
		return nil, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' doesn't exist", session.URL()))
	}
	if kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("URL '%s' refers to a file, not a directory", session.URL()))
	}
	options.AddsAsModification = true
	// libsvn_client/checkout.c: resume a matching WC instead of reinitializing it.
	if stat, err := os.Lstat(destination); err == nil {
		if !stat.IsDir() {
			return nil, svn.NewError(svn.ErrWCNodeKindChange, fmt.Sprintf("'%s' already exists and is not a directory", destination))
		}
		db, err := Open(ctx, destination, Options{Writable: true, Callbacks: options.Callbacks})
		if err == nil {
			info, err := db.Info(ctx, destination)
			if err == nil {
				if info.URL != strings.TrimSuffix(session.URL(), "/") || info.RepositoryUUID != uuid {
					db.Close()
					return nil, svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("'%s' is already a working copy for a different URL", destination))
				}
				if (options.StorePristine == nil || *options.StorePristine) != db.StorePristine() {
					db.Close()
					return nil, fmt.Errorf("%w", svn.NewError(svn.ErrWCDifferentStorePristine, fmt.Sprintf("'%s' is an existing working copy with different 'store-pristine' setting", info.Path)))
				}
				if options.Depth != svn.DepthUnknown {
					depth := options.Depth
					options.SetDepth = &depth
					if err := db.checkDepthPrune(ctx, info.RelativePath, depth, nil); err != nil {
						db.Close()
						return nil, err
					}
				}
				if _, err = db.Update(ctx, session, destination, revision, options); err != nil {
					db.Close()
					return nil, err
				}
				return db, nil
			}
			db.Close()
			if !errors.Is(err, svn.ErrWCPathNotFound) {
				return nil, err
			}
		} else if !errors.Is(err, svn.ErrWCNotWorkingCopy) {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	database, err := Create(ctx, destination, CreateOptions{
		RepositoryRoot: root, RepositoryUUID: uuid, RepositoryPath: reposPath,
		Revision: revision, Depth: options.Depth, Format: options.Format, StorePristine: options.StorePristine,
	})
	if err != nil {
		return nil, err
	}
	database.callbacks = options.Callbacks
	if _, err := database.Update(ctx, session, destination, revision, options); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

func (database *Database) Update(ctx context.Context, session ra.Session, targetPath string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	return database.update(ctx, session, targetPath, "", revision, options)
}

func (database *Database) Switch(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	options.SwitchURL = switchURL
	return database.update(ctx, session, targetPath, switchURL, revision, options)
}

func (database *Database) update(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	if !revision.IsValid() {
		var err error
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return svn.InvalidRevnum, err
		}
	}
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if !options.UseCommitTimes && database.callbacks != nil && database.callbacks.Config != nil {
		options.UseCommitTimes, err = database.callbacks.Config.GetBool("miscellany", "use-commit-times", false)
		if err != nil {
			return svn.InvalidRevnum, err
		}
	}
	// libsvn_client/update.c: exclusion is local, not an RA request depth.
	if options.SetDepth != nil && *options.SetDepth == svn.DepthExclude {
		info, err := database.Info(ctx, targetPath)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if target == "" || info.FileExternal || database.isSwitched(ctx, info) {
			reason := "switched path"
			if target == "" {
				reason = "working copy root"
			}
			return svn.InvalidRevnum, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot exclude '%s': it is a %s", info.Path, reason))
		}
		if !options.IgnoreExternals {
			externals, err := database.Externals(ctx)
			if err != nil {
				return svn.InvalidRevnum, err
			}
			for _, ext := range externals {
				if !svnpath.RelpathIsAncestor(target, ext.DefinitionPath) || !svnpath.RelpathIsAncestor(ext.DefinitionPath, ext.LocalPath) {
					continue
				}
				if err := database.RemoveExternal(ctx, ext, false); err != nil {
					return svn.InvalidRevnum, err
				}
				if options.Notify != nil {
					options.Notify(notify.Notify{Action: notify.ActionExternalRemoved, Path: filepath.Join(database.wcRoot, filepath.FromSlash(ext.LocalPath))})
				}
			}
		}
		if err := database.checkDepthPrune(ctx, target, svn.DepthExclude, nil); err != nil {
			return svn.InvalidRevnum, err
		}
		return svn.InvalidRevnum, database.pruneDepth(ctx, target, svn.DepthExclude, nil, options.Notify)
	}
	// Matches libsvn_wc/lock.c: svn_wc__acquire_write_lock and
	// libsvn_client/{update,switch}.c: the editor and RA share an anchor.
	targetPath = filepath.Join(database.wcRoot, filepath.FromSlash(target))
	editorAnchor := targetPath
	var restoreURL string
	restored := false
	defer func() {
		if !restored && restoreURL != "" {
			_ = reparentRestore(ctx, session, restoreURL)
		}
	}()
	if target != "" {
		info, err := database.Info(ctx, targetPath)
		if switchURL == "" {
			for current := targetPath; ; current = filepath.Dir(current) {
				node, nodeErr := database.InfoIncludingConflicts(ctx, current)
				if nodeErr != nil && !errors.Is(nodeErr, svn.ErrWCPathNotFound) {
					return svn.InvalidRevnum, nodeErr
				}
				if node != nil && node.Conflict != nil && node.Conflict.Tree && (current != targetPath || node.Presence != PresenceNotPresent) {
					if options.Notify != nil {
						options.Notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath, ContentState: 'C'})
					}
					return svn.InvalidRevnum, nil
				}
				if node != nil && current != targetPath && node.MovedTo != "" && node.Schedule == ScheduleDelete && node.Revision != revision {
					options.movedAncestor = current
				}
				if current == database.wcRoot {
					break
				}
			}
		}
		if err != nil || info.Kind != svn.NodeDir || !database.isSwitched(ctx, info) {
			editorAnchor = filepath.Dir(targetPath)
			options.switchTarget = filepath.Base(targetPath)
		}
		anchor, err := database.Info(ctx, editorAnchor)
		if options.Parents && (errors.Is(err, svn.ErrWCPathNotFound) || err == nil && anchor.Presence == PresenceExcluded) {
			parentOptions := options
			parentOptions.SetDepth = nil
			parentOptions.Depth = svn.DepthEmpty
			if _, err = database.Update(ctx, session, editorAnchor, revision, parentOptions); err == nil {
				anchor, err = database.Info(ctx, editorAnchor)
			}
		}
		if err == nil && anchor.Schedule == ScheduleAdd {
			if options.Notify != nil {
				options.Notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath, SkipReason: "Has no versioned parent"})
			}
			return svn.InvalidRevnum, nil
		}
		if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && (anchor.Presence == PresenceNotPresent || anchor.Presence == PresenceExcluded) {
			return svn.InvalidRevnum, svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", editorAnchor))
		}
		if err != nil {
			return svn.InvalidRevnum, err
		}
		originalURL := session.URL()
		if anchor.URL != "" && anchor.URL != originalURL {
			if err := session.Reparent(ctx, anchor.URL); err != nil {
				return svn.InvalidRevnum, err
			}
			restoreURL = originalURL
		}
	}
	var preserve map[string]bool
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
		preserve = make(map[string]bool)
		if err := database.checkDepthPrune(ctx, target, options.Depth, preserve); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	// update_editor.c:5239. A shallow drive omits additions that a later
	// ambient-depth update would otherwise think were already present.
	if options.SetDepth == nil && (options.Depth == svn.DepthEmpty || options.Depth == svn.DepthFiles) {
		base, err := database.BaseInfo(ctx, targetPath)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return svn.InvalidRevnum, err
		}
		if base != nil && base.Presence == PresenceNormal && base.Kind == svn.NodeDir && base.Depth > options.Depth {
			u := base.URL
			if switchURL != "" {
				u = switchURL
			}
			if rel, ok := svnpath.URISkipAncestor(session.URL(), u); ok {
				options.dirents, _, _, err = session.GetDir(ctx, rel, revision, svn.DirentKind)
				if err != nil && !errors.Is(err, svn.ErrFSNotFound) && !errors.Is(err, svn.ErrFSNotDirectory) {
					return svn.InvalidRevnum, err
				}
			}
		}
	}
	editor, err := NewUpdateEditor(ctx, database, editorAnchor, options)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	// Matches libsvn_client/update.c and switch.c: both disable send_copyfrom_args.
	var reporter ra.Reporter
	if switchURL == "" {
		// update.c:548. Non-sticky infinity respects the reported ambient depths.
		depth := options.Depth
		if depth == svn.DepthInfinity && options.SetDepth == nil {
			depth = svn.DepthUnknown
		}
		reporter, err = session.DoUpdate(ctx, revision, options.switchTarget, depth, false, false, editor)
	} else {
		reporter, err = session.DoSwitch(ctx, revision, options.switchTarget, options.Depth, switchURL, false, options.IgnoreAncestry, editor)
	}
	if err != nil {
		_ = editor.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	if err := database.crawl(ctx, targetPath, options.Depth, reporter, &options); err != nil {
		_ = reporter.AbortReport(ctx)
		_ = editor.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	if options.SetDepth != nil {
		if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET depth=? WHERE wc_id=? AND local_relpath=? AND op_depth=0 AND kind='dir'`, options.Depth.String(), database.wcID, target); err != nil {
			return svn.InvalidRevnum, err
		}
		if err := database.pruneDepth(ctx, target, options.Depth, preserve, options.Notify); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	// libsvn_client/iprops.c: WC roots and switches cannot inherit locally.
	if err := database.refreshInherited(ctx, session, target, revision, options.Depth); err != nil {
		return svn.InvalidRevnum, err
	}
	if restoreURL != "" {
		restored = true
		if err := reparentRestore(ctx, session, restoreURL); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	return revision, nil
}

func (database *Database) refreshInherited(ctx context.Context, session ra.Session, target string, revision svn.Revnum, depth svn.Depth) error {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath,repos_path,kind FROM NODES_BASE
        WHERE wc_id=? AND presence='normal' AND repos_path<>'' AND file_external IS NOT 1
        AND (local_relpath=? OR (inherited_props IS NOT NULL AND local_relpath LIKE ? ESCAPE '#'))`, database.wcID, target, descendantPattern(target))
	if err != nil {
		return sqlTargetError("query inherited property paths under", target, err)
	}
	defer func() { _ = rows.Close() }()
	paths := map[string]string{}
	for rows.Next() {
		var rel, repos, kind string
		if err = rows.Scan(&rel, &repos, &kind); err != nil {
			return sqlTargetError("scan inherited property path under", target, err)
		}
		if rel == target || withinDepth(target, rel, depth, kind != svn.NodeDir.String()) {
			paths[rel] = repos
		}
	}
	if err = rows.Err(); err != nil {
		return sqlTargetError("iterate inherited property paths under", target, err)
	}
	original := session.URL()
	restored := false
	defer func() {
		if !restored && session.URL() != original {
			_ = reparentRestore(ctx, session, original)
		}
	}()
	for rel, repos := range paths {
		if err = database.refreshInheritedPath(ctx, session, rel, repos, revision); err != nil {
			return err
		}
	}
	if session.URL() != original {
		restored = true
		return reparentRestore(ctx, session, original)
	}
	return nil
}

func (database *Database) refreshInheritedPath(ctx context.Context, session ra.Session, rel, repos string, revision svn.Revnum) error {
	local := filepath.Join(database.wcRoot, filepath.FromSlash(rel))
	if rel != "" {
		info, err := database.Info(ctx, local)
		if err != nil {
			return err
		}
		if !database.isSwitched(ctx, info) {
			return nil
		}
	}
	url := svnpath.URIJoin(database.RepositoryRoot(), repos)
	if session.URL() != url {
		if err := session.Reparent(ctx, url); err != nil {
			return err
		}
	}
	items, err := session.GetInheritedProps(ctx, "", revision)
	if err != nil {
		return err
	}
	return database.CacheInheritedProps(ctx, local, items)
}

func (database *Database) depthPruneCandidates(ctx context.Context, target string, depth svn.Depth) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, kind FROM NODES_CURRENT WHERE wc_id=? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query depth pruning candidates under", target, err)
	}
	defer func() { _ = rows.Close() }()
	var result []string
	for rows.Next() {
		var relpath, kind string
		if err = rows.Scan(&relpath, &kind); err != nil {
			return nil, sqlTargetError("scan depth pruning candidate under", target, err)
		}
		if target != "" && relpath != target && !strings.HasPrefix(relpath, target+"/") {
			continue
		}
		if depth == svn.DepthExclude || relpath != target && !withinDepth(target, relpath, depth, kind != svn.NodeDir.String()) {
			result = append(result, relpath)
		}
	}
	return result, sqlTargetError("iterate depth pruning candidates under", target, rows.Err())
}

// Update crops around edits; exclusion and resumed checkout require a clean subtree.
func (database *Database) checkDepthPrune(ctx context.Context, target string, depth svn.Depth, preserve map[string]bool) error {
	candidates, err := database.depthPruneCandidates(ctx, target, depth)
	if err != nil || len(candidates) == 0 {
		return err
	}
	removed := make(map[string]bool, len(candidates))
	for _, relpath := range candidates {
		removed[relpath] = true
	}
	return database.Status(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(target)), StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}, func(status *Status) error {
		if depth != svn.DepthExclude && !removed[status.RelativePath] && !removed[svnpath.RelpathDirname(status.RelativePath)] {
			return nil
		}
		if !status.FileExternal && status.NodeStatus == StatusNormal && status.TextStatus != StatusModified && status.PropertyStatus != StatusModified && !status.Conflicted {
			return nil
		}
		if preserve == nil || status.FileExternal || status.Conflicted || status.NodeStatus == StatusObstructed || status.NodeStatus == StatusExternal {
			return svn.NewError(svn.ErrClientModified, fmt.Sprintf("%s has local modifications", status.Path))
		}
		for name := status.RelativePath; name != "" && name != target; name = svnpath.RelpathDirname(name) {
			preserve[name] = true
		}
		return nil
	})
}

func (database *Database) pruneDepth(ctx context.Context, target string, depth svn.Depth, preserve map[string]bool, fn notify.Func) error {
	candidates, err := database.depthPruneCandidates(ctx, target, depth)
	candidates = slices.DeleteFunc(candidates, func(name string) bool { return preserve[name] })
	if err != nil || len(candidates) == 0 && depth != svn.DepthImmediates {
		return err
	}
	transaction, err := database.sql.BeginTx(ctx, nil)
	if err != nil {
		return sqlTargetError("begin depth pruning under", target, err)
	}
	defer func() { _ = transaction.Rollback() }()
	if err = database.pruneDepthRows(ctx, transaction, target, depth, candidates); err != nil {
		return err
	}
	if len(candidates) > 0 {
		if err = database.removePrunedPaths(ctx, candidates); err != nil {
			return err
		}
	}
	if err = transaction.Commit(); err != nil {
		return sqlTargetError("commit depth pruning under", target, err)
	}
	if fn != nil {
		database.notifyPrunedPaths(candidates, fn)
	}
	return nil
}

func (database *Database) pruneDepthRows(ctx context.Context, transaction *sql.Tx, target string, depth svn.Depth, candidates []string) error {
	for _, relpath := range candidates {
		if _, err := transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath); err != nil {
			return sqlTargetError("delete pruned actual node", relpath, err)
		}
		if relpath == target && depth == svn.DepthExclude {
			if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET presence='excluded',depth=NULL,checksum=NULL,properties=NULL,translated_size=NULL,last_mod_time=NULL,changed_revision=NULL,changed_date=NULL,changed_author=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=0`, database.wcID, target); err != nil {
				return sqlTargetError("exclude working copy node", target, err)
			}
			continue
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath); err != nil {
			return sqlTargetError("delete pruned working copy node", relpath, err)
		}
	}
	if depth == svn.DepthImmediates {
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET depth='empty' WHERE wc_id=? AND op_depth=0 AND kind='dir' AND parent_relpath=?`, database.wcID, target); err != nil {
			return sqlTargetError("reduce child directory depths under", target, err)
		}
	}
	return nil
}

// Remove only versioned paths, children first. Never recurse into unknown content.
func (database *Database) removePrunedPaths(ctx context.Context, candidates []string) error {
	root, err := os.OpenRoot(database.wcRoot)
	if err != nil {
		return fmt.Errorf("open working copy %q for depth pruning: %w", database.wcRoot, err)
	}
	defer root.Close()
	for _, relpath := range slices.Backward(candidates) {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = root.Remove(filepath.FromSlash(relpath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove pruned working copy path %q: %w", relpath, err)
		}
	}
	return nil
}

func (database *Database) notifyPrunedPaths(candidates []string, fn notify.Func) {
	slices.SortFunc(candidates, func(left, right string) int { return cmp.Compare(len(left), len(right)) })
	removed := candidates[:0]
	for _, relpath := range candidates {
		nested := false
		for _, parent := range removed {
			if len(relpath) > len(parent) && relpath[len(parent)] == '/' && strings.HasPrefix(relpath, parent) {
				nested = true
				break
			}
		}
		if !nested {
			removed = append(removed, relpath)
		}
	}
	for _, relpath := range removed {
		name := filepath.Join(database.wcRoot, filepath.FromSlash(relpath))
		fn(notify.Notify{Action: notify.ActionUpdateDelete, Path: name})
	}
}
