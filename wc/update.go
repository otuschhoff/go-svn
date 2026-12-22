package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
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

func updateRevision(ctx context.Context, session ra.Session, revision svn.Revnum) (svn.Revnum, error) {
	if revision.IsValid() {
		return revision, nil
	}
	latest, err := session.LatestRevision(ctx)
	return latest, errctx.Wrap("resolve latest revision", err)
}

// Checkout creates a working copy or resumes a matching checkout at destination.
// The caller owns the returned database.
func Checkout(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, options UpdateOptions) (*Database, error) {
	if session == nil {
		return nil, fmt.Errorf("%w: nil RA session", svn.ErrIncorrectParams)
	}
	revision, err := updateRevision(ctx, session, revision)
	if err != nil {
		return nil, err
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return nil, errctx.Wrap("get checkout repository root", err)
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return nil, errctx.Wrap("get checkout repository UUID", err)
	}
	reposPath, ok := svnpath.URISkipAncestor(root, session.URL())
	if !ok {
		return nil, fmt.Errorf("%w: %s", svn.ErrRAIllegalURL, session.URL())
	}
	kind, err := session.CheckPath(ctx, "", revision)
	if err != nil {
		return nil, errctx.Wrap("check checkout URL", err)
	}
	if kind == svn.NodeNone {
		return nil, errctx.Wrap("validate checkout URL", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' doesn't exist", session.URL())))
	}
	if kind != svn.NodeDir {
		return nil, errctx.Wrap("validate checkout URL", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("URL '%s' refers to a file, not a directory", session.URL())))
	}
	options.AddsAsModification = true
	database, err := openCheckout(ctx, session, destination, uuid, &options)
	if err != nil {
		return nil, err
	}
	if database == nil {
		if options.Depth == svn.DepthUnknown {
			options.Depth = svn.DepthInfinity
		}
		database, err = Create(ctx, destination, CreateOptions{
			RepositoryRoot: root, RepositoryUUID: uuid, RepositoryPath: reposPath,
			Revision: revision, Depth: options.Depth, Format: options.Format, StorePristine: options.StorePristine,
		})
		if err != nil {
			return nil, err
		}
		database.callbacks = options.Callbacks
	}
	if _, err = database.Update(ctx, session, destination, revision, options); err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

// libsvn_client/checkout.c: resume a matching WC instead of reinitializing it.
func openCheckout(ctx context.Context, session ra.Session, destination, uuid string, options *UpdateOptions) (*Database, error) {
	stat, err := os.Lstat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errctx.Wrap("inspect checkout destination", err)
	}
	if !stat.IsDir() {
		return nil, errctx.Wrap("validate checkout destination", svn.NewError(svn.ErrWCNodeKindChange, fmt.Sprintf("'%s' already exists and is not a directory", destination)))
	}
	database, err := Open(ctx, destination, Options{Writable: true, Callbacks: options.Callbacks})
	if errors.Is(err, svn.ErrWCNotWorkingCopy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := database.Info(ctx, destination)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		_ = database.Close()
		return nil, nil
	}
	if err == nil {
		err = database.checkResume(ctx, info, destination, session.URL(), uuid, options)
	}
	if err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

func (database *Database) checkResume(ctx context.Context, info *Info, destination, url, uuid string, options *UpdateOptions) error {
	if info.URL != strings.TrimSuffix(url, "/") || info.RepositoryUUID != uuid {
		return errctx.Wrap("resume checkout", svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("'%s' is already a working copy for a different URL", destination)))
	}
	if (options.StorePristine == nil || *options.StorePristine) != database.StorePristine() {
		return fmt.Errorf("%w", svn.NewError(svn.ErrWCDifferentStorePristine, fmt.Sprintf("'%s' is an existing working copy with different 'store-pristine' setting", info.Path)))
	}
	if options.Depth == svn.DepthUnknown {
		return nil
	}
	depth := options.Depth
	options.SetDepth = &depth
	return database.checkDepthPrune(ctx, info.RelativePath, depth, nil)
}

// Update brings targetPath to revision, respecting the working copy's ambient depth.
func (database *Database) Update(ctx context.Context, session ra.Session, targetPath string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	return database.update(ctx, session, targetPath, "", revision, options)
}

// Switch updates targetPath to refer to switchURL at revision.
func (database *Database) Switch(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	options.SwitchURL = switchURL
	return database.update(ctx, session, targetPath, switchURL, revision, options)
}

