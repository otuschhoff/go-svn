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
	"sort"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// CommitOptions selects changes to commit and controls revision properties and notifications.
type CommitOptions struct {
	RevisionProperties svn.Props
	LogMessage         func() (string, error) // Called after harvesting, only for non-empty commits.
	Depth              svn.Depth
	Changelists        []string
	KeepChangelists    bool
	KeepLocks          bool
	IncludeExternals   bool
	Notify             notify.Func
}

type commitNode struct {
	db               *Database
	path             string
	info             *Info
	status           *Status
	baseChecksum     *svn.Checksum
	baseMD5          svn.Checksum
	baseSHA1         svn.Checksum
	baseSize         int64
	stagedPath       string
	workingMD5       svn.Checksum
	workingSHA1      svn.Checksum
	workingSize      int64
	properties       svn.Props
	replaceInherited bool
}

func (node *commitNode) notify(fn notify.Func, action notify.Action) {
	if fn != nil {
		fn(notify.Notify{Action: action, Path: node.info.Path, Kind: node.info.Kind, Copied: node.info.Copied, Revision: svn.InvalidRevnum, MimeType: string(node.properties[props.MIMEType])})
	}
}

// Commit sends local changes under one target. The caller must hold the working copy lock.
func (database *Database) Commit(ctx context.Context, session ra.Session, targetPath string, options CommitOptions) (*ra.CommitInfo, error) {
	return database.CommitTargets(ctx, session, []string{targetPath}, options)
}

// A group uses local paths in one working copy; the plan combines all groups by editor path.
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
	if !database.writable {
		return nil, svn.ErrWCNotLocked
	}
	if len(targets) == 0 {
		return nil, svn.ErrIncorrectParams
	}
	if session == nil {
		return nil, fmt.Errorf("%w: nil RA session", svn.ErrIncorrectParams)
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	baseInfo, err := database.Info(ctx, database.wcRoot)
	if err != nil {
		return nil, err
	}
	if len(targets) == 1 {
		group := &commitGroup{db: database, paths: []string{targets[0]}}
		return database.commitGroups(ctx, session, baseInfo, targets[0], []*commitGroup{group}, options)
	}
	return database.commitMultiple(ctx, session, baseInfo, targets, options)
}

func (database *Database) commitMultiple(ctx context.Context, session ra.Session, base *Info, targets []string, options CommitOptions) (_ *ra.CommitInfo, resultErr error) {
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
		db, err := Open(ctx, root, Options{Writable: true, Callbacks: database.callbacks})
		if err != nil {
			return nil, err
		}
		defer func() { _ = db.Close() }()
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
	return database.commitGroups(ctx, session, base, database.wcRoot, groups, options)
}

func (database *Database) lockCommitRoot(ctx context.Context, db *Database, root, baseURL string) (*WCLock, error) {
	info, err := db.Info(ctx, root)
	if err != nil {
		return nil, err
	}
	if !svnpath.URIIsAncestor(baseURL, info.URL) || db.RepositoryRoot() != database.RepositoryRoot() || db.RepositoryUUID() != database.RepositoryUUID() {
		return nil, errctx.Wrap("check commit roots", svn.NewError(svn.ErrWCNotWorkingCopy, "Are all targets part of the same working copy?"))
	}
	return db.AcquireLock(ctx, root, -1)
}

func (database *Database) commitGroups(ctx context.Context, session ra.Session, baseInfo *Info, targetPath string, groups []*commitGroup, options CommitOptions) (*ra.CommitInfo, error) {
	selected := make(map[string]bool)
	for _, cl := range options.Changelists {
		selected[cl] = true
	}
	plan := &commitPlan{
		base:               baseInfo,
		edits:              make(map[string]*commitNode),
		directoryRevisions: map[string]svn.Revnum{"": baseInfo.Revision},
		lockTokens:         make(map[string]string),
	}
	defer removeStagedFiles(groups)
	for _, g := range groups {
		if err := g.harvest(ctx, session, plan, options, selected); err != nil {
			return nil, err
		}
	}
	if len(plan.edits) == 0 {
		return nil, fmt.Errorf("%w: no changes to commit", svn.ErrClientNoVersionedParent)
	}
	if err := options.setLogMessage(); err != nil {
		return nil, err
	}
	committed, err := database.sendCommit(ctx, session, plan, targetPath, options)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if err := g.finalizeCommittedMetadata(ctx, baseInfo.RepositoryPath, committed, options); err != nil {
			return committed, err
		}
		if err := g.db.RunWorkQueue(ctx); err != nil {
			return committed, err
		}
	}
	return committed, nil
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

