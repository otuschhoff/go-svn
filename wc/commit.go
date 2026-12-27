package wc

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// CommitOptions controls target selection, revision properties and post-commit cleanup.
type CommitOptions struct {
	RevisionProperties svn.Props
	LogMessage         func() (string, error) // Called after harvesting, only for non-empty commits.
	Depth              svn.Depth
	Changelists        []string
	KeepChangelists    bool
	KeepLocks          bool
	IncludeExternals   bool
	Notify             notify.Func
	TargetLocks        *CommitTargetLocks // Optional pre-locked secondary primary WCs from LockCommitTargets.
}

// CommitTargetLocks holds write locks and open handles for secondary primary
// working copies locked during commit preflight so they stay locked across
// external commits and the main commit without a lock/re-lock gap.
type CommitTargetLocks struct {
	entries []commitTargetLock
	byRoot  map[string]*Database
}

type commitTargetLock struct {
	db   *Database
	lock *WCLock
}

// Close releases all held secondary WC locks and closes their database handles.
func (l *CommitTargetLocks) Close(ctx context.Context) error {
	if l == nil {
		return nil
	}
	noCancel := withoutCancel(ctx)
	var result error
	for _, entry := range slices.Backward(l.entries) {
		if entry.lock != nil {
			result = errors.Join(result, entry.lock.Release(noCancel))
		}
		if entry.db != nil {
			result = errors.Join(result, entry.db.Close())
		}
	}
	l.entries = nil
	l.byRoot = nil
	return result
}

// Database returns the pre-locked Database handle for root, if held by l.
func (l *CommitTargetLocks) Database(root string) *Database {
	if l == nil {
		return nil
	}
	return l.byRoot[root]
}

// LockRoot opens, acquires a WC write lock on, and runs VerifyNoWork on root
// if not already held by l, returning the locked Database handle.
func (l *CommitTargetLocks) LockRoot(ctx context.Context, root string, callbacks *ra.Callbacks) (*Database, error) {
	if l == nil {
		return nil, svn.ErrIncorrectParams
	}
	if existing := l.byRoot[root]; existing != nil {
		return existing, nil
	}
	db, err := Open(ctx, root, Options{Writable: true, Callbacks: callbacks})
	if err != nil {
		return nil, err
	}
	lock, err := db.AcquireLock(ctx, root, -1)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = db.VerifyNoWork(ctx); err != nil {
		_ = lock.Release(withoutCancel(ctx))
		_ = db.Close()
		return nil, err
	}
	if l.byRoot == nil {
		l.byRoot = make(map[string]*Database)
	}
	l.entries = append(l.entries, commitTargetLock{db: db, lock: lock})
	l.byRoot[root] = db
	return db, nil
}

// LockCommitTargets verifies the primary working copy has no pending work and
// locks and verifies every distinct secondary primary working copy referenced
// by targets, holding all secondary locks until Close is called.
func (database *Database) LockCommitTargets(ctx context.Context, targets []string) (*CommitTargetLocks, error) {
	if database == nil || database.sql == nil {
		return nil, svn.ErrIncorrectParams
	}
	if err := database.VerifyNoWork(ctx); err != nil {
		return nil, err
	}
	locks := &CommitTargetLocks{byRoot: make(map[string]*Database)}
	if len(targets) <= 1 {
		return locks, nil
	}
	baseInfo, err := database.Info(ctx, database.wcRoot)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{database.wcRoot: true}
	for _, target := range targets[1:] {
		root, findErr := FindRoot(ctx, target)
		if findErr != nil {
			_ = locks.Close(ctx)
			return nil, findErr
		}
		if seen[root] {
			continue
		}
		seen[root] = true
		db, openErr := Open(ctx, root, Options{Writable: true, Callbacks: database.callbacks})
		if openErr != nil {
			_ = locks.Close(ctx)
			return nil, openErr
		}
		lock, lockErr := database.lockCommitRoot(ctx, db, root, baseInfo.URL)
		if lockErr != nil {
			_ = db.Close()
			_ = locks.Close(ctx)
			return nil, lockErr
		}
		if workErr := db.VerifyNoWork(ctx); workErr != nil {
			_ = lock.Release(withoutCancel(ctx))
			_ = db.Close()
			_ = locks.Close(ctx)
			return nil, workErr
		}
		locks.entries = append(locks.entries, commitTargetLock{db: db, lock: lock})
		locks.byRoot[root] = db
	}
	return locks, nil
}

const (
	inlineCommitFileLimit = 64 << 10
	inlineCommitBudget    = 16 << 20
)

type commitNode struct {
	db               *Database
	path             string
	info             *Info
	status           *Status
	baseChecksum     *svn.Checksum
	baseMD5          svn.Checksum
	baseSHA1         svn.Checksum
	baseSize         int64
	baseBytes        []byte
	stagedPath       string
	workingBytes     []byte
	workingInline    bool
	workingMD5       svn.Checksum
	workingSHA1      svn.Checksum
	workingSize      int64
	properties       svn.Props
	replaceInherited bool
}

// inherited reports an unchanged node that is committed only as a part of its copied parent.
func (node *commitNode) inherited() bool {
	return node.info.Copied && node.info.OperationDepth < relpathDepth(node.path) && node.status.TextStatus != StatusModified && node.status.PropertyStatus != StatusModified
}

func (node *commitNode) notify(fn notify.Func, action notify.Action) {
	if fn != nil {
		fn(notify.Notify{Action: action, Path: node.info.Path, Kind: node.info.Kind, Copied: node.info.Copied, Revision: svn.InvalidRevnum, MimeType: string(node.properties[props.MIMEType])})
	}
}

var errCommitMissingRevInfo = errors.New("commit completed without revision information")

// Commit commits changes under targetPath. The caller owns the working copy lock.
func (database *Database) Commit(ctx context.Context, session ra.Session, targetPath string, options CommitOptions) (*ra.CommitInfo, error) {
	return database.CommitTargets(ctx, session, []string{targetPath}, options)
}

type commitGroup struct {
	db    *Database
	paths []string
	nodes map[string]*commitNode
	locks map[string]string
}

type commitPlan struct {
	base               *Info
	edits              map[string]*commitNode
	directoryRevisions map[string]svn.Revnum
	lockTokens         map[string]string
}

// CommitTargets harvests all targets sharing a checkout URL into a single
// editor. As with Commit, the caller owns the primary working copy lock.
func (database *Database) CommitTargets(ctx context.Context, session ra.Session, targets []string, options CommitOptions) (*ra.CommitInfo, error) {
	if session == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil RA session")
	}
	return database.CommitTargetsWith(ctx, func(context.Context) (ra.Session, error) { return session, nil }, targets, options)
}

