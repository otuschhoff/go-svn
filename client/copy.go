package client

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// All sources in a copy use the same destination snapshot and commit editor.
type copyPlan struct {
	session      ra.Session
	root         string
	head         svn.Revnum
	destination  string
	child        bool
	existingDir  bool
	move         bool
	pinExternals bool
	seen         map[string]bool
	localPaths   map[string]string
	actions      []Action
}

// CopyToURL commits all sources together. Destination is relative to root.
// Like libsvn_client/copy.c:wc_to_repos_copy, harvest before opening the editor.
func (client *Client) CopyToURL(ctx context.Context, root string, sources []string, destination string, revision svn.Revision, parents, move bool, opts CopyURLOptions) (*ra.CommitInfo, error) {
	if len(sources) == 0 {
		return nil, svn.ErrIllegalTarget
	}
	session, err := client.openEditorSession(ctx, root, destination)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	head, err := session.LatestRevision(ctx)
	if err != nil {
		return nil, errctx.Wrap("read copy destination HEAD revision", err)
	}
	kind, err := session.CheckPath(ctx, destination, head)
	if err != nil {
		return nil, errctx.Wrap("check copy destination", err)
	}
	if kind == svn.NodeFile {
		return nil, svn.ErrFSAlreadyExists
	}
	child := kind == svn.NodeDir || len(sources) > 1
	if child && kind == svn.NodeNone && !parents {
		return nil, svn.ErrFSNotDirectory
	}
	plan := copyPlan{
		session: session, root: root, head: head, destination: destination,
		child: child, existingDir: kind == svn.NodeDir, move: move, pinExternals: opts.PinExternals,
		seen: make(map[string]bool), localPaths: make(map[string]string),
	}
	if parents {
		plan.addParents()
	}
	for _, src := range sources {
		if err = client.addCopySource(ctx, &plan, src, revision); err != nil {
			return nil, err
		}
	}
	return client.mucc(ctx, root, plan.actions, MuccOptions{RevisionProperties: opts.RevisionProperties, BaseRevision: head}, plan.localPaths)
}

func (plan *copyPlan) addParents() {
	p := plan.destination
	if !plan.child {
		p = svnpath.RelpathDirname(p)
	}
	for ; p != ""; p = svnpath.RelpathDirname(p) {
		plan.actions = append(plan.actions, Action{Kind: ActionMkdir, Path: p, AllowExisting: true})
	}
}

func (client *Client) addCopySource(ctx context.Context, plan *copyPlan, src string, revision svn.Revision) error {
	raw, peg, err := SplitPegTarget(src)
	if err != nil {
		return err
	}
	remote := svnpath.IsURL(raw)
	if plan.move && (!remote || revision.Kind != svn.RevisionUnspecified || peg.Kind != svn.RevisionUnspecified) {
		return svn.ErrIllegalTarget
	}
	dst, err := plan.destinationFor(ctx, raw, remote)
	if err != nil {
		return err
	}
	if plan.seen[dst] {
		return svn.ErrClientDuplicateCommitURL
	}
	plan.seen[dst] = true
	if revision.Kind == svn.RevisionUnspecified {
		revision = peg
	}
	if !remote && (revision.Kind == svn.RevisionUnspecified || revision.Kind == svn.RevisionWorking) {
		return client.addWorkingCopy(ctx, plan, raw, dst)
	}
	return client.addRepositoryCopy(ctx, plan, src, raw, dst, revision)
}

func (plan *copyPlan) destinationFor(ctx context.Context, raw string, remote bool) (string, error) {
	if !plan.child {
		return plan.destination, nil
	}
	name := svnpath.URIBasename(raw)
	if !remote {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", errctx.Wrap("resolve copy source path", err)
		}
		name = filepath.Base(abs)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return "", svn.ErrBadFilename
	}
	dst := path.Join(plan.destination, name)
	if plan.existingDir {
		existing, err := plan.session.CheckPath(ctx, dst, plan.head)
		if err != nil {
			return "", errctx.Wrap("check copy destination child", err)
		}
		if existing != svn.NodeNone {
			return "", errctx.Wrap("validate copy destination", svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("Path '/%s' already exists", dst)))
		}
	}
	return dst, nil
}

