package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/editcleanup"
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

// Checkout creates or resumes a matching working copy. The caller closes the returned database.
func Checkout(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, options UpdateOptions) (*Database, error) {
	database, resolvedRev, opts, err := PrepareCheckout(ctx, session, destination, revision, options)
	if err != nil {
		return nil, err
	}
	err = database.WithLock(ctx, destination, false, func() error {
		_, updateErr := database.Update(ctx, session, destination, resolvedRev, opts)
		return updateErr
	})
	if err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

// PrepareCheckout validates the target URL, resolves revision, and either
// resumes an existing matching working copy or creates a new one without
// running Update yet. Callers that need external reconciliation can acquire
// one Database.WithLock spanning snapshot capture, Update, reconciliation,
// and abort recovery. The caller closes the returned database.
func PrepareCheckout(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, options UpdateOptions) (*Database, svn.Revnum, UpdateOptions, error) {
	if session == nil {
		return nil, svn.InvalidRevnum, options, svn.NewError(svn.ErrIncorrectParams, "nil RA session")
	}
	if !revision.IsValid() {
		var err error
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return nil, svn.InvalidRevnum, options, err
		}
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return nil, svn.InvalidRevnum, options, err
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return nil, svn.InvalidRevnum, options, err
	}
	reposPath, err := checkoutRepositoryPath(ctx, session, root, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, options, err
	}
	options.AddsAsModification = true
	database, err := resumeCheckout(ctx, session, destination, uuid, &options)
	if err != nil {
		return nil, svn.InvalidRevnum, options, err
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
			return nil, svn.InvalidRevnum, options, err
		}
		database.callbacks = options.Callbacks
	}
	return database, revision, options, nil
}

func checkoutRepositoryPath(ctx context.Context, session ra.Session, root string, revision svn.Revnum) (string, error) {
	reposPath, ok := svnpath.URISkipAncestor(root, session.URL())
	if !ok {
		return "", svn.NewError(svn.ErrRAIllegalURL, session.URL())
	}
	kind, err := session.CheckPath(ctx, "", revision)
	if err != nil {
		return "", err
	}
	if kind == svn.NodeNone {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' doesn't exist", session.URL()))
	}
	if kind != svn.NodeDir {
		return "", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("URL '%s' refers to a file, not a directory", session.URL()))
	}
	return reposPath, nil
}

// libsvn_client/checkout.c: resume a matching WC instead of reinitializing it.
// A nil database with no error means the destination needs a fresh checkout.
func resumeCheckout(ctx context.Context, session ra.Session, destination, uuid string, options *UpdateOptions) (*Database, error) {
	stat, err := os.Lstat(destination)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect checkout destination %q: %w", destination, err)
	}
	if !stat.IsDir() {
		return nil, svn.NewError(svn.ErrWCNodeKindChange, fmt.Sprintf("'%s' already exists and is not a directory", destination))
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
		return nil, database.Close()
	}
	if err == nil {
		err = database.checkCheckoutResume(info, destination, session.URL(), uuid, options)
	}
	if err != nil {
		_ = database.Close()
		return nil, err
	}
	return database, nil
}

func (database *Database) checkCheckoutResume(info *Info, destination, url, uuid string, options *UpdateOptions) error {
	if info.URL != strings.TrimSuffix(url, "/") || info.RepositoryUUID != uuid {
		return svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("'%s' is already a working copy for a different URL", destination))
	}
	if (options.StorePristine == nil || *options.StorePristine) != database.StorePristine() {
		return svn.NewError(svn.ErrWCDifferentStorePristine, fmt.Sprintf("'%s' is an existing working copy with different 'store-pristine' setting", info.Path))
	}
	if options.Depth == svn.DepthUnknown {
		return nil
	}
	depth := options.Depth
	options.SetDepth = &depth
	return nil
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
	if err = database.verifyNoWorkForPath(ctx, target); err != nil {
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
		return svn.InvalidRevnum, database.excludeTarget(ctx, session, target, targetPath, &options)
	}
	op := updateDrive{
		session: session, revision: revision, switchURL: switchURL, options: options,
		target: target, targetPath: filepath.Join(database.wcRoot, filepath.FromSlash(target)),
	}
	anchor, restoreURL, err := op.anchor(ctx, database)
	if err != nil || anchor == "" {
		return svn.InvalidRevnum, err
	}
	if err = op.run(ctx, database, anchor, restoreURL); err != nil {
		return svn.InvalidRevnum, err
	}
	return revision, nil
}