// CommitTargetsWith is CommitTargets that calls connect only when there is something to commit, and, unless a copy or
// move has to look at the repository, its log message is known. It may call connect more than once, for the same
// session, and does not close it.
func (database *Database) CommitTargetsWith(ctx context.Context, connect func(context.Context) (ra.Session, error), targets []string, options CommitOptions) (*ra.CommitInfo, error) {
	if !database.writable {
		return nil, svn.ErrWCNotLocked
	}
	if len(targets) == 0 {
		return nil, svn.ErrIncorrectParams
	}
	if connect == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil RA session connector")
	}
	if err := database.VerifyNoWork(ctx); err != nil {
		return nil, err
	}
	safeConnect := func(ctx context.Context) (ra.Session, error) {
		session, err := connect(ctx)
		if err != nil {
			return nil, err
		}
		if session == nil {
			return nil, svn.NewError(svn.ErrIncorrectParams, "nil RA session")
		}
		return session, nil
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	baseInfo, err := database.Info(ctx, database.wcRoot)
	if err != nil {
		return nil, err
	}
	if len(targets) == 1 {
		group := &commitGroup{db: database, paths: targets}
		return database.commitGroups(ctx, safeConnect, baseInfo, targets[0], []*commitGroup{group}, options)
	}
	return database.commitMultiple(ctx, safeConnect, baseInfo, targets, options)
}

func (database *Database) commitMultiple(ctx context.Context, connect func(context.Context) (ra.Session, error), base *Info, targets []string, options CommitOptions) (_ *ra.CommitInfo, resultErr error) {
	primary := &commitGroup{db: database}
	groups := []*commitGroup{primary}
	byRoot := map[string]*commitGroup{database.wcRoot: primary}
	for _, target := range targets {
		root, err := FindRoot(ctx, target)
		if err != nil {
			return nil, err
		}
		if group := byRoot[root]; group != nil {
			group.paths = append(group.paths, target)
			continue
		}
		if prelocked := options.TargetLocks.Database(root); prelocked != nil {
			if err = database.verifyCommitRootIdentity(ctx, prelocked, root, base.URL); err != nil {
				return nil, err
			}
			group := &commitGroup{db: prelocked, paths: []string{target}}
			groups = append(groups, group)
			byRoot[root] = group
			continue
		}
		db, err := Open(ctx, root, Options{Writable: true, Callbacks: database.callbacks})
		if err != nil {
			return nil, err
		}
		defer func() {
			if closeErr := db.Close(); resultErr == nil {
				resultErr = closeErr
			}
		}()
		lock, err := database.lockCommitRoot(ctx, db, root, base.URL)
		if err != nil {
			return nil, err
		}
		defer func() {
			if releaseErr := lock.Release(context.WithoutCancel(ctx)); resultErr == nil {
				resultErr = releaseErr
			}
		}()
		group := &commitGroup{db: db, paths: []string{target}}
		groups = append(groups, group)
		byRoot[root] = group
	}
	return database.commitGroups(ctx, connect, base, database.wcRoot, groups, options)
}

func (database *Database) verifyCommitRootIdentity(ctx context.Context, db *Database, root, baseURL string) error {
	info, err := db.Info(ctx, root)
	if err != nil {
		return err
	}
	if !svnpath.URIIsAncestor(baseURL, info.URL) || db.RepositoryRoot() != database.RepositoryRoot() || db.RepositoryUUID() != database.RepositoryUUID() {
		return svn.NewError(svn.ErrWCNotWorkingCopy, "Are all targets part of the same working copy?")
	}
	return nil
}

func (database *Database) lockCommitRoot(ctx context.Context, db *Database, root, baseURL string) (*WCLock, error) {
	if err := database.verifyCommitRootIdentity(ctx, db, root, baseURL); err != nil {
		return nil, err
	}
	return db.AcquireLock(ctx, root, -1)
}

func (database *Database) commitGroups(ctx context.Context, connect func(context.Context) (ra.Session, error), baseInfo *Info, targetPath string, groups []*commitGroup, options CommitOptions) (*ra.CommitInfo, error) {
	selected := make(map[string]bool, len(options.Changelists))
	for _, cl := range options.Changelists {
		selected[cl] = true
	}
	plan := &commitPlan{
		base:               baseInfo,
		edits:              make(map[string]*commitNode),
		directoryRevisions: map[string]svn.Revnum{"": baseInfo.Revision},
		lockTokens:         make(map[string]string),
	}
	for _, group := range groups {
		defer group.removeStagedFiles()
		if err := group.harvest(ctx, connect, plan, options, selected); err != nil {
			return nil, err
		}
	}
	if len(plan.edits) == 0 {
		return nil, svn.NewError(svn.ErrClientNoVersionedParent, "no changes to commit")
	}
	if err := options.setLogMessage(); err != nil {
		return nil, err
	}
	session, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	committed, err := database.sendCommit(ctx, session, plan, targetPath, options)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if err := g.db.finalizeCommittedMetadata(ctx, g.nodes, baseInfo.RepositoryPath, g.locks, committed, options); err != nil {
			return committed, err
		}
		if err := g.db.RunWorkQueue(ctx); err != nil {
			return committed, err
		}
	}
	return committed, nil
}

func (group *commitGroup) removeStagedFiles() {
	for _, node := range group.nodes {
		if node.stagedPath != "" {
			_ = os.Remove(node.stagedPath)
		}
	}
}

func (group *commitGroup) harvest(ctx context.Context, connect func(context.Context) (ra.Session, error), plan *commitPlan, options CommitOptions, selected map[string]bool) error {
	if err := group.db.VerifyNoWork(ctx); err != nil {
		return err
	}
	group.nodes = make(map[string]*commitNode)
	for _, target := range group.paths {
		_, err := group.db.InfoIncludingConflicts(ctx, target)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not under version control", absolutePath(target)))
		}
		if err != nil {
			return err
		}
		if err := group.db.harvestCommit(ctx, target, options, selected, group.nodes); err != nil {
			return err
		}
	}
	if err := group.db.collectEdits(ctx, connect, plan.base, group.nodes, plan.edits, plan.directoryRevisions); err != nil {
		return err
	}
	locks, err := group.db.commitLocks(ctx, plan.base.RepositoryPath, group.paths, group.nodes, options, selected)
	if err != nil {
		return err
	}
	group.locks = locks
	maps.Copy(plan.lockTokens, locks)
	return nil
}

func (options *CommitOptions) setLogMessage() error {
	if options.LogMessage == nil {
		return nil
	}
	msg, err := options.LogMessage()
	if err != nil {
		return err
	}
	options.RevisionProperties = options.RevisionProperties.Clone()
	if options.RevisionProperties == nil {
		options.RevisionProperties = make(svn.Props)
	}
	options.RevisionProperties[props.Log] = []byte(msg)
	return nil
}