func (database *Database) update(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options UpdateOptions) (svn.Revnum, error) {
	revision, err := updateRevision(ctx, session, revision)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if !options.UseCommitTimes && database.callbacks != nil && database.callbacks.Config != nil {
		options.UseCommitTimes, err = database.callbacks.Config.GetBool("miscellany", "use-commit-times", false)
		if err != nil {
			return svn.InvalidRevnum, errctx.Wrap("read use-commit-times", err)
		}
	}
	// libsvn_client/update.c: exclusion is local, not an RA request depth.
	if options.SetDepth != nil && *options.SetDepth == svn.DepthExclude {
		return svn.InvalidRevnum, database.excludeTarget(ctx, target, targetPath, options)
	}
	targetPath = filepath.Join(database.wcRoot, filepath.FromSlash(target))
	anchor, restoreURL, err := database.updateAnchor(ctx, session, targetPath, switchURL, revision, &options)
	if err != nil || anchor == "" {
		return svn.InvalidRevnum, err
	}
	defer func() {
		if restoreURL != "" {
			_ = reparentRestore(ctx, session, restoreURL)
		}
	}()
	err = database.driveUpdate(ctx, session, target, targetPath, anchor, switchURL, revision, options)
	if err == nil && restoreURL != "" {
		originalURL := restoreURL
		restoreURL = ""
		err = reparentRestore(ctx, session, originalURL)
	}
	if err != nil {
		return svn.InvalidRevnum, err
	}
	return revision, nil
}

func (database *Database) excludeTarget(ctx context.Context, target, targetPath string, options UpdateOptions) error {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	if target == "" || info.FileExternal || database.isSwitched(ctx, info) {
		reason := "switched path"
		if target == "" {
			reason = "working copy root"
		}
		return errctx.Wrap("exclude working copy path", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot exclude '%s': it is a %s", info.Path, reason)))
	}
	if !options.IgnoreExternals {
		if removeErr := database.removeExcludedExternals(ctx, target, options.Notify); removeErr != nil {
			return removeErr
		}
	}
	if err = database.checkDepthPrune(ctx, target, svn.DepthExclude, nil); err != nil {
		return err
	}
	return database.pruneDepth(ctx, target, svn.DepthExclude, nil, options.Notify)
}

func (database *Database) removeExcludedExternals(ctx context.Context, target string, fn notify.Func) error {
	externals, err := database.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		if !svnpath.RelpathIsAncestor(target, ext.DefinitionPath) || !svnpath.RelpathIsAncestor(ext.DefinitionPath, ext.LocalPath) {
			continue
		}
		if err := database.RemoveExternal(ctx, ext, false); err != nil {
			return err
		}
		if fn != nil {
			fn(notify.Notify{Action: notify.ActionExternalRemoved, Path: filepath.Join(database.wcRoot, filepath.FromSlash(ext.LocalPath))})
		}
	}
	return nil
}

// The editor and RA share an anchor. An empty anchor means the update was skipped.
func (database *Database) updateAnchor(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options *UpdateOptions) (string, string, error) {
	if targetPath == database.wcRoot {
		return targetPath, "", nil
	}
	info, infoErr := database.Info(ctx, targetPath)
	if switchURL == "" {
		skip, err := database.checkUpdateAncestors(ctx, targetPath, revision, options)
		if err != nil || skip {
			return "", "", err
		}
	}
	editorAnchor := targetPath
	if infoErr != nil || info.Kind != svn.NodeDir || !database.isSwitched(ctx, info) {
		editorAnchor = filepath.Dir(targetPath)
		options.switchTarget = filepath.Base(targetPath)
	}
	anchor, err := database.updateAnchorInfo(ctx, session, editorAnchor, targetPath, revision, *options)
	if err != nil || anchor == nil {
		return "", "", err
	}
	originalURL := session.URL()
	if anchor.URL == "" || anchor.URL == originalURL {
		return editorAnchor, "", nil
	}
	if err = session.Reparent(ctx, anchor.URL); err != nil {
		return "", "", errctx.Wrap("reparent to update anchor", err)
	}
	return editorAnchor, originalURL, nil
}

func (database *Database) checkUpdateAncestors(ctx context.Context, targetPath string, revision svn.Revnum, options *UpdateOptions) (bool, error) {
	for current := targetPath; ; current = filepath.Dir(current) {
		node, nodeErr := database.InfoIncludingConflicts(ctx, current)
		if nodeErr != nil && !errors.Is(nodeErr, svn.ErrWCPathNotFound) {
			return false, nodeErr
		}
		if node.blocksUpdate(current == targetPath) {
			if options.Notify != nil {
				options.Notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath, ContentState: 'C'})
			}
			return true, nil
		}
		if node != nil && current != targetPath && node.MovedTo != "" && node.Schedule == ScheduleDelete && node.Revision != revision {
			options.movedAncestor = current
		}
		if current == database.wcRoot {
			return false, nil
		}
	}
}

func (info *Info) blocksUpdate(isTarget bool) bool {
	return info != nil && info.Conflict != nil && info.Conflict.Tree && (!isTarget || info.Presence != PresenceNotPresent)
}