// SkipsUpdate reports whether an update leaves targetPath alone, and tells options.Notify why. It needs no server.
// Ported from libsvn_client/update.c: update_internal. The update editor handles tree conflicts.
func (database *Database) SkipsUpdate(ctx context.Context, targetPath string, options UpdateOptions) (bool, error) {
	if database == nil {
		return false, svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return false, err
	}
	op := updateDrive{options: options, target: target, targetPath: filepath.Join(database.wcRoot, filepath.FromSlash(target))}
	if target != "" && !options.Parents {
		if skip, parentErr := op.skipsOrphan(ctx, database, filepath.Dir(op.targetPath)); skip || parentErr != nil {
			return skip, parentErr
		}
	}
	info, err := database.Info(ctx, op.targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return false, nil
	}
	if err != nil || info.Conflict == nil {
		return false, err
	}
	if info.Conflict.dropResolved(); !info.Conflict.Text && !info.Conflict.Property {
		return false, nil
	}
	op.notifySkip("", 'C')
	return true, nil
}

// skipsOrphan skips a target whose parent is not in the repository.
func (op *updateDrive) skipsOrphan(ctx context.Context, db *Database, parent string) (bool, error) {
	base, err := db.BaseInfo(ctx, parent)
	if err == nil && base.Presence != PresenceNotPresent && base.Presence != PresenceExcluded {
		return false, nil
	}
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return false, err
	}
	info, err := db.Info(ctx, parent)
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && info.Presence != PresenceNormal {
		return false, svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", parent))
	}
	if err != nil {
		return false, err
	}
	op.notifySkip("Has no versioned parent", 0)
	return true, nil
}

func (database *Database) excludeTarget(ctx context.Context, session ra.Session, target, targetPath string, options *UpdateOptions) error {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	if target == "" || info.FileExternal || database.isSwitched(ctx, info) {
		reason := "switched path"
		if target == "" {
			reason = "working copy root"
		}
		return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot exclude '%s': it is a %s", info.Path, reason))
	}
	var excluded excludedExternalsResult
	if !options.IgnoreExternals {
		if excluded, err = database.removeExcludedExternals(ctx, session, target, options.Notify); err != nil {
			return err
		}
	}
	if err = database.cropDepth(ctx, targetPath, svn.DepthExclude, options.Notify, excluded.left); err != nil {
		return err
	}
	return excluded.failure
}

type excludedExternalsResult struct {
	left    []string
	failure error
}

// removeExcludedExternals removes externals under target, returning paths that
// left local files behind (including locked externals so holdsOnly ignores
// their unversioned intermediate directories) and a soft E205011 failure when
// one or more externals were locked.
func (database *Database) removeExcludedExternals(ctx context.Context, session ra.Session, target string, fn notify.Func) (excludedExternalsResult, error) {
	externals, err := database.Externals(ctx)
	if err != nil {
		return excludedExternalsResult{}, err
	}
	enclosing := make(map[string]External)
	for _, ext := range externals {
		if ext.Kind == svn.NodeDir {
			enclosing[ext.LocalPath] = ext
		}
	}
	var res excludedExternalsResult
	var lockedCauses error
	for _, ext := range externals {
		if err = ctx.Err(); err != nil {
			return excludedExternalsResult{}, err
		}
		if !svnpath.RelpathIsAncestor(target, ext.DefinitionPath) || !svnpath.RelpathIsAncestor(ext.DefinitionPath, ext.LocalPath) {
			continue
		}
		ext = database.resolveExcludedPegContext(ctx, session, ext, enclosing)
		lockedErr, keepLeft, fatalErr := database.removeExcludedExternal(ctx, ext, enclosing, fn)
		if fatalErr != nil {
			return excludedExternalsResult{}, fatalErr
		}
		if keepLeft {
			res.left = append(res.left, ext.LocalPath)
		}
		if lockedErr != nil {
			lockedCauses = errors.Join(lockedCauses, lockedErr)
		}
	}
	if lockedCauses != nil {
		res.failure = svn.Wrap(svn.ErrCLErrorProcessingExternals, svn.ErrExternalsProcessingMessage, lockedCauses)
	}
	return res, nil
}

func (database *Database) resolveExcludedPegContext(ctx context.Context, session ra.Session, ext External, enclosing map[string]External) External {
	if session == nil {
		return ext
	}
	resolveEnclosingPegURLs(ctx, session, database.RepositoryRoot(), database.callbacks, ext.LocalPath, enclosing)
	if ext.Kind == svn.NodeDir && ext.OperativeURL == "" && needsPegURLResolution(ext) {
		ext.OperativeURL = resolvePegOperativeURL(ctx, session, database.RepositoryRoot(), database.callbacks, ext)
	}
	return ext
}