func (database *Database) sendCommit(ctx context.Context, session ra.Session, plan *commitPlan, targetPath string, options CommitOptions) (*ra.CommitInfo, error) {
	var committed *ra.CommitInfo
	editor, err := session.GetCommitEditor(ctx, options.RevisionProperties, plan.lockTokens, options.KeepLocks, func(info *ra.CommitInfo) error {
		if info == nil {
			return errCommitMissingRevInfo
		}
		committed = new(*info)
		return nil
	})
	if err != nil {
		return nil, err
	}
	root, err := editor.OpenRoot(ctx, plan.base.Revision)
	if err != nil {
		return nil, err
	}
	if err = database.driveCommit(ctx, root, plan, options.Notify); err != nil {
		_ = editcleanup.Abort(ctx, editor)
	} else {
		if options.Notify != nil {
			options.Notify(notify.Notify{Action: notify.ActionCommitFinalizing, Path: targetPath})
		}
		err = editor.CloseEdit(ctx)
	}
	if err != nil && len(plan.edits) == 1 {
		for _, node := range plan.edits {
			// svn names the file for a lock error only while it sends that file. Over file:// that check comes with the commit here.
			if located := commitError(node.info, err); errors.Is(located, svn.ErrWCNotUpToDate) || strings.HasPrefix(session.URL(), "file:") {
				return nil, located
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if committed == nil {
		return nil, errCommitMissingRevInfo
	}
	if options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionCommitCompleted, Path: targetPath, Revision: committed.Revision})
	}
	return committed, nil
}

func (database *Database) driveCommit(ctx context.Context, root delta.DirEditor, plan *commitPlan, fn notify.Func) error {
	if rootNode := plan.edits[""]; rootNode != nil {
		rootNode.notify(fn, notify.ActionCommitModified)
		if err := sendPropertyChanges(ctx, root.ChangeProp, rootNode.info.BaseProperties, rootNode.properties); err != nil {
			return err
		}
	}
	err := delta.PathDriverRevisions(ctx, root, commitPaths(plan.edits), func(name string) svn.Revnum {
		if rev, ok := plan.directoryRevisions[name]; ok {
			return rev
		}
		return svn.InvalidRevnum
	}, func(ctx context.Context, parent delta.DirEditor, name string) (delta.DirEditor, error) {
		dir, driveErr := database.driveCommitNode(ctx, parent, name, plan.edits, fn)
		return dir, commitError(plan.edits[name].info, driveErr)
	})
	if err != nil {
		return err
	}
	return root.Close(ctx)
}