func (database *Database) updateAnchorInfo(ctx context.Context, session ra.Session, editorAnchor, targetPath string, revision svn.Revnum, options UpdateOptions) (*Info, error) {
	anchor, err := database.Info(ctx, editorAnchor)
	if options.Parents && (errors.Is(err, svn.ErrWCPathNotFound) || err == nil && anchor.Presence == PresenceExcluded) {
		options.SetDepth = nil
		options.Depth = svn.DepthEmpty
		if _, err = database.Update(ctx, session, editorAnchor, revision, options); err == nil {
			anchor, err = database.Info(ctx, editorAnchor)
		}
	}
	if err == nil && anchor.Schedule == ScheduleAdd {
		if options.Notify != nil {
			options.Notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath, SkipReason: "Has no versioned parent"})
		}
		return nil, nil
	}
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && (anchor.Presence == PresenceNotPresent || anchor.Presence == PresenceExcluded) {
		return nil, errctx.Wrap("validate update anchor", svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", editorAnchor)))
	}
	return anchor, err
}

func (database *Database) driveUpdate(ctx context.Context, session ra.Session, target, targetPath, editorAnchor, switchURL string, revision svn.Revnum, options UpdateOptions) error {
	var preserve map[string]bool
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
		preserve = make(map[string]bool)
		if checkDepthPruneErr := database.checkDepthPrune(ctx, target, options.Depth, preserve); checkDepthPruneErr != nil {
			return checkDepthPruneErr
		}
	}
	if options.SetDepth == nil && (options.Depth == svn.DepthEmpty || options.Depth == svn.DepthFiles) {
		if err := database.shallowDirents(ctx, session, targetPath, switchURL, revision, &options); err != nil {
			return err
		}
	}
	if err := database.runUpdateEditor(ctx, session, editorAnchor, targetPath, switchURL, revision, options); err != nil {
		return err
	}
	if options.SetDepth != nil {
		if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET depth=? WHERE wc_id=? AND local_relpath=? AND op_depth=0 AND kind='dir'`, options.Depth.String(), database.wcID, target); err != nil {
			return errctx.Wrap("set working copy depth", err)
		}
		if err := database.pruneDepth(ctx, target, options.Depth, preserve, options.Notify); err != nil {
			return err
		}
	}
	// libsvn_client/iprops.c: WC roots and switches cannot inherit locally.
	return database.refreshInherited(ctx, session, target, revision, options.Depth)
}

// update_editor.c:5239. A shallow drive omits additions that a later
// ambient-depth update would otherwise think were already present.
func (database *Database) shallowDirents(ctx context.Context, session ra.Session, targetPath, switchURL string, revision svn.Revnum, options *UpdateOptions) error {
	base, err := database.BaseInfo(ctx, targetPath)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if base == nil || base.Presence != PresenceNormal || base.Kind != svn.NodeDir || base.Depth <= options.Depth {
		return nil
	}
	url := base.URL
	if switchURL != "" {
		url = switchURL
	}
	rel, ok := svnpath.URISkipAncestor(session.URL(), url)
	if !ok {
		return nil
	}
	options.dirents, _, _, err = session.GetDir(ctx, rel, revision, svn.DirentKind)
	if errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNotDirectory) {
		return nil
	}
	return errctx.Wrap("read shallow update directory", err)
}

func (database *Database) runUpdateEditor(ctx context.Context, session ra.Session, editorAnchor, targetPath, switchURL string, revision svn.Revnum, options UpdateOptions) error {
	editor, err := NewUpdateEditor(ctx, database, editorAnchor, options)
	if err != nil {
		return err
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
		return errctx.Wrap("start update report", err)
	}
	if err := database.crawl(ctx, targetPath, options.Depth, reporter, &options); err != nil {
		_ = reporter.AbortReport(ctx)
		_ = editor.AbortEdit(ctx)
		return err
	}
	return nil
}

func (database *Database) refreshInherited(ctx context.Context, session ra.Session, target string, revision svn.Revnum, depth svn.Depth) error {
	paths, err := database.inheritedPaths(ctx, target, depth)
	if err != nil {
		return err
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
		if err := reparentRestore(ctx, session, original); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) inheritedPaths(ctx context.Context, target string, depth svn.Depth) (map[string]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath,repos_path,kind FROM NODES_BASE
        WHERE wc_id=? AND presence='normal' AND repos_path<>'' AND file_external IS NOT 1
        AND (local_relpath=? OR (inherited_props IS NOT NULL AND local_relpath LIKE ? ESCAPE '#'))`, database.wcID, target, descendantPattern(target))
	if err != nil {
		return nil, errctx.Wrap("query inherited property paths", err)
	}
	defer func() { _ = rows.Close() }()
	paths := map[string]string{}
	for rows.Next() {
		var rel, repos, kind string
		if err := rows.Scan(&rel, &repos, &kind); err != nil {
			return nil, errctx.Wrap("scan inherited property path", err)
		}
		if rel == target || withinDepth(target, rel, depth, kind != "dir") {
			paths[rel] = repos
		}
	}
	return paths, errctx.Wrap("iterate inherited property paths", rows.Err())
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
			return errctx.Wrap("reparent for inherited properties", err)
		}
	}
	items, err := session.GetInheritedProps(ctx, "", revision)
	if err != nil {
		return errctx.Wrap("fetch inherited properties", err)
	}
	return database.CacheInheritedProps(ctx, local, items)
}