func removeStagedFiles(groups []*commitGroup) {
	for _, g := range groups {
		for _, node := range g.nodes {
			if node.stagedPath != "" {
				_ = os.Remove(node.stagedPath)
			}
		}
	}
}

func (g *commitGroup) harvest(ctx context.Context, session ra.Session, plan *commitPlan, options CommitOptions, selected map[string]bool) error {
	g.nodes = make(map[string]*commitNode)
	for _, target := range g.paths {
		_, err := g.db.InfoIncludingConflicts(ctx, target)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return errctx.Wrap("validate commit target", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not under version control", target)))
		}
		if err != nil {
			return err
		}
		if err := g.harvestCommit(ctx, target, options, selected); err != nil {
			return err
		}
	}
	if err := g.collectEdits(ctx, session, plan); err != nil {
		return err
	}
	tokens, err := g.commitLocks(ctx, plan.base.RepositoryPath, options, selected)
	if err != nil {
		return err
	}
	g.locks = tokens
	maps.Copy(plan.lockTokens, tokens)
	return nil
}

func (database *Database) sendCommit(ctx context.Context, session ra.Session, plan *commitPlan, targetPath string, options CommitOptions) (*ra.CommitInfo, error) {
	var committed *ra.CommitInfo
	editor, err := session.GetCommitEditor(ctx, options.RevisionProperties, plan.lockTokens, options.KeepLocks, func(info *ra.CommitInfo) error {
		result := *info
		committed = &result
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("get commit editor", err)
	}
	root, err := editor.OpenRoot(ctx, plan.base.Revision)
	if err != nil {
		return nil, errctx.Wrap("open commit root", err)
	}
	if err = database.driveCommit(ctx, root, plan, options.Notify); err != nil {
		_ = editor.AbortEdit(ctx)
	} else {
		if options.Notify != nil {
			options.Notify(notify.Notify{Action: notify.ActionCommitFinalizing, Path: targetPath})
		}
		err = errctx.Wrap("close commit edit", editor.CloseEdit(ctx))
	}
	if err != nil {
		if len(plan.edits) == 1 {
			for _, n := range plan.edits {
				return nil, commitError(n.info, err)
			}
		}
		return nil, err
	}
	if committed == nil {
		return nil, fmt.Errorf("commit completed without revision information")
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
		node := plan.edits[name]
		dir, err := database.driveCommitNode(ctx, parent, name, node, fn)
		return dir, commitError(node.info, err)
	})
	if err != nil {
		return errctx.Wrap("drive commit paths", err)
	}
	return errctx.Wrap("close commit root", root.Close(ctx))
}

func (g *commitGroup) collectEdits(ctx context.Context, session ra.Session, plan *commitPlan) error {
	youngest := svn.InvalidRevnum
	locals := make([]string, 0, len(g.nodes))
	for local := range g.nodes {
		locals = append(locals, local)
	}
	sort.Strings(locals)
	for _, local := range locals {
		node := g.nodes[local]
		if err := g.checkCommitMoves(ctx, session, node.info, plan.base.Revision, &youngest); err != nil {
			return err
		}
		skip, err := g.checkInheritedChild(ctx, session, node, plan.base.RepositoryPath)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if err := g.resolveCommitPath(ctx, node); err != nil {
			return err
		}
		if err := g.recordEdit(ctx, plan, node); err != nil {
			return err
		}
	}
	return nil
}