func (database *Database) collectEdits(ctx context.Context, connect func(context.Context) (ra.Session, error), baseInfo *Info, nodes, edits map[string]*commitNode, directoryRevisions map[string]svn.Revnum) error {
	youngest := svn.InvalidRevnum
	locals := make([]string, 0, len(nodes))
	for local := range nodes {
		locals = append(locals, local)
	}
	slices.Sort(locals)
	for _, local := range locals {
		if err := ctx.Err(); err != nil {
			return err
		}
		node := nodes[local]
		if err := database.checkCommitMoves(ctx, connect, node.info, nodes, baseInfo.Revision, &youngest); err != nil {
			return err
		}
		skip, err := node.checkInheritedChild(ctx, connect, nodes[svnpath.RelpathDirname(local)], baseInfo.RepositoryPath)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if err := database.resolveCommitPath(ctx, node, nodes); err != nil {
			return err
		}
		if err := database.recordCommitEdit(ctx, node, baseInfo.RepositoryPath, edits, directoryRevisions); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) checkCommitMoves(ctx context.Context, connect func(context.Context) (ra.Session, error), info *Info, nodes map[string]*commitNode, anchor svn.Revnum, youngest *svn.Revnum) error {
	for _, move := range []struct{ direction, partner string }{{"from", info.MovedFrom}, {"to", info.MovedTo}} {
		if move.partner == "" {
			continue
		}
		other, err := database.localRelpath(move.partner)
		if err != nil {
			return err
		}
		if nodes[other] == nil {
			return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Cannot commit '%s' because it was moved %s '%s' which is not part of the commit; both sides of the move must be committed together", info.Path, move.direction, move.partner))
		}
		if move.direction == "from" {
			if err := nodes[other].promoteMoveSource(ctx, connect, info, anchor, youngest); err != nil {
				return err
			}
		}
	}
	return nil
}

// commit.c:951. The matching delete checks the original revision for us.
func (node *commitNode) promoteMoveSource(ctx context.Context, connect func(context.Context) (ra.Session, error), destination *Info, anchor svn.Revnum, youngest *svn.Revnum) error {
	info := node.info
	if info.Schedule != ScheduleDelete || info.OperationDepth != relpathDepth(node.path) || info.RepositoryPath != destination.CopyFromPath || info.Revision != destination.CopyFromRevision || info.Copied {
		return nil
	}
	if !youngest.IsValid() {
		session, err := connect(ctx)
		if err != nil {
			return err
		}
		revision, err := session.LatestRevision(ctx)
		if err != nil {
			return err
		}
		*youngest = revision
	}
	// Don't promote a mixed-revision subtree below a newer anchor.
	if info.Kind != svn.NodeDir || anchor <= info.Revision {
		destination.CopyFromRevision = max(destination.CopyFromRevision, *youngest)
	}
	return nil
}

// A separate operation under a copied parent may replace an inherited child.
func (node *commitNode) checkInheritedChild(ctx context.Context, connect func(context.Context) (ra.Session, error), parent *commitNode, base string) (bool, error) {
	if parent == nil || !parent.info.Copied || (node.status.NodeStatus != StatusAdded && node.info.Presence != PresenceNotPresent) {
		return false, nil
	}
	original := svnpath.RelpathJoin(parent.info.CopyFromPath, path.Base(node.path))
	rel, ok := svnpath.RelpathSkipAncestor(base, original)
	if !ok {
		return false, nil
	}
	session, err := connect(ctx)
	if err != nil {
		return false, err
	}
	kind, err := session.CheckPath(ctx, rel, parent.info.CopyFromRevision)
	if err != nil {
		return false, err
	}
	if node.info.Presence == PresenceNotPresent && kind == svn.NodeNone {
		// Keep it for local cleanup, but there is no inherited path to delete.
		return true, nil
	}
	node.replaceInherited = kind != svn.NodeNone
	return false, nil
}

func (database *Database) resolveCommitPath(ctx context.Context, node *commitNode, nodes map[string]*commitNode) error {
	info := node.info
	if info.OperationDepth <= 0 || (info.Schedule == ScheduleDelete && info.RepositoryPath != "" && !info.Copied) {
		return nil
	}
	parent := info
	for parent.OperationDepth > 0 {
		if parent != info && parent.OperationDepth == relpathDepth(parent.RelativePath) && nodes[parent.RelativePath] == nil {
			return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not known to exist in the repository and is not part of the commit, yet its child '%s' is part of the commit", parent.Path, info.Path))
		}
		var err error
		parent, err = database.Info(ctx, filepath.Dir(parent.Path))
		if err != nil {
			return err
		}
	}
	suffix, _ := svnpath.RelpathSkipAncestor(parent.RelativePath, node.path)
	info.RepositoryPath = svnpath.RelpathJoin(parent.RepositoryPath, suffix)
	return nil
}

func (database *Database) recordCommitEdit(ctx context.Context, node *commitNode, base string, edits map[string]*commitNode, directoryRevisions map[string]svn.Revnum) error {
	name, ok := svnpath.RelpathSkipAncestor(base, node.info.RepositoryPath)
	if !ok || name == "" && node.path != "" {
		return svn.ErrUnsupportedFeature
	}
	if other := edits[name]; other != nil {
		return svn.NewError(svn.ErrClientDuplicateCommitURL, fmt.Sprintf("Cannot commit both '%s' and '%s' as they refer to the same URL", other.info.Path, node.info.Path))
	}
	edits[name] = node
	for p := path.Dir(node.path); p != "."; p = path.Dir(p) {
		if _, ok := directoryRevisions[p]; ok {
			break
		}
		dir, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		if key, ok := svnpath.RelpathSkipAncestor(base, dir.RepositoryPath); ok && dir.OperationDepth == 0 {
			directoryRevisions[key] = dir.Revision
		}
	}
	return nil
}

func commitError(info *Info, err error) error {
	if err == nil || info == nil {
		return err
	}
	kind := "File"
	if info.Kind == svn.NodeDir {
		kind = "Directory"
	}
	code, _ := svn.ErrorCode(err)
	switch code { //nolint:exhaustive // The other errors are not reworded.
	case svn.ErrFSNoLockToken, svn.ErrFSBadLockToken, svn.ErrFSLockOwnerMismatch, svn.ErrRANotLocked:
		return svn.Wrap(svn.ErrClientNoLockToken, fmt.Sprintf("%s '%s' is locked in another working copy", kind, info.Path), err)
	case svn.ErrRADAVForbidden, svn.ErrAuthzUnwritable:
		return svn.Wrap(svn.ErrClientForbiddenByServer, fmt.Sprintf("Changing %s '%s' is forbidden by the server", strings.ToLower(kind), info.Path), err)
	case svn.ErrFSNotDirectory, svn.ErrFSNotFound, svn.ErrFSConflict, svn.ErrFSAlreadyExists,
		svn.ErrFSTxnOutOfDate, svn.ErrFSOutOfDate, svn.ErrRADAVPathNotFound, svn.ErrRADAVAlreadyExists,
		svn.ErrRADAVPreconditionFailed, svn.ErrRAOutOfDate:
		return svn.Wrap(svn.ErrWCNotUpToDate, fmt.Sprintf("%s '%s' is out of date", kind, info.Path), err)
	}
	return err
}

// Unchanged locks are released on a successful commit too. Directory
// deletes require all descendant tokens even for a shallow harvest.
func (database *Database) commitLocks(ctx context.Context, base string, targets []string, nodes map[string]*commitNode, options CommitOptions, selected map[string]bool) (map[string]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT n.local_relpath,n.repos_path,l.lock_token,COALESCE(a.changelist,'') FROM NODES_BASE n JOIN LOCK l ON l.repos_id=n.repos_id AND l.repos_relpath=n.repos_path LEFT JOIN ACTUAL_NODE a ON a.wc_id=n.wc_id AND a.local_relpath=n.local_relpath WHERE n.wc_id=?`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query commit locks under", base, err)
	}
	defer func() { _ = rows.Close() }()
	tokens := map[string]string{}
	for rows.Next() {
		var local, repos, token, cl string
		if err := rows.Scan(&local, &repos, &token, &cl); err != nil {
			return nil, sqlTargetError("scan commit lock under", base, err)
		}
		name, ok := svnpath.RelpathSkipAncestor(base, repos)
		if !ok {
			continue
		}
		include, err := database.includeCommitLock(local, cl, targets, nodes, &options, selected)
		if err != nil {
			return nil, err
		}
		if include {
			tokens[name] = token
		}
	}
	return tokens, sqlTargetError("iterate commit locks under", base, rows.Err())
}

func (database *Database) includeCommitLock(local, changelist string, targets []string, nodes map[string]*commitNode, options *CommitOptions, selected map[string]bool) (bool, error) {
	if nodes[local] != nil {
		return true, nil
	}
	for p := path.Dir(local); p != "."; p = path.Dir(p) {
		if n := nodes[p]; n != nil && (n.status.NodeStatus == StatusDeleted || n.status.NodeStatus == StatusReplaced) {
			return true, nil
		}
	}
	if options.KeepLocks || len(selected) != 0 && !selected[changelist] {
		return false, nil
	}
	for _, target := range targets {
		rel, err := database.localRelpath(target)
		if err != nil {
			return false, err
		}
		if withinDepth(rel, local, options.Depth, true) {
			return true, nil
		}
	}
	return false, nil
}

func (node *commitNode) checkBase() error {
	info := node.info
	if info.Checksum == nil {
		return nil
	}
	actual := node.baseMD5
	if info.Checksum.Kind == svn.ChecksumSHA1 {
		actual = node.baseSHA1
	}
	if !info.Checksum.Equal(actual) {
		return svn.Wrap(svn.ErrWCCorruptTextBase, "Working copy text base is corrupt",
			svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("Checksum mismatch for text base of '%s':\n   expected:  %s\n     actual:  %s", info.Path, info.Checksum.Hex(), actual.Hex())))
	}
	return nil
}

func (database *Database) driveCommitNode(ctx context.Context, parent delta.DirEditor, relpath string, nodes map[string]*commitNode, fn notify.Func) (delta.DirEditor, error) {
	node := nodes[relpath]
	status := node.status.NodeStatus
	if status == StatusDeleted {
		node.notify(fn, notify.ActionCommitDeleted)
		revision := node.info.Revision
		if node.info.Copied {
			revision = svn.InvalidRevnum
		}
		return nil, parent.DeleteEntry(ctx, relpath, revision)
	}
	added := status == StatusAdded || status == StatusReplaced
	replace := status == StatusReplaced || node.replaceInherited
	switch {
	case added && replace:
		node.notify(fn, notify.ActionCommitReplaced)
	case added:
		node.notify(fn, notify.ActionCommitAdded)
	default:
		node.notify(fn, notify.ActionCommitModified)
	}
	if replace {
		rev := node.status.Revision
		if node.replaceInherited {
			rev = svn.InvalidRevnum
		}
		if err := parent.DeleteEntry(ctx, relpath, rev); err != nil {
			return nil, err
		}
	}
	copySource := commitCopySource(database, node.info)
	if node.info.Kind == svn.NodeDir {
		return node.commitDirectory(ctx, parent, relpath, added, copySource)
	}
	return nil, node.commitFile(ctx, parent, relpath, added, copySource, fn)
}

func (node *commitNode) commitDirectory(ctx context.Context, parent delta.DirEditor, relpath string, added bool, copySource *delta.CopySource) (delta.DirEditor, error) {
	var directory delta.DirEditor
	var err error
	if added {
		directory, err = parent.AddDirectory(ctx, relpath, copySource)
	} else {
		directory, err = parent.OpenDirectory(ctx, relpath, node.info.Revision)
	}
	if err != nil {
		return directory, err
	}
	return directory, sendPropertyChanges(ctx, directory.ChangeProp, node.info.BaseProperties, node.properties)
}

func (node *commitNode) commitFile(ctx context.Context, parent delta.DirEditor, relpath string, added bool, copySource *delta.CopySource, fn notify.Func) error {
	var file delta.FileEditor
	var err error
	if added {
		file, err = parent.AddFile(ctx, relpath, copySource)
	} else {
		file, err = parent.OpenFile(ctx, relpath, node.info.Revision)
	}
	if err != nil {
		return err
	}
	if err = sendPropertyChanges(ctx, file.ChangeProp, node.info.BaseProperties, node.properties); err != nil {
		return err
	}
	hasBase := !added || copySource != nil
	if node.status.TextStatus != StatusModified && hasBase {
		return file.Close(ctx, nil)
	}
	node.notify(fn, notify.ActionCommitPostfixTxdelta)
	if node.status.TextStatus == StatusModified {
		if err = node.checkBase(); err != nil {
			return err
		}
	}
	err = node.sendTextDelta(ctx, file, hasBase)
	if cause, ok := errors.AsType[*svn.Error](err); ok {
		return svn.Wrap(cause.Code, fmt.Sprintf("While preparing '%s' for commit", node.info.Path), cause)
	}
	return err
}

func (database *Database) harvestCommit(ctx context.Context, targetPath string, options CommitOptions, selected map[string]bool, nodes map[string]*commitNode) error {
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	// Validate the WC state before opening any working text (commit_util.c).
	selectNode := func(s *Status, info *Info) (bool, error) {
		if nodes[s.RelativePath] != nil || len(selected) != 0 && !selected[s.Changelist] {
			return false, nil
		}
		return database.selectCommitNode(ctx, s, info, target, options.IncludeExternals)
	}
	var inlineBudget int64 = inlineCommitBudget
	return database.diff(ctx, targetPath, options.Depth, selectNode, func(ctx context.Context, difference *Difference) error {
		info, err := database.Info(ctx, difference.Path)
		if err != nil {
			return err
		}
		node := &commitNode{db: database, path: difference.RelativePath, info: info, status: difference.Status, baseChecksum: difference.BaseChecksum, properties: difference.WorkingProperties.Clone()}
		if err := node.stageCommitTextWithBudget(difference, &inlineBudget); err != nil {
			return err
		}
		nodes[node.path] = node
		return nil
	})
}

func (database *Database) selectCommitNode(ctx context.Context, s *Status, info *Info, target string, includeExternals bool) (bool, error) {
	if s.FileExternal && s.RelativePath != target {
		if !includeExternals {
			return false, nil
		}
		var eligible bool
		err := database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM EXTERNALS WHERE wc_id=? AND local_relpath=? AND repos_id=? AND def_revision IS NULL AND def_operational_revision IS NULL)`, database.wcID, s.RelativePath, database.repository.ID).Scan(&eligible)
		if err != nil || !eligible {
			return false, sqlTargetError("check commit external", s.RelativePath, err)
		}
	}
	switch {
	case s.Conflicted:
		return false, svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("Aborting commit: '%s' remains in conflict", s.Path))
	case s.NodeStatus == StatusIncomplete:
		return s.PropertyStatus == StatusModified, nil
	case s.NodeStatus == StatusObstructed:
		return false, svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("Node '%s' has unexpectedly changed kind", s.Path))
	case s.NodeStatus == StatusMissing:
		if info.OperationDepth > 0 && info.OperationDepth == relpathDepth(s.RelativePath) {
			return false, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("'%s' is scheduled for addition, but is missing", s.Path))
		}
		return false, nil
	}
	return true, nil
}