func (client *Client) addWorkingCopy(ctx context.Context, plan *copyPlan, raw, dst string) error {
	start := len(plan.actions)
	if err := plan.workingCopyActions(ctx, raw, dst); err != nil {
		return err
	}
	for _, change := range plan.actions[start:] {
		rel, _ := svnpath.RelpathSkipAncestor(dst, change.Path)
		plan.localPaths[change.Path] = filepath.Join(raw, filepath.FromSlash(rel))
	}
	if plan.pinExternals {
		pins, err := client.workingPins(ctx, raw, dst)
		if err != nil {
			return err
		}
		plan.actions = append(plan.actions, pins...)
	}
	return nil
}

func (client *Client) addRepositoryCopy(ctx context.Context, plan *copyPlan, src, raw, dst string, revision svn.Revision) error {
	action, catalog, err := client.repositoryCopySource(ctx, plan.root, src, dst, revision)
	if err != nil {
		return err
	}
	if plan.move {
		source, pathErr := repositoryActionPath(plan.root, action.Source)
		if pathErr != nil {
			return pathErr
		}
		if source == "" || dst == source || strings.HasPrefix(dst, source+"/") {
			return errctx.Wrap("validate move destination", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into its own child '%s'", raw, joinRepositoryURL(plan.root, plan.destination))))
		}
		plan.actions = append(plan.actions, Action{Kind: ActionDelete, Path: source, Revision: plan.head})
	}
	plan.actions = append(plan.actions, action)
	// libsvn_client/copy.c:1501. A repository copy preserves source
	// inheritance even when its new parent has different mergeinfo.
	for _, info := range catalog {
		plan.actions = append(plan.actions, Action{Kind: ActionSetProperty, Path: dst, PropertyName: props.Mergeinfo, PropertyValue: []byte(mergeinfo.String(info)), NodeKind: action.NodeKind})
	}
	if plan.pinExternals && action.NodeKind == svn.NodeDir {
		pinned, pinErr := client.pinnedExternalActions(ctx, action.Source, dst, action.Revision)
		if pinErr != nil {
			return pinErr
		}
		plan.actions = append(plan.actions, pinned...)
	}
	return nil
}

func (client *Client) repositoryCopySource(ctx context.Context, root, src, dst string, revision svn.Revision) (Action, map[string]mergeinfo.Mergeinfo, error) {
	// A historical source can be absent at HEAD; don't query today's lock.
	target, err := client.resolveTarget(ctx, src, InfoOptions{Revision: revision})
	if err != nil {
		return Action{}, nil, err
	}
	defer target.close()
	if u := redirectedURL(target.session); u != "" {
		return Action{}, nil, errctx.Wrap("resolve copy source", svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u)))
	}
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil {
		return Action{}, nil, errctx.Wrap("check repository copy source", err)
	}
	if kind == svn.NodeNone {
		return Action{}, nil, fmt.Errorf("%w: %s", svn.ErrFSNotFound, src)
	}
	if target.repositoryRoot != root {
		return Action{}, nil, svn.ErrRAReposRootURLMismatch
	}
	// Ask the source itself: its parent may not be readable.
	catalog, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, false)
	if err != nil {
		return Action{}, nil, errctx.Wrap("read inherited copy source mergeinfo", err)
	}
	return Action{Kind: ActionCopy, Path: dst, Source: target.url, Revision: target.revision, NodeKind: kind}, catalog, nil
}