func (g *commitGroup) checkCommitMoves(ctx context.Context, session ra.Session, info *Info, anchor svn.Revnum, youngest *svn.Revnum) error {
	for _, move := range []struct{ direction, partner string }{{"from", info.MovedFrom}, {"to", info.MovedTo}} {
		if move.partner == "" {
			continue
		}
		other, err := g.db.localRelpath(move.partner)
		if err != nil {
			return err
		}
		if g.nodes[other] == nil {
			return errctx.Wrap("check commit move", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Cannot commit '%s' because it was moved %s '%s' which is not part of the commit; both sides of the move must be committed together", info.Path, move.direction, move.partner)))
		}
		if move.direction == "from" {
			if err := promoteMoveSource(ctx, session, info, g.nodes[other], anchor, youngest); err != nil {
				return err
			}
		}
	}
	return nil
}

// commit.c:951. The matching delete checks the original revision for us.
func promoteMoveSource(ctx context.Context, session ra.Session, info *Info, source *commitNode, anchor svn.Revnum, youngest *svn.Revnum) error {
	original := source.info
	if original.Schedule != ScheduleDelete || original.OperationDepth != relpathDepth(source.path) || original.RepositoryPath != info.CopyFromPath || original.Revision != info.CopyFromRevision || original.Copied {
		return nil
	}
	if !youngest.IsValid() {
		revision, err := session.LatestRevision(ctx)
		if err != nil {
			return errctx.Wrap("get youngest revision for move", err)
		}
		*youngest = revision
	}
	// Don't promote a mixed-revision subtree below a newer anchor.
	if original.Kind != svn.NodeDir || anchor <= original.Revision {
		info.CopyFromRevision = max(info.CopyFromRevision, *youngest)
	}
	return nil
}

// A separate operation under a copied parent may replace an inherited child.
func (g *commitGroup) checkInheritedChild(ctx context.Context, session ra.Session, node *commitNode, base string) (bool, error) {
	parent := g.nodes[svnpath.RelpathDirname(node.path)]
	if parent == nil || !parent.info.Copied || (node.status.NodeStatus != StatusAdded && node.info.Presence != PresenceNotPresent) {
		return false, nil
	}
	original := svnpath.RelpathJoin(parent.info.CopyFromPath, path.Base(node.path))
	rel, ok := svnpath.RelpathSkipAncestor(base, original)
	if !ok {
		return false, nil
	}
	kind, err := session.CheckPath(ctx, rel, parent.info.CopyFromRevision)
	if err != nil {
		return false, errctx.Wrap("check inherited commit path", err)
	}
	// Keep it for local cleanup, but there is no inherited path to delete.
	if node.info.Presence == PresenceNotPresent && kind == svn.NodeNone {
		return true, nil
	}
	node.replaceInherited = kind != svn.NodeNone
	return false, nil
}

func (g *commitGroup) resolveCommitPath(ctx context.Context, node *commitNode) error {
	info := node.info
	if info.OperationDepth <= 0 || (info.Schedule == ScheduleDelete && info.RepositoryPath != "" && !info.Copied) {
		return nil
	}
	var err error
	parent := info
	for parent.OperationDepth > 0 {
		if parent != info && parent.OperationDepth == relpathDepth(parent.RelativePath) && g.nodes[parent.RelativePath] == nil {
			return errctx.Wrap("check commit parent", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not known to exist in the repository and is not part of the commit, yet its child '%s' is part of the commit", parent.Path, info.Path)))
		}
		parent, err = g.db.Info(ctx, filepath.Dir(parent.Path))
		if err != nil {
			return err
		}
	}
	suffix, _ := svnpath.RelpathSkipAncestor(parent.RelativePath, node.path)
	info.RepositoryPath = svnpath.RelpathJoin(parent.RepositoryPath, suffix)
	return nil
}

func (g *commitGroup) recordEdit(ctx context.Context, plan *commitPlan, node *commitNode) error {
	info, local := node.info, node.path
	name, ok := svnpath.RelpathSkipAncestor(plan.base.RepositoryPath, info.RepositoryPath)
	if !ok || name == "" && local != "" {
		return svn.ErrUnsupportedFeature
	}
	if other := plan.edits[name]; other != nil {
		return errctx.Wrap("check commit URL", svn.NewError(svn.ErrClientDuplicateCommitURL, fmt.Sprintf("Cannot commit both '%s' and '%s' as they refer to the same URL", other.info.Path, info.Path)))
	}
	plan.edits[name] = node
	for p := path.Dir(local); p != "."; p = path.Dir(p) {
		if _, ok := plan.directoryRevisions[p]; ok {
			break
		}
		dir, err := g.db.Info(ctx, filepath.Join(g.db.wcRoot, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		if key, ok := svnpath.RelpathSkipAncestor(plan.base.RepositoryPath, dir.RepositoryPath); ok && dir.OperationDepth == 0 {
			plan.directoryRevisions[key] = dir.Revision
		}
	}
	return nil
}

func commitError(info *Info, err error) error {
	if err == nil {
		return nil
	}
	switch code, _ := svn.ErrorCode(err); code { //nolint:exhaustive // Only lock and out-of-date errors need client-side translation.
	case svn.ErrFSNoLockToken:
		if info.Lock == nil && info.Kind == svn.NodeFile {
			return svn.Wrap(svn.ErrClientNoLockToken, fmt.Sprintf("File '%s' is locked in another working copy", info.Path), err)
		}
		fallthrough
	case svn.ErrFSBadLockToken, svn.ErrFSLockOwnerMismatch, svn.ErrRANotLocked:
		var cause *svn.Error
		if errors.As(err, &cause) {
			return cause
		}
	case svn.ErrFSNotDirectory, svn.ErrFSNotFound, svn.ErrFSConflict, svn.ErrFSAlreadyExists, svn.ErrFSTxnOutOfDate, svn.ErrFSOutOfDate, svn.ErrRADAVPathNotFound, svn.ErrRADAVAlreadyExists, svn.ErrRADAVPreconditionFailed, svn.ErrRAOutOfDate:
		kind := "File"
		if info.Kind == svn.NodeDir {
			kind = "Directory"
		}
		return svn.Wrap(svn.ErrWCNotUpToDate, fmt.Sprintf("%s '%s' is out of date", kind, info.Path), err)
	}
	return err
}

// Unchanged locks are released on a successful commit too. Directory
// deletes require all descendant tokens even for a shallow harvest.
func (g *commitGroup) commitLocks(ctx context.Context, base string, options CommitOptions, selected map[string]bool) (map[string]string, error) {
	rows, err := g.db.sql.QueryContext(ctx, `SELECT n.local_relpath,n.repos_path,l.lock_token,COALESCE(a.changelist,'') FROM NODES_BASE n JOIN LOCK l ON l.repos_id=n.repos_id AND l.repos_relpath=n.repos_path LEFT JOIN ACTUAL_NODE a ON a.wc_id=n.wc_id AND a.local_relpath=n.local_relpath WHERE n.wc_id=?`, g.db.wcID)
	if err != nil {
		return nil, errctx.Wrap("query commit locks", err)
	}
	defer func() { _ = rows.Close() }()
	tokens := map[string]string{}
	for rows.Next() {
		var local, repos, token, cl string
		if err := rows.Scan(&local, &repos, &token, &cl); err != nil {
			return nil, errctx.Wrap("scan commit lock", err)
		}
		name, ok := svnpath.RelpathSkipAncestor(base, repos)
		if !ok {
			continue
		}
		include, err := g.includeCommitLock(local, cl, &options, selected)
		if err != nil {
			return nil, err
		}
		if include {
			tokens[name] = token
		}
	}
	return tokens, errctx.Wrap("read commit locks", rows.Err())
}

func (g *commitGroup) includeCommitLock(local, cl string, options *CommitOptions, selected map[string]bool) (bool, error) {
	if g.nodes[local] != nil {
		return true, nil
	}
	for p := path.Dir(local); p != "."; p = path.Dir(p) {
		if n := g.nodes[p]; n != nil && (n.status.NodeStatus == StatusDeleted || n.status.NodeStatus == StatusReplaced) {
			return true, nil
		}
	}
	if options.KeepLocks || (len(selected) != 0 && !selected[cl]) {
		return false, nil
	}
	for _, target := range g.paths {
		rel, err := g.db.localRelpath(target)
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

func (database *Database) driveCommitNode(ctx context.Context, parent delta.DirEditor, relpath string, node *commitNode, fn notify.Func) (delta.DirEditor, error) {
	if node.status.NodeStatus == StatusDeleted {
		node.notify(fn, notify.ActionCommitDeleted)
		revision := node.info.Revision
		if node.info.Copied {
			revision = svn.InvalidRevnum
		}
		return nil, errctx.Wrap("delete commit entry", parent.DeleteEntry(ctx, relpath, revision))
	}
	added := node.status.NodeStatus == StatusAdded || node.status.NodeStatus == StatusReplaced
	switch {
	case added && (node.status.NodeStatus == StatusReplaced || node.replaceInherited):
		node.notify(fn, notify.ActionCommitReplaced)
	case added:
		node.notify(fn, notify.ActionCommitAdded)
	default:
		node.notify(fn, notify.ActionCommitModified)
	}
	if node.status.NodeStatus == StatusReplaced || node.replaceInherited {
		rev := node.status.Revision
		if node.replaceInherited {
			rev = svn.InvalidRevnum
		}
		if err := parent.DeleteEntry(ctx, relpath, rev); err != nil {
			return nil, errctx.Wrap("delete replaced entry", err)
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
		return directory, errctx.Wrap("open commit directory", err)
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
		return errctx.Wrap("open commit file", err)
	}
	if err := sendPropertyChanges(ctx, file.ChangeProp, node.info.BaseProperties, node.properties); err != nil {
		return err
	}
	hasBase := !added || copySource != nil
	if node.status.TextStatus != StatusModified && hasBase {
		return errctx.Wrap("close unchanged commit file", file.Close(ctx, nil))
	}
	node.notify(fn, notify.ActionCommitPostfixTxdelta)
	if node.status.TextStatus == StatusModified {
		if err := node.checkBase(); err != nil {
			return err
		}
	}
	return node.sendTextDelta(ctx, file, hasBase)
}

func (g *commitGroup) harvestCommit(ctx context.Context, targetPath string, options CommitOptions, selected map[string]bool) error {
	target, err := g.db.localRelpath(targetPath)
	if err != nil {
		return err
	}
	// Validate the WC state before opening any working text (commit_util.c).
	selectNode := func(s *Status, info *Info) (bool, error) {
		if g.nodes[s.RelativePath] != nil || len(selected) != 0 && !selected[s.Changelist] {
			return false, nil
		}
		if s.FileExternal && s.RelativePath != target {
			if !options.IncludeExternals {
				return false, nil
			}
			var eligible bool
			err := g.db.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM EXTERNALS WHERE wc_id=? AND local_relpath=? AND repos_id=? AND def_revision IS NULL AND def_operational_revision IS NULL)`, g.db.wcID, s.RelativePath, g.db.repository.ID).Scan(&eligible)
			if err != nil || !eligible {
				return false, errctx.Wrap("check commit external", err)
			}
		}
		return validateCommitNode(s, info)
	}
	return g.db.diff(ctx, targetPath, options.Depth, selectNode, g.stageCommitNode)
}

func validateCommitNode(s *Status, info *Info) (bool, error) {
	if s.Conflicted {
		return false, errctx.Wrap("validate commit node", svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("Aborting commit: '%s' remains in conflict", s.Path)))
	}
	if s.NodeStatus == StatusIncomplete {
		return s.PropertyStatus == StatusModified, nil
	}
	if s.NodeStatus == StatusObstructed {
		return false, errctx.Wrap("validate commit node", svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("Node '%s' has unexpectedly changed kind", s.Path)))
	}
	if s.NodeStatus == StatusMissing {
		if info.OperationDepth > 0 && info.OperationDepth == relpathDepth(s.RelativePath) {
			return false, errctx.Wrap("validate commit node", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("'%s' is scheduled for addition, but is missing", s.Path)))
		}
		return false, nil
	}
	return true, nil
}

func (g *commitGroup) stageCommitNode(ctx context.Context, difference *Difference) error {
	relpath := difference.RelativePath
	info, err := g.db.Info(ctx, difference.Path)
	if err != nil {
		return err
	}
	node := &commitNode{db: g.db, path: relpath, info: info, status: difference.Status, baseChecksum: difference.BaseChecksum, properties: difference.WorkingProperties.Clone()}
	if info.Kind == svn.NodeFile && info.Schedule == ScheduleNormal && !bytes.Equal(info.BaseProperties[props.EOLStyle], node.properties[props.EOLStyle]) {
		node.status.TextStatus = StatusModified
	}
	if difference.Base != nil {
		if err := node.prepareBase(difference.Base); err != nil {
			return err
		}
	}
	if difference.Working != nil && info.Schedule != ScheduleDelete && (info.Kind == svn.NodeFile || info.Kind == svn.NodeSymlink) {
		if err := node.stageWorking(difference.Working); err != nil {
			return err
		}
	}
	g.nodes[relpath] = node
	return nil
}

func (node *commitNode) stageWorking(working io.Reader) error {
	needsStage := node.info.Checksum == nil || node.status.TextStatus == StatusModified || node.status.NodeStatus == StatusAdded || node.status.NodeStatus == StatusReplaced
	err := node.db.stageCanonicalWorking(node, working, needsStage)
	if errors.Is(err, svn.ErrIOInconsistentEol) {
		return fmt.Errorf("while preparing '%s' for commit: %w", node.info.Path, err)
	}
	if err != nil && node.stagedPath != "" {
		_ = os.Remove(node.stagedPath)
		node.stagedPath = ""
	}
	return err
}

func (node *commitNode) prepareBase(source io.Reader) error {
	md5Hash := md5.New()
	sha1Hash := sha1.New()
	written, err := io.Copy(io.MultiWriter(md5Hash, sha1Hash), source)
	if err != nil {
		return fmt.Errorf("hash base text: %w", err)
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

func (database *Database) stageCanonicalWorking(node *commitNode, source io.Reader, stageFile bool) error {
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
	sort.Strings(paths)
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
	sort.Strings(ordered)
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
		if node.baseSize > 0 && node.baseChecksum != nil {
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
	if node.stagedPath != "" {
		staged, err := os.Open(node.stagedPath)
		if err != nil {
			return errctx.Wrap("open staged commit text", err)
		}
		defer func() { _ = staged.Close() }()
		workingReader = staged
	}
	handler, err := file.ApplyTextDelta(ctx, baseChecksum)
	if err != nil {
		return errctx.Wrap("apply commit text delta", err)
	}
	if _, err := delta.SendStream(baseReader, workingReader, handler); err != nil {
		return fmt.Errorf("send commit text delta: %w", err)
	}
	result := node.workingMD5
	return errctx.Wrap("close commit file", file.Close(ctx, &result))
}

func (database *Database) installPristineBytes(ctx context.Context, contents []byte) (svn.Checksum, error) {
	f, err := os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "pristine-")
	if err != nil {
		return svn.Checksum{}, errctx.Wrap("create temporary pristine", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(contents)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return svn.Checksum{}, err
	}
	sum := svn.Sum(svn.ChecksumSHA1, contents)
	return sum, database.installPristine(ctx, f.Name(), sum, svn.Sum(svn.ChecksumMD5, contents), int64(len(contents)))
}

// Collapse only harvested layers into BASE, as in libsvn_wc/wc_db.c global_commit.
func (g *commitGroup) finalizeCommittedMetadata(ctx context.Context, repositoryBase string, committed *ra.CommitInfo, options CommitOptions) error {
	checksums, err := g.installCommittedPristines(ctx)
	if err != nil {
		return err
	}
	transaction, err := g.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin commit metadata transaction", err)
	}
	defer func() { _ = transaction.Rollback() }()
	var committedDate int64
	if !committed.Date.IsZero() {
		committedDate = committed.Date.UnixMicro()
	}
	for _, node := range g.nodes {
		if node.status.NodeStatus == StatusDeleted {
			err = g.finalizeDeletion(ctx, transaction, node, committed.Revision)
		} else {
			err = node.promoteCommittedNode(ctx, transaction, checksums, committed, committedDate)
		}
		if err != nil {
			return err
		}
		if err := node.clearCommittedChanges(ctx, transaction, options.KeepChangelists); err != nil {
			return err
		}
	}
	if err := g.promoteInheritedChildren(ctx, transaction, committed.Revision, options.Depth); err != nil {
		return err
	}
	if err := g.clearCommittedLocks(ctx, transaction, repositoryBase, options.KeepLocks); err != nil {
		return err
	}
	return errctx.Wrap("commit working copy metadata", transaction.Commit())
}

func (g *commitGroup) installCommittedPristines(ctx context.Context) (map[string]svn.Checksum, error) {
	checksums := make(map[string]svn.Checksum)
	for _, node := range g.nodes {
		if node.info.Kind != svn.NodeFile && node.info.Kind != svn.NodeSymlink || node.status.NodeStatus == StatusDeleted {
			continue
		}
		// A property-only commit sends no text, even if translation rules changed.
		if node.info.Checksum != nil && node.status.TextStatus != StatusModified {
			checksums[node.path] = *node.info.Checksum
			continue
		}
		if node.stagedPath != "" {
			if err := g.db.installPristine(ctx, node.stagedPath, node.workingSHA1, node.workingMD5, node.workingSize); err != nil {
				return nil, err
			}
			checksums[node.info.RelativePath] = node.workingSHA1
			continue
		}
		sum, err := g.db.installPristineBytes(ctx, nil)
		if err != nil {
			return nil, err
		}
		checksums[node.info.RelativePath] = sum
	}
	return checksums, nil
}

func (g *commitGroup) finalizeDeletion(ctx context.Context, transaction *sql.Tx, node *commitNode, revision svn.Revnum) error {
	relpath := node.path
	if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, g.db.wcID, relpath, descendantPattern(relpath)); err != nil {
		return errctx.Wrap("delete committed nodes", err)
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND (def_local_relpath=? OR def_local_relpath LIKE ? ESCAPE '#')`, g.db.wcID, relpath, descendantPattern(relpath)); err != nil {
		return errctx.Wrap("delete committed external definitions", err)
	}
	// The parent still describes its old revision. Report the missing child on update.
	if !deletedAncestor(g.nodes, relpath) && !copiedDirectoryAncestor(g.nodes, relpath) {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO NODES
					(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind)
					VALUES (?, ?, 0, ?, ?, ?, ?, 'not-present', ?)`,
			g.db.wcID, relpath, svnpath.RelpathDirname(relpath), g.db.repository.ID, node.info.RepositoryPath, revision, node.info.Kind.String()); err != nil {
			return errctx.Wrap("record missing committed child", err)
		}
	}
	return nil
}

func (node *commitNode) clearLowerLayers(ctx context.Context, transaction *sql.Tx, revision svn.Revnum) error {
	relpath := node.path
	reposPath := node.info.RepositoryPath
	if node.info.Kind == svn.NodeFile && node.status.NodeStatus == StatusReplaced {
		if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#'`, node.db.wcID, descendantPattern(relpath)); err != nil {
			return errctx.Wrap("delete replaced descendants", err)
		}
	}
	if node.info.OperationDepth <= 0 {
		return nil
	}
	if node.info.Copied && node.info.Kind == svn.NodeDir {
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0,repos_id=?,repos_path=? || substr(local_relpath,length(?)+1),revision=?,presence='not-present'
 WHERE wc_id=? AND op_depth=? AND presence='incomplete' AND kind='unknown' AND local_relpath LIKE ? ESCAPE '#'`, node.db.repository.ID, reposPath, relpath, revision, node.db.wcID, node.info.OperationDepth, descendantPattern(relpath)); err != nil {
			return errctx.Wrap("promote incomplete copy children", err)
		}
	}
	if _, err := transaction.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth<?`, node.db.wcID, relpath, node.info.OperationDepth); err != nil {
		return errctx.Wrap("delete lower working copy layers", err)
	}
	return nil
}

func (node *commitNode) promoteCommittedNode(ctx context.Context, transaction *sql.Tx, checksums map[string]svn.Checksum, committed *ra.CommitInfo, committedDate int64) error {
	if err := node.clearLowerLayers(ctx, transaction, committed.Revision); err != nil {
		return err
	}
	relpath := node.path
	var checksum any
	if sum, ok := checksums[relpath]; ok {
		checksum = sum.Serialize()
		work, err := WorkItem(workFileCommit, relpath).MarshalBinary()
		if err != nil {
			return errctx.Wrap("encode file commit work", err)
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES (?)`, work); err != nil {
			return errctx.Wrap("queue file commit", err)
		}
	}
	changedRev, date, author := committed.Revision, committedDate, committed.Author
	if node.info.Copied && node.info.OperationDepth < relpathDepth(relpath) && node.status.TextStatus != StatusModified && node.status.PropertyStatus != StatusModified {
		changedRev, author, date = node.info.ChangedRevision, node.info.ChangedAuthor, 0
		if !node.info.ChangedDate.IsZero() {
			date = node.info.ChangedDate.UnixMicro()
		}
	}
	if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0, repos_id=?, repos_path=?, revision=?, presence=CASE WHEN presence='incomplete' THEN presence ELSE 'normal' END,
				moved_here=NULL, moved_to=NULL, file_external=NULLIF(file_external, 0), properties=?, checksum=?, translated_size=NULL, last_mod_time=NULL,
				changed_revision=?, changed_date=NULLIF(?, 0), changed_author=NULLIF(?, '')
				WHERE wc_id=? AND local_relpath=? AND op_depth=?`,
		node.db.repository.ID, node.info.RepositoryPath, committed.Revision, propertyBytes(node.properties), checksum, changedRev, date, author,
		node.db.wcID, relpath, node.info.OperationDepth); err != nil {
		return errctx.Wrap("promote committed node", err)
	}
	return nil
}

func (node *commitNode) clearCommittedChanges(ctx context.Context, transaction *sql.Tx, keepChangelists bool) error {
	relpath := node.path
	var err error
	switch {
	case node.status.NodeStatus == StatusDeleted:
		_, err = transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, node.db.wcID, relpath, descendantPattern(relpath))
	case keepChangelists && node.info.Changelist != "":
		_, err = transaction.ExecContext(ctx, `UPDATE ACTUAL_NODE SET properties=NULL, conflict_data=NULL WHERE wc_id=? AND local_relpath=?`, node.db.wcID, relpath)
	default:
		_, err = transaction.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, node.db.wcID, relpath)
	}
	return errctx.Wrap("clear committed working changes", err)
}

func (g *commitGroup) promoteInheritedChildren(ctx context.Context, transaction *sql.Tx, revision svn.Revnum, depth svn.Depth) error {
	// A shallow commit still copies the entire directory in the repository.
	// Promote only the inherited layer, preserving local edits and nested operations.
	for _, node := range g.nodes {
		if node.status.NodeStatus != StatusAdded || !node.info.Copied || node.info.Kind != svn.NodeDir {
			continue
		}
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET op_depth=0,revision=?,
repos_path=? || substr(local_relpath,length(?)+1),moved_here=NULL,translated_size=NULL,last_mod_time=NULL
WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND op_depth=? AND (presence='excluded' OR (? AND presence='normal'))
AND NOT EXISTS (SELECT 1 FROM NODES_BASE b WHERE b.wc_id=NODES.wc_id AND b.local_relpath=NODES.local_relpath)`,
			revision, node.info.RepositoryPath, node.path, g.db.wcID, descendantPattern(node.path), node.info.OperationDepth, depth != svn.DepthInfinity); err != nil {
			return errctx.Wrap("promote inherited copy children", err)
		}
	}
	return nil
}

func (g *commitGroup) clearCommittedLocks(ctx context.Context, transaction *sql.Tx, repositoryBase string, keepLocks bool) error {
	for name := range g.locks {
		if node := g.nodes[name]; keepLocks && (node == nil || node.status.NodeStatus != StatusDeleted && node.status.NodeStatus != StatusReplaced) {
			continue
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM LOCK WHERE repos_id=? AND repos_relpath=?`, g.db.repository.ID, svnpath.RelpathJoin(repositoryBase, name)); err != nil {
			return errctx.Wrap("clear committed lock", err)
		}
	}
	return nil
}