func (node *commitNode) stageCommitText(difference *Difference) error {
	var budget int64
	return node.stageCommitTextWithBudget(difference, &budget)
}

func (node *commitNode) stageCommitTextWithBudget(difference *Difference, inlineBudget *int64) error {
	info := node.info
	if info.Kind == svn.NodeFile && info.Schedule == ScheduleNormal && !bytes.Equal(info.BaseProperties[props.EOLStyle], node.properties[props.EOLStyle]) {
		node.status.TextStatus = StatusModified
	}
	if difference.Base != nil {
		if err := node.prepareCommitBase(difference.Base, inlineBudget); err != nil {
			return err
		}
	}
	if difference.Working == nil || info.Schedule == ScheduleDelete || (info.Kind != svn.NodeFile && info.Kind != svn.NodeSymlink) {
		return nil
	}
	needsStage := info.Checksum == nil || node.status.TextStatus == StatusModified || node.status.NodeStatus == StatusAdded || node.status.NodeStatus == StatusReplaced
	err := node.db.stageCanonicalWorking(node, difference.Working, needsStage, inlineBudget)
	if errors.Is(err, svn.ErrIOInconsistentEol) {
		return fmt.Errorf("while preparing '%s' for commit: %w", info.Path, err)
	}
	return err
}

func (node *commitNode) prepareCommitBase(source io.Reader, inlineBudget *int64) error {
	// Keep small pristine bases in memory (up to inlineCommitBudget total) so
	// sendTextDelta avoids reopening and re-reading the pristine file from disk.
	var inlined bool
	var err error
	source, inlined, err = node.tryInlineCommitBase(source, inlineBudget)
	if err != nil {
		return err
	}
	if inlined {
		if node.status.TextStatus != StatusModified {
			return node.checkBase()
		}
		return nil
	}
	md5Hash := md5.New()
	sha1Hash := sha1.New()
	written, err := io.Copy(io.MultiWriter(md5Hash, sha1Hash), source)
	if err != nil {
		return err
	}
	node.baseSize = written
	node.baseMD5 = svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Hash.Sum(nil)}
	node.baseSHA1 = svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Hash.Sum(nil)}
	// Modified files are checked just before sending their text delta.
	if node.status.TextStatus != StatusModified {
		return node.checkBase()
	}
	return nil
}

func (node *commitNode) tryInlineCommitBase(source io.Reader, inlineBudget *int64) (io.Reader, bool, error) {
	if *inlineBudget <= 0 {
		return source, false, nil
	}
	prefix, err := io.ReadAll(io.LimitReader(source, inlineCommitFileLimit+1))
	if err != nil {
		return nil, false, fmt.Errorf("read commit text base: %w", err)
	}
	if len(prefix) > inlineCommitFileLimit || int64(len(prefix)) > *inlineBudget {
		return io.MultiReader(bytes.NewReader(prefix), source), false, nil
	}
	*inlineBudget -= int64(len(prefix))
	node.baseBytes = prefix
	node.baseSize = int64(len(prefix))
	md5Sum := md5.Sum(prefix)
	sha1Sum := sha1.Sum(prefix)
	node.baseMD5 = svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Sum[:]}
	node.baseSHA1 = svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Sum[:]}
	return nil, true, nil
}

func (database *Database) stageCanonicalWorking(node *commitNode, source io.Reader, stageFile bool, inlineBudget *int64) error {
	if stageFile && *inlineBudget > 0 {
		staged, err := database.stageCanonicalInlineOrFile(node, source, inlineBudget)
		if err != nil || staged {
			return err
		}
	}
	return database.stageCanonicalToFile(node, source, stageFile)
}