func (database *Database) depthPruneCandidates(ctx context.Context, target string, depth svn.Depth) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, kind FROM NODES_CURRENT WHERE wc_id=? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, errctx.Wrap("query depth pruning candidates", err)
	}
	defer func() { _ = rows.Close() }()
	var result []string
	for rows.Next() {
		var relpath, kind string
		if err := rows.Scan(&relpath, &kind); err != nil {
			return nil, errctx.Wrap("scan depth pruning candidate", err)
		}
		if target != "" && relpath != target && !strings.HasPrefix(relpath, target+"/") {
			continue
		}
		if depth == svn.DepthExclude || relpath != target && !withinDepth(target, relpath, depth, kind != svn.NodeDir.String()) {
			result = append(result, relpath)
		}
	}
	return result, errctx.Wrap("iterate depth pruning candidates", rows.Err())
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
		if !removed[status.RelativePath] && !removed[svnpath.RelpathDirname(status.RelativePath)] && depth != svn.DepthExclude {
			return nil
		}
		if !status.FileExternal && status.NodeStatus == StatusNormal && status.TextStatus != StatusModified && status.PropertyStatus != StatusModified && !status.Conflicted {
			return nil
		}
		if preserve == nil || status.FileExternal || status.Conflicted || status.NodeStatus == StatusObstructed || status.NodeStatus == StatusExternal {
			return fmt.Errorf("%w: %s has local modifications", svn.ErrClientModified, status.Path)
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
		return errctx.Wrap("begin depth pruning", err)
	}
	defer func() { _ = transaction.Rollback() }()
	if err = database.pruneDepthRows(ctx, transaction, target, depth, candidates); err != nil {
		return err
	}
	if len(candidates) > 0 {
		// Remove only versioned paths, children first. Never recurse into unknown content.
		root, err := os.OpenRoot(database.wcRoot)
		if err != nil {
			return errctx.Wrap("open working copy for depth pruning", err)
		}
		defer root.Close()
		for i := len(candidates) - 1; i >= 0; i-- {
			if err := root.Remove(filepath.FromSlash(candidates[i])); err != nil && !errors.Is(err, os.ErrNotExist) {
				return errctx.Wrap("remove pruned working copy path", err)
			}
		}
	}
	if err := transaction.Commit(); err != nil {
		return errctx.Wrap("commit depth pruning", err)
	}
	database.notifyPrunedPaths(candidates, fn)
	return nil
}

func (database *Database) pruneDepthRows(ctx context.Context, transaction *sql.Tx, target string, depth svn.Depth, candidates []string) error {
	for _, relpath := range candidates {
		if _, err := transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath); err != nil {
			return errctx.Wrap("delete pruned actual node", err)
		}
		if relpath == target && depth == svn.DepthExclude {
			if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET presence='excluded',depth=NULL,checksum=NULL,properties=NULL,translated_size=NULL,last_mod_time=NULL,changed_revision=NULL,changed_date=NULL,changed_author=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=0`, database.wcID, target); err != nil {
				return errctx.Wrap("mark working copy target excluded", err)
			}
			continue
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath); err != nil {
			return errctx.Wrap("delete pruned working copy node", err)
		}
	}
	if depth == svn.DepthImmediates {
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET depth='empty' WHERE wc_id=? AND op_depth=0 AND kind='dir' AND parent_relpath=?`, database.wcID, target); err != nil {
			return errctx.Wrap("reduce child directory depths", err)
		}
	}
	return nil
}

func (database *Database) notifyPrunedPaths(candidates []string, fn notify.Func) {
	if fn == nil {
		return
	}
	sort.Slice(candidates, func(left, right int) bool { return len(candidates[left]) < len(candidates[right]) })
	removed := make([]string, 0, len(candidates))
	for _, relpath := range candidates {
		nested := false
		for _, parent := range removed {
			if relpath != parent && len(relpath) > len(parent) && relpath[:len(parent)+1] == parent+"/" {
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