func (plan *copyPlan) workingCopyActions(ctx context.Context, src, dst string) error {
	db, err := wc.Open(ctx, src, wc.Options{})
	if err != nil {
		return errctx.Wrap("open working copy source", err)
	}
	defer func() { _ = db.Close() }()
	top, err := db.Info(ctx, src)
	if err != nil {
		return errctx.Wrap("read working copy source", err)
	}
	if top.RepositoryRoot != plan.root {
		return svn.ErrRAReposRootURLMismatch
	}
	if top.Schedule == wc.ScheduleDelete {
		return svn.ErrWCPathNotFound
	}
	dirs := map[string]*wc.Info{}
	statusErr := db.Status(ctx, src, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true, IncludeNotPresent: true}, func(st *wc.Status) error {
		include, err := includeCopyStatus(st, top)
		if err != nil || !include {
			return err
		}
		rel := st.RelativePath
		parent := dirs[svnpath.RelpathDirname(rel)]
		if rel != top.RelativePath && parent == nil {
			return nil
		}
		name := path.Join(dst, strings.TrimPrefix(strings.TrimPrefix(rel, top.RelativePath), "/"))
		info, err := db.Info(ctx, st.Path)
		if err != nil {
			return errctx.Wrap("read working copy node", err)
		}
		if info.Kind == svn.NodeDir && st.NodeStatus != wc.StatusDeleted {
			dirs[rel] = info
		}
		return plan.addWorkingNode(ctx, name, st, info, parent)
	})
	return errctx.Wrap("collect working copy changes", statusErr)
}

func includeCopyStatus(st *wc.Status, top *wc.Info) (bool, error) {
	switch st.NodeStatus {
	case wc.StatusUnversioned, wc.StatusIgnored, wc.StatusExternal:
		return false, nil
	case wc.StatusMissing, wc.StatusIncomplete, wc.StatusObstructed:
		return false, fmt.Errorf("%w: %s", svn.ErrWCPathNotFound, st.Path)
	case wc.StatusNone, wc.StatusNormal, wc.StatusModified, wc.StatusAdded, wc.StatusDeleted, wc.StatusReplaced, wc.StatusConflicted:
		// Versioned nodes may also carry a tree or property conflict.
	}
	if st.Conflicted {
		return false, svn.ErrWCFoundConflict
	}
	return !st.FileExternal || st.RelativePath == top.RelativePath, nil
}

func (plan *copyPlan) addWorkingNode(ctx context.Context, name string, st *wc.Status, info, parent *wc.Info) error {
	// A mixed-revision or switched child may not exist in the parent's snapshot.
	separate := parent == nil || st.Switched || st.NodeStatus == wc.StatusAdded || st.NodeStatus == wc.StatusReplaced || st.NodeStatus == wc.StatusDeleted || info.Revision != parent.Revision
	if separate && parent != nil && parent.Revision.IsValid() {
		old, err := plan.session.CheckPath(ctx, path.Join(parent.RepositoryPath, path.Base(st.RelativePath)), parent.Revision)
		if err != nil {
			return errctx.Wrap("check parent copy snapshot", err)
		}
		if old != svn.NodeNone {
			plan.actions = append(plan.actions, Action{Kind: ActionDelete, Path: name, Revision: svn.InvalidRevnum})
		}
	}
	if st.NodeStatus == wc.StatusDeleted {
		return nil
	}
	if separate {
		if info.Revision.IsValid() {
			plan.actions = append(plan.actions, Action{Kind: ActionCopy, Path: name, Source: info.URL, Revision: info.Revision, NodeKind: info.Kind})
		} else if info.Kind == svn.NodeDir {
			plan.actions = append(plan.actions, Action{Kind: ActionMkdir, Path: name})
		}
	}
	return plan.addWorkingChanges(name, st, info)
}

func (plan *copyPlan) addWorkingChanges(name string, st *wc.Status, info *wc.Info) error {
	if info.Kind == svn.NodeFile && (!info.Revision.IsValid() || st.TextStatus == wc.StatusModified) {
		data, err := canonicalDiffWorking(info)
		if err != nil {
			return err
		}
		plan.actions = append(plan.actions, Action{Kind: ActionPut, Path: name, Content: data, NodeKind: svn.NodeFile, RequireNew: !info.Revision.IsValid()})
	}

	for key, value := range info.WorkingProperties {
		if old, ok := info.BaseProperties[key]; !ok || !bytes.Equal(old, value) || !info.Revision.IsValid() {
			plan.actions = append(plan.actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, PropertyValue: value, NodeKind: info.Kind})
		}
	}
	if !info.Revision.IsValid() {
		return nil
	}
	for key := range info.BaseProperties {
		if _, ok := info.WorkingProperties[key]; !ok {
			plan.actions = append(plan.actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, NodeKind: info.Kind})
		}
	}
	return nil
}