func (database *Database) stageCanonicalInlineOrFile(node *commitNode, source io.Reader, inlineBudget *int64) (bool, error) {
	var mem bytes.Buffer
	err := writeCanonicalWorking(node.info, source, &mem)
	if err != nil {
		return false, err
	}
	data := mem.Bytes()
	md5Sum := md5.Sum(data)
	sha1Sum := sha1.Sum(data)
	node.workingSize = int64(len(data))
	node.workingMD5 = svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Sum[:]}
	node.workingSHA1 = svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Sum[:]}
	if len(data) <= inlineCommitFileLimit && int64(len(data)) <= *inlineBudget {
		*inlineBudget -= int64(len(data))
		node.workingBytes = data
		node.workingInline = true
		return true, nil
	}
	tempFile, err := os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "commit-")
	if err != nil {
		return false, fmt.Errorf("create staged commit file: %w", err)
	}
	_, writeErr := tempFile.Write(data)
	if closeErr := tempFile.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(tempFile.Name())
		return false, fmt.Errorf("write staged commit file: %w", writeErr)
	}
	node.stagedPath = tempFile.Name()
	return true, nil
}

func (database *Database) stageCanonicalToFile(node *commitNode, source io.Reader, stageFile bool) error {
	dest := io.Discard
	var tempFile *os.File
	if stageFile {
		var err error
		tempFile, err = os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "commit-")
		if err != nil {
			return fmt.Errorf("create staged commit file: %w", err)
		}
		node.stagedPath = tempFile.Name()
		dest = tempFile
	}
	md5Hash := md5.New()
	sha1Hash := sha1.New()
	counted := &countingWriter{w: io.MultiWriter(dest, md5Hash, sha1Hash)}
	err := writeCanonicalWorking(node.info, source, counted)
	if tempFile != nil {
		if closeErr := tempFile.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		if node.stagedPath != "" {
			_ = os.Remove(node.stagedPath)
			node.stagedPath = ""
		}
		return err
	}
	node.workingSize = counted.n
	node.workingMD5 = svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Hash.Sum(nil)}
	node.workingSHA1 = svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Hash.Sum(nil)}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	written, err := c.w.Write(p)
	c.n += int64(written)
	if err != nil {
		return written, fmt.Errorf("write canonical working stream: %w", err)
	}
	return written, nil
}

func writeCanonicalWorking(info *Info, source io.Reader, output io.Writer) error {
	if len(info.WorkingProperties[props.Special]) != 0 {
		if _, err := io.Copy(output, source); err != nil {
			return fmt.Errorf("copy special working text: %w", err)
		}
		return nil
	}
	keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate, Path: info.RepositoryPath,
		Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
	if err := props.DetranslateFile(source, output, string(info.WorkingProperties[props.EOLStyle]), keywords, false); err != nil {
		return fmt.Errorf("detranslate working text: %w", err)
	}
	return nil
}

func canonicalWorking(info *Info, source io.Reader) ([]byte, error) {
	var output bytes.Buffer
	err := writeCanonicalWorking(info, source, &output)
	return output.Bytes(), err
}

func commitPaths(nodes map[string]*commitNode) []string {
	paths := make([]string, 0, len(nodes))
	for relpath, node := range nodes {
		// Unchanged copy descendants need local promotion, not another editor operation.
		if node.info.Copied && node.status.NodeStatus == StatusNormal && node.status.PropertyStatus == StatusNormal && copiedDirectoryAncestor(nodes, relpath) {
			continue
		}
		if relpath != "" && !deletedAncestor(nodes, relpath) {
			paths = append(paths, relpath)
		}
	}
	slices.Sort(paths)
	return paths
}

func deletedAncestor(nodes map[string]*commitNode, relpath string) bool {
	for parent := path.Dir(relpath); parent != "."; parent = path.Dir(parent) {
		if node := nodes[parent]; node != nil && (node.status.NodeStatus == StatusDeleted ||
			node.status.NodeStatus == StatusReplaced && nodes[relpath].status.NodeStatus == StatusDeleted && nodes[relpath].info.OperationDepth <= node.info.OperationDepth) {
			return true
		}
	}
	return false
}

func copiedDirectoryAncestor(nodes map[string]*commitNode, relpath string) bool {
	for parent := path.Dir(relpath); parent != "."; parent = path.Dir(parent) {
		if node := nodes[parent]; node != nil && node.info.Kind == svn.NodeDir && node.info.Copied {
			return true
		}
	}
	return false
}

func commitCopySource(database *Database, info *Info) *delta.CopySource {
	if !info.Copied || !info.CopyFromRevision.IsValid() {
		return nil
	}
	// libsvn_client/commit_util.c: add_committable builds the URL from a decoded relpath.
	return &delta.CopySource{Path: database.repository.Root + "/" + svnpath.URIEncode(info.CopyFromPath), Rev: info.CopyFromRevision}
}

func sendPropertyChanges(ctx context.Context, change func(context.Context, string, []byte) error, base, working svn.Props) error {
	names := make(map[string]bool)
	for name := range base {
		names[name] = true
	}
	for name := range working {
		names[name] = true
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	for _, name := range ordered {
		old, was := base[name]
		value, present := working[name]
		if propertyEqual(old, was, value, present) {
			continue
		}
		// A proplist key can hold nil; a delta editor reserves nil for removal.
		if present && value == nil {
			value = []byte{}
		}
		if err := change(ctx, name, value); err != nil {
			return err
		}
	}
	return nil
}

func (node *commitNode) sendTextDelta(ctx context.Context, file delta.FileEditor, hasBase bool) error {
	var baseChecksum *svn.Checksum
	var baseReader io.Reader = bytes.NewReader(nil)
	var baseCloser io.Closer
	if hasBase {
		checksum := node.baseMD5
		baseChecksum = &checksum
		switch {
		case len(node.baseBytes) > 0:
			baseReader = bytes.NewReader(node.baseBytes)
		case node.baseSize > 0 && node.baseChecksum != nil:
			pristine, err := node.db.OpenPristine(ctx, *node.baseChecksum)
			if err != nil {
				return err
			}
			baseReader = pristine
			baseCloser = pristine
		}
	}
	if baseCloser != nil {
		defer func() { _ = baseCloser.Close() }()
	}
	var workingReader io.Reader = bytes.NewReader(nil)
	switch {
	case node.workingInline:
		workingReader = bytes.NewReader(node.workingBytes)
	case node.stagedPath != "":
		staged, err := os.Open(node.stagedPath)
		if err != nil {
			return fmt.Errorf("open staged commit file for %q: %w", node.path, err)
		}
		defer func() { _ = staged.Close() }()
		workingReader = staged
	}
	handler, err := file.ApplyTextDelta(ctx, baseChecksum)
	if err != nil {
		return err
	}
	if _, err := delta.SendStream(baseReader, workingReader, handler); err != nil {
		return err
	}
	result := node.workingMD5
	return file.Close(ctx, &result)
}

func (database *Database) installPristineBytes(ctx context.Context, contents []byte) (svn.Checksum, error) {
	return database.installPristineReader(ctx, bytes.NewReader(contents))
}

func (database *Database) installPristineReader(ctx context.Context, contents io.Reader) (svn.Checksum, error) {
	f, err := os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "pristine-")
	if err != nil {
		return svn.Checksum{}, fmt.Errorf("create temporary pristine in %q: %w", database.wcRoot, err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	sha1Hash := sha1.New()
	md5Hash := md5.New()
	size, err := io.Copy(io.MultiWriter(f, sha1Hash, md5Hash), contents)
	closeErr := f.Close()
	if err != nil {
		return svn.Checksum{}, fmt.Errorf("write temporary pristine %q: %w", f.Name(), err)
	}
	if closeErr != nil {
		return svn.Checksum{}, fmt.Errorf("close temporary pristine %q: %w", f.Name(), closeErr)
	}
	sum := svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Hash.Sum(nil)}
	md5Sum := svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Hash.Sum(nil)}
	return sum, database.installPristine(ctx, f.Name(), sum, md5Sum, size)
}