func needsPegURLResolution(ext External) bool {
	return ext.Operative.Kind != svn.RevisionUnspecified && ext.Operative != ext.Peg
}

func resolveEnclosingPegURLs(ctx context.Context, session ra.Session, repoRoot string, callbacks *ra.Callbacks, targetRel string, enclosing map[string]External) {
	for dir, enc := range enclosing {
		if dir == targetRel || !svnpath.RelpathIsAncestor(dir, targetRel) || enc.OperativeURL != "" || !needsPegURLResolution(enc) {
			continue
		}
		if resolved := resolvePegOperativeURL(ctx, session, repoRoot, callbacks, enc); resolved != "" {
			enc.OperativeURL = resolved
			enclosing[dir] = enc
		}
	}
}

type pegSession struct {
	session ra.Session
	root    string
	relPath string
	cleanup func()
}

func openPegSession(ctx context.Context, session ra.Session, wantURL string, callbacks *ra.Callbacks) (pegSession, bool) {
	if p, underSession := svnpath.URISkipAncestor(session.URL(), wantURL); underSession {
		root, err := session.RepositoryRoot(ctx)
		if err != nil {
			return pegSession{}, false
		}
		return pegSession{session: session, root: root, relPath: p, cleanup: func() {}}, true
	}
	extSession, _, err := ra.Open(ctx, wantURL, callbacks)
	if err != nil {
		return pegSession{}, false
	}
	root, err := extSession.RepositoryRoot(ctx)
	if err != nil {
		_ = extSession.Close()
		return pegSession{}, false
	}
	return pegSession{session: extSession, root: root, cleanup: func() { _ = extSession.Close() }}, true
}

func resolvePegOperativeURL(ctx context.Context, session ra.Session, repoRoot string, callbacks *ra.Callbacks, ext External) string {
	wantURL, ok := expectedExternalURL(repoRoot, ext.DefinitionReposPath)
	if !ok {
		return ""
	}
	ps, ok := openPegSession(ctx, session, wantURL, callbacks)
	if !ok {
		return ""
	}
	defer ps.cleanup()
	pegRev, err := resolveExternalRevision(ctx, ps.session, ext.Peg)
	if err != nil {
		return ""
	}
	opRev, err := resolveExternalRevision(ctx, ps.session, ext.Operative)
	if err != nil {
		return ""
	}
	if pegRev == opRev {
		return wantURL
	}
	locations, err := ps.session.GetLocations(ctx, ps.relPath, pegRev, []svn.Revnum{opRev})
	if err != nil {
		return ""
	}
	loc, ok := locations[opRev]
	if !ok {
		return ""
	}
	return svnpath.URIJoin(ps.root, strings.TrimPrefix(loc, "/"))
}

func resolveExternalRevision(ctx context.Context, session ra.Session, rev svn.Revision) (svn.Revnum, error) {
	switch rev.Kind {
	case svn.RevisionNumber:
		return rev.Number, nil
	case svn.RevisionDate:
		return session.DatedRevision(ctx, rev.Date)
	case svn.RevisionHead, svn.RevisionUnspecified:
		return session.LatestRevision(ctx)
	case svn.RevisionCommitted, svn.RevisionPrevious, svn.RevisionBase, svn.RevisionWorking:
		return svn.InvalidRevnum, svn.ErrClientBadRevision
	default:
		return svn.InvalidRevnum, svn.ErrClientBadRevision
	}
}