func (database *Database) installPristineBytesOn(ctx context.Context, exec sqlExecer, contents []byte) (svn.Checksum, error) {
	f, err := os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "pristine-")
	if err != nil {
		return svn.Checksum{}, fmt.Errorf("create temporary pristine file: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	size, err := f.Write(contents)
	closeErr := f.Close()
	if err != nil {
		return svn.Checksum{}, fmt.Errorf("write temporary pristine file: %w", err)
	}
	if closeErr != nil {
		return svn.Checksum{}, fmt.Errorf("close temporary pristine file: %w", closeErr)
	}
	sum := svn.Sum(svn.ChecksumSHA1, contents)
	md5Sum := svn.Sum(svn.ChecksumMD5, contents)
	return sum, database.installPristineOn(ctx, exec, f.Name(), sum, md5Sum, int64(size), true)
}

// Collapse only harvested layers into BASE, as in libsvn_wc/wc_db.c global_commit.
func (database *Database) finalizeCommittedMetadata(ctx context.Context, nodes map[string]*commitNode, repositoryBase string, lockTokens map[string]string, committed *ra.CommitInfo, options CommitOptions) error {
	transaction, finishTx, err := database.beginTx(ctx)
	if err != nil {
		return sqlError("begin committed metadata update", err)
	}
	defer finishTx()
	// Install pristine rows inside the commit metadata transaction so multi-file
	// commits avoid N separate autocommitted SQLite journal fsyncs.
	checksums, err := database.installCommittedPristines(ctx, transaction, nodes)
	if err != nil {
		return err
	}
	var committedDate int64
	if !committed.Date.IsZero() {
		committedDate = committed.Date.UnixMicro()
	}
	for _, node := range nodes {
		if node.status.NodeStatus == StatusDeleted {
			err = database.finalizeDeletion(ctx, transaction, node, nodes, committed.Revision)
		} else {
			err = database.promoteCommittedNode(ctx, transaction, node, checksums, committed, committedDate)
		}
		if err != nil {
			return err
		}
		if err = database.clearCommittedChanges(ctx, transaction, node, options.KeepChangelists); err != nil {
			return err
		}
	}
	if err = database.promoteInheritedChildren(ctx, transaction, nodes, committed.Revision, options.Depth); err != nil {
		return err
	}
	if err = database.clearCommittedLocks(ctx, transaction, nodes, repositoryBase, lockTokens, options.KeepLocks); err != nil {
		return err
	}
	return sqlError("commit metadata update", transaction.Commit())
}

func (database *Database) installPristineInlineOn(ctx context.Context, exec sqlExecer, data []byte, sha1Value, md5Value svn.Checksum) error {
	// Always stage the pristine file on disk even when !StorePristine()
	// (format 32): work-queue file-install reads it before CloseEdit's
	// syncPristines evicts unneeded optional text bases.
	if err := database.writePristineFileInline(sha1Value, data); err != nil {
		return err
	}
	return database.recordPristineRowOn(ctx, exec, sha1Value, md5Value, int64(len(data)))
}

func (database *Database) writePristineFileInline(sha1Value svn.Checksum, data []byte) error {
	destination := database.pristinePath(sha1Value)
	// Try creating directly first so existing shard directories avoid a
	// redundant os.Stat + os.MkdirAll on every checked-out or committed file.
	dst, openErr := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, pristineFileMode) //nolint:gosec // pristine files are read-only
	if errors.Is(openErr, os.ErrExist) {
		return nil
	}
	if errors.Is(openErr, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(destination), workingDirectoryMode); mkErr != nil {
			return fmt.Errorf("create pristine shard directory: %w", mkErr)
		}
		dst, openErr = os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, pristineFileMode) //nolint:gosec // pristine files are read-only
		if errors.Is(openErr, os.ErrExist) {
			return nil
		}
	}
	if openErr != nil {
		return fmt.Errorf("create pristine file: %w", openErr)
	}
	_, writeErr := dst.Write(data)
	if closeErr := dst.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("write pristine file: %w", writeErr)
	}
	return nil
}

func (database *Database) recordPristineRowOn(ctx context.Context, exec sqlExecer, sha1Value, md5Value svn.Checksum, size int64) error {
	if exec == database.sql {
		stmt, err := database.prepare(ctx, stmtInsertPristine) //nolint:sqlclosecheck // statement cached in Database.statements
		if err != nil {
			return err
		}
		_, err = stmt.ExecContext(ctx, sha1Value.Serialize(), size, md5Value.Serialize())
		return sqlError("record pristine", err)
	}
	_, err := exec.ExecContext(ctx, string(stmtInsertPristine), sha1Value.Serialize(), size, md5Value.Serialize())
	return sqlError("record pristine", err)
}

func collectInlineCommitNodes(nodes map[string]*commitNode) []*commitNode {
	inlineNodes := make([]*commitNode, 0, len(nodes))
	for _, node := range nodes {
		if !needsCommittedPristine(node) {
			continue
		}
		if (node.info.Checksum == nil || node.status.TextStatus == StatusModified) && node.workingInline {
			inlineNodes = append(inlineNodes, node)
		}
	}
	return inlineNodes
}

func needsCommittedPristine(node *commitNode) bool {
	return (node.info.Kind == svn.NodeFile || node.info.Kind == svn.NodeSymlink) && node.status.NodeStatus != StatusDeleted
}

func (database *Database) installCommittedPristines(ctx context.Context, exec sqlExecer, nodes map[string]*commitNode) (map[string]svn.Checksum, error) {
	if err := database.writeInlinePristinesParallel(ctx, collectInlineCommitNodes(nodes)); err != nil {
		return nil, err
	}
	checksums := make(map[string]svn.Checksum, len(nodes))
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !needsCommittedPristine(node) {
			continue
		}
		if err := database.recordCommittedPristine(ctx, exec, node, checksums); err != nil {
			return nil, err
		}
	}
	return checksums, nil
}

func (database *Database) recordCommittedPristine(ctx context.Context, exec sqlExecer, node *commitNode, checksums map[string]svn.Checksum) error {
	switch {
	case node.info.Checksum != nil && node.status.TextStatus != StatusModified:
		// A property-only commit sends no text, even if translation rules changed.
		checksums[node.path] = *node.info.Checksum
	case node.workingInline:
		if err := database.recordPristineRowOn(ctx, exec, node.workingSHA1, node.workingMD5, int64(len(node.workingBytes))); err != nil {
			return err
		}
		checksums[node.info.RelativePath] = node.workingSHA1
	case node.stagedPath != "":
		if err := database.installPristineOn(ctx, exec, node.stagedPath, node.workingSHA1, node.workingMD5, node.workingSize, true); err != nil {
			return err
		}
		checksums[node.info.RelativePath] = node.workingSHA1
	default:
		sum, err := database.installPristineBytesOn(ctx, exec, nil)
		if err != nil {
			return err
		}
		checksums[node.info.RelativePath] = sum
	}
	return nil
}