func (database *Database) removeExcludedExternal(ctx context.Context, ext External, enclosing map[string]External, fn notify.Func) (lockedErr error, keepLeft bool, fatalErr error) { //nolint:nonamedreturns // distinguishes locked warning from fatal abort
	removeErr := database.RemoveExternalWithEnclosing(ctx, ext, false, enclosing)
	extPath := filepath.Join(database.wcRoot, filepath.FromSlash(ext.LocalPath))
	switch {
	case errors.Is(removeErr, ErrExternalRestore):
		// Retry restoring only this failed entry before aborting exclusion
		// so a locked external's registration is not lost, without touching
		// earlier completed removals.
		if retryErr := database.RestoreExternal(withoutCancel(ctx), ext); retryErr != nil {
			removeErr = errors.Join(removeErr, retryErr)
		}
		return nil, false, removeErr
	case errors.Is(removeErr, ErrExternalDetached) || errors.Is(removeErr, ErrExternalParentCleanup):
		return nil, false, removeErr
	case errors.Is(removeErr, svn.ErrWCLeftLocalMod) || errors.Is(removeErr, svn.ErrClientModified):
		// Matching Apache svn 1.15.0: an edited or unversioned-file-bearing
		// external stays on disk while exclusion completes and prints
		// "Left local modifications as ...".
		keepLeft = true
	case ext.Kind != svn.NodeFile && errors.Is(removeErr, svn.ErrWCObstructedUpdate):
		// Matching Apache svn 1.15.0: a directory external replaced by a
		// plain file, non-WC directory, or symlink is detached, left on disk,
		// and excluded cleanly without "Left local modifications".
		keepLeft = true
		removeErr = nil
	case errors.Is(removeErr, svn.ErrWCLocked):
		// Include the locked path in left so holdsOnly ignores any
		// unversioned intermediate directories (e.g. e/vendor for
		// e/vendor/ext) and cropDepth still marks target excluded.
		if fn != nil {
			fn(notify.Notify{Action: notify.ActionExternalRemoved, Path: extPath, Error: removeErr})
			fn(notify.Notify{Action: notify.ActionFailedExternal, Path: extPath, Error: removeErr})
		}
		return removeErr, true, nil
	case removeErr != nil:
		return nil, false, removeErr
	}
	if fn != nil {
		fn(notify.Notify{Action: notify.ActionExternalRemoved, Path: extPath, Error: removeErr})
	}
	return nil, keepLeft, nil
}

type updateDrive struct {
	session            ra.Session
	revision           svn.Revnum
	switchURL          string
	target, targetPath string
	options            UpdateOptions
}

// libsvn_client/{update,switch}.c: the editor and RA share an anchor.
// An empty anchor means the target was skipped.
func (op *updateDrive) anchor(ctx context.Context, db *Database) (string, string, error) {
	if op.target == "" {
		return op.targetPath, "", nil
	}
	if op.switchURL == "" {
		skip, err := op.checkAncestors(ctx, db)
		if err != nil || skip {
			return "", "", err
		}
	}
	editorAnchor := op.targetPath
	if !db.isSwitchedBaseDirectory(ctx, op.target) {
		editorAnchor = filepath.Dir(op.targetPath)
		op.options.switchTarget = filepath.Base(op.targetPath)
	}
	anchor, err := op.anchorInfo(ctx, db, editorAnchor)
	if err != nil || anchor == nil {
		return "", "", err
	}
	originalURL := op.session.URL()
	if anchor.URL == "" || anchor.URL == originalURL {
		return editorAnchor, "", nil
	}
	if err = op.session.Reparent(ctx, anchor.URL); err != nil {
		return "", "", err
	}
	return editorAnchor, originalURL, nil
}

// isSwitchedBaseDirectory looks below local deletions and replacements.
func (database *Database) isSwitchedBaseDirectory(ctx context.Context, relpath string) bool {
	node, err := database.readNode(ctx, "NODES_BASE", relpath)
	return err == nil && node.kind == svn.NodeDir.String() && database.isSwitchedBase(ctx, relpath, node.reposPath)
}

func (database *Database) isSwitchedBase(ctx context.Context, relpath, reposPath string) bool {
	parent, err := database.readNode(ctx, "NODES_BASE", svnpath.RelpathDirname(relpath))
	return err == nil && reposPath != path.Join(parent.reposPath, path.Base(relpath))
}

func (op *updateDrive) checkAncestors(ctx context.Context, db *Database) (bool, error) {
	for current := op.targetPath; ; current = filepath.Dir(current) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		node, err := db.InfoIncludingConflicts(ctx, current)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return false, err
		}
		if node != nil && node.Conflict != nil && node.Conflict.Tree && (current != op.targetPath || node.Presence != PresenceNotPresent) {
			op.notifySkip("", 'C')
			return true, nil
		}
		if node != nil && current != op.targetPath && node.MovedTo != "" && node.Schedule == ScheduleDelete && node.Revision != op.revision {
			op.options.movedAncestor = current
		}
		if current == db.wcRoot {
			return false, nil
		}
	}
}

func (op *updateDrive) anchorInfo(ctx context.Context, db *Database, editorAnchor string) (*Info, error) {
	anchor, err := db.Info(ctx, editorAnchor)
	if op.options.Parents && (errors.Is(err, svn.ErrWCPathNotFound) || err == nil && anchor.Presence == PresenceExcluded) {
		parentOptions := op.options
		parentOptions.SetDepth = nil
		parentOptions.Depth = svn.DepthEmpty
		if _, err = db.Update(ctx, op.session, editorAnchor, op.revision, parentOptions); err == nil {
			anchor, err = db.Info(ctx, editorAnchor)
		}
	}
	base, baseErr := db.BaseInfo(ctx, editorAnchor) // Below a local addition there can still be a versioned parent.
	if err == nil && anchor.Schedule == ScheduleAdd && (errors.Is(baseErr, svn.ErrWCPathNotFound) || baseErr == nil && base.Presence != PresenceNormal && base.Presence != PresenceIncomplete) {
		op.notifySkip("Has no versioned parent", 0)
		return nil, nil
	}
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && (anchor.Presence == PresenceNotPresent || anchor.Presence == PresenceExcluded) {
		return nil, svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", editorAnchor))
	}
	if err != nil {
		return nil, err
	}
	return base, baseErr
}

func (op *updateDrive) notifySkip(reason string, state byte) {
	if op.options.Notify != nil {
		op.options.Notify(notify.Notify{Action: notify.ActionSkip, Path: op.targetPath, ContentState: state, SkipReason: reason})
	}
}

func (op *updateDrive) run(ctx context.Context, db *Database, anchor, restoreURL string) (resultErr error) {
	if restoreURL != "" {
		defer func() {
			if err := reparentRestore(ctx, op.session, restoreURL); resultErr == nil {
				resultErr = err
			}
		}()
	}
	options := &op.options
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
		if err := db.CropDepth(ctx, op.targetPath, options.Depth, options.Notify); err != nil {
			return err
		}
	} else if options.Depth == svn.DepthEmpty || options.Depth == svn.DepthFiles {
		if err := op.shallowDirents(ctx, db); err != nil {
			return err
		}
	}
	if err := op.report(ctx, db, anchor); err != nil {
		return err
	}
	if options.SetDepth != nil {
		if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET depth=? WHERE wc_id=? AND local_relpath=? AND op_depth=0 AND kind='dir'`, options.Depth.String(), db.wcID, op.target); err != nil {
			return sqlTargetError("set working copy depth for", op.target, err)
		}
	}
	// libsvn_client/iprops.c: WC roots and switches cannot inherit locally.
	return db.refreshInherited(ctx, op.session, op.target, op.revision, options.Depth)
}

// update_editor.c:5239. A shallow drive omits additions that a later
// ambient-depth update would otherwise think were already present.
func (op *updateDrive) shallowDirents(ctx context.Context, db *Database) error {
	base, err := db.BaseInfo(ctx, op.targetPath)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if base == nil || base.Presence != PresenceNormal || base.Kind != svn.NodeDir || base.Depth <= op.options.Depth {
		return nil
	}
	url := base.URL
	if op.switchURL != "" {
		url = op.switchURL
	}
	rel, ok := svnpath.URISkipAncestor(op.session.URL(), url)
	if !ok {
		return nil
	}
	op.options.dirents, _, _, err = op.session.GetDir(ctx, rel, op.revision, svn.DirentKind)
	if errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNotDirectory) {
		return nil
	}
	return err
}

func (op *updateDrive) report(ctx context.Context, db *Database, anchor string) error {
	options := &op.options
	editor, err := NewUpdateEditor(ctx, db, anchor, *options)
	if err != nil {
		return err
	}
	// Matches libsvn_client/update.c and switch.c: both disable send_copyfrom_args.
	var reporter ra.Reporter
	if op.switchURL == "" {
		// update.c:548. Non-sticky infinity respects the reported ambient depths.
		depth := options.Depth
		if depth == svn.DepthInfinity && options.SetDepth == nil {
			depth = svn.DepthUnknown
		}
		reporter, err = op.session.DoUpdate(ctx, op.revision, options.switchTarget, depth, false, false, editor)
	} else {
		reporter, err = op.session.DoSwitch(ctx, op.revision, options.switchTarget, options.Depth, op.switchURL, false, options.IgnoreAncestry, editor)
	}
	if err != nil {
		_ = editcleanup.Abort(ctx, editor)
		return err
	}
	if err = db.crawl(ctx, op.targetPath, options.Depth, reporter, options); err != nil {
		_ = editcleanup.AbortReport(ctx, reporter)
		_ = editcleanup.Abort(ctx, editor)
		return err
	}
	return nil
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