func (database *Database) writeInlinePristinesParallel(ctx context.Context, nodes []*commitNode) error {
	errs := make([]error, len(nodes))
	runParallel(ctx, len(nodes), func(idx int) {
		errs[idx] = database.writePristineFileInline(nodes[idx].workingSHA1, nodes[idx].workingBytes)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) finalizeDeletion(ctx context.Context, transaction *sql.Tx, node *commitNode, nodes map[string]*commitNode, revision svn.Revnum) error {
	relpath := node.path
	pattern := descendantPattern(relpath)
	if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, database.wcID, relpath, pattern); err != nil {
		return sqlTargetError("delete committed subtree", relpath, err)
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND (def_local_relpath=? OR def_local_relpath LIKE ? ESCAPE '#')`, database.wcID, relpath, pattern); err != nil {
		return sqlTargetError("delete committed externals under", relpath, err)
	}
	if deletedAncestor(nodes, relpath) || copiedDirectoryAncestor(nodes, relpath) {
		return nil
	}
	// The parent still describes its old revision. Report the missing child on update.
	_, err := transaction.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind)
		VALUES (?, ?, 0, ?, ?, ?, ?, 'not-present', ?)`,
		database.wcID, relpath, svnpath.RelpathDirname(relpath), database.repository.ID, node.info.RepositoryPath, revision, node.info.Kind.String())
	return sqlTargetError("record committed deletion of", relpath, err)
}

func (database *Database) clearLowerLayers(ctx context.Context, transaction *sql.Tx, node *commitNode, revision svn.Revnum) error {
	relpath, info := node.path, node.info
	if info.Kind == svn.NodeFile && node.status.NodeStatus == StatusReplaced {
		if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#'`, database.wcID, descendantPattern(relpath)); err != nil {
			return sqlTargetError("remove replaced descendants of", relpath, err)
		}
	}
	if info.OperationDepth <= 0 {
		return nil
	}
	if info.Copied && info.Kind == svn.NodeDir {
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0,repos_id=?,repos_path=? || substr(local_relpath,length(?)+1),revision=?,presence='not-present'
 WHERE wc_id=? AND op_depth=? AND presence='incomplete' AND kind='unknown' AND local_relpath LIKE ? ESCAPE '#'`, database.repository.ID, info.RepositoryPath, relpath, revision, database.wcID, info.OperationDepth, descendantPattern(relpath)); err != nil {
			return sqlTargetError("promote incomplete copies under", relpath, err)
		}
	}
	_, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth<?`, database.wcID, relpath, info.OperationDepth)
	return sqlTargetError("remove lower layers of", relpath, err)
}

func (database *Database) promoteCommittedNode(ctx context.Context, transaction *sql.Tx, node *commitNode, checksums map[string]svn.Checksum, committed *ra.CommitInfo, committedDate int64) error {
	if err := database.clearLowerLayers(ctx, transaction, node, committed.Revision); err != nil {
		return err
	}
	relpath, info := node.path, node.info
	var checksum any
	if sum, ok := checksums[relpath]; ok {
		checksum = sum.Serialize()
		work, err := WorkItem(workFileCommit, relpath).MarshalBinary()
		if err != nil {
			return err
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES (?)`, work); err != nil {
			return sqlTargetError("queue committed file", relpath, err)
		}
	}
	changedRev, date, author := committed.Revision, committedDate, committed.Author
	if node.inherited() {
		changedRev, author, date = info.ChangedRevision, info.ChangedAuthor, 0
		if !info.ChangedDate.IsZero() {
			date = info.ChangedDate.UnixMicro()
		}
	}
	_, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0, repos_id=?, repos_path=?, revision=?, presence=CASE WHEN presence='incomplete' THEN presence ELSE 'normal' END,
		moved_here=NULL, moved_to=NULL, file_external=NULLIF(file_external, 0), properties=?, checksum=?, translated_size=NULL, last_mod_time=NULL,
		changed_revision=?, changed_date=NULLIF(?, 0), changed_author=NULLIF(?, '')
		WHERE wc_id=? AND local_relpath=? AND op_depth=?`,
		database.repository.ID, info.RepositoryPath, committed.Revision, propertyBytes(node.properties), checksum, changedRev, date, author,
		database.wcID, relpath, info.OperationDepth)
	return sqlTargetError("promote committed node", relpath, err)
}

func (database *Database) clearCommittedChanges(ctx context.Context, transaction *sql.Tx, node *commitNode, keepChangelists bool) error {
	relpath := node.path
	var err error
	switch {
	case node.status.NodeStatus == StatusDeleted:
		_, err = transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, database.wcID, relpath, descendantPattern(relpath))
	case (keepChangelists || node.inherited()) && node.info.Changelist != "":
		_, err = transaction.ExecContext(ctx, `UPDATE ACTUAL_NODE SET properties=NULL, conflict_data=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
	default:
		_, err = transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
	}
	return sqlTargetError("clear committed changes for", relpath, err)
}

func (database *Database) promoteInheritedChildren(ctx context.Context, transaction *sql.Tx, nodes map[string]*commitNode, revision svn.Revnum, depth svn.Depth) error {
	// A shallow commit still copies the entire directory in the repository.
	// Promote only the inherited layer, preserving local edits and nested operations.
	for _, node := range nodes {
		if node.status.NodeStatus != StatusAdded || !node.info.Copied || node.info.Kind != svn.NodeDir {
			continue
		}
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0,revision=?,
repos_path=? || substr(local_relpath,length(?)+1),moved_here=NULL,translated_size=NULL,last_mod_time=NULL
WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND op_depth=? AND (presence='excluded' OR (? AND presence='normal'))
AND NOT EXISTS (SELECT 1 FROM NODES_BASE b WHERE b.wc_id=NODES.wc_id AND b.local_relpath=NODES.local_relpath)`,
			revision, node.info.RepositoryPath, node.path, database.wcID, descendantPattern(node.path), node.info.OperationDepth, depth != svn.DepthInfinity); err != nil {
			return sqlTargetError("promote inherited children of", node.path, err)
		}
	}
	return nil
}

func (database *Database) clearCommittedLocks(ctx context.Context, transaction *sql.Tx, nodes map[string]*commitNode, repositoryBase string, lockTokens map[string]string, keepLocks bool) error {
	for name := range lockTokens {
		if node := nodes[name]; keepLocks && (node == nil || node.status.NodeStatus != StatusDeleted && node.status.NodeStatus != StatusReplaced) {
			continue
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM LOCK WHERE repos_id=? AND repos_relpath=?`, database.repository.ID, svnpath.RelpathJoin(repositoryBase, name)); err != nil {
			return sqlTargetError("remove committed lock for", name, err)
		}
	}
	return nil
}
