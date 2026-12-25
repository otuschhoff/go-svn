package client

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// urlCopy builds the actions that copy sources to a repository destination.
type urlCopy struct {
	client            *Client
	session           ra.Session
	root, destination string
	revision          svn.Revision
	move              bool
	options           CopyURLOptions
	head              svn.Revnum
	kind              svn.NodeKind // of the destination
	child             bool         // sources go below the destination
	actions           []Action
	localPaths        map[string]string
	seen              map[string]bool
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
		return nil, err
	}
	kind, err := session.CheckPath(ctx, destination, head)
	if err != nil {
		return nil, err
	}
	if kind == svn.NodeFile {
		return nil, svn.ErrFSAlreadyExists
	}
	child := kind == svn.NodeDir || len(sources) > 1
	if child && kind == svn.NodeNone && !parents {
		return nil, svn.ErrFSNotDirectory
	}
	c := &urlCopy{client: client, session: session, root: root, destination: destination, revision: revision, move: move, options: opts, head: head, kind: kind, child: child, localPaths: map[string]string{}, seen: map[string]bool{}}
	if parents {
		c.addParents()
	}
	for _, src := range sources {
		if err = c.add(ctx, src); err != nil {
			return nil, err
		}
	}
	info, err := client.muccWithSession(ctx, session, root, c.actions, MuccOptions{RevisionProperties: opts.RevisionProperties, BaseRevision: head}, c.localPaths)
	if code, ok := svn.ErrorCode(err); ok && len(c.localPaths) > 0 {
		return nil, svn.Wrap(code, "Commit failed (details follow):", err)
	}
	return info, err
}

func (c *urlCopy) addParents() {
	p := c.destination
	if !c.child {
		p = svnpath.RelpathDirname(p)
	}
	for ; p != ""; p = svnpath.RelpathDirname(p) {
		c.actions = append(c.actions, Action{Kind: ActionMkdir, Path: p, AllowExisting: true})
	}
}

func (c *urlCopy) add(ctx context.Context, src string) error {
	raw, peg, err := SplitPegTarget(src)
	if err != nil {
		return err
	}
	remote := svnpath.IsURL(raw)
	if c.move && (!remote || c.revision.Kind != svn.RevisionUnspecified || peg.Kind != svn.RevisionUnspecified) {
		return svn.ErrIllegalTarget
	}
	dst, err := c.path(ctx, raw, remote)
	if err != nil {
		return err
	}
	if c.seen[dst] {
		return svn.ErrClientDuplicateCommitURL
	}
	c.seen[dst] = true
	rev := c.revision
	if rev.Kind == svn.RevisionUnspecified {
		rev = peg
	}
	if !remote && (rev.Kind == svn.RevisionUnspecified || rev.Kind == svn.RevisionWorking) {
		return c.addWorking(ctx, raw, dst)
	}
	return c.addRepository(ctx, src, raw, dst, rev)
}

// path returns the repository path that a source is copied to.
func (c *urlCopy) path(ctx context.Context, raw string, remote bool) (string, error) {
	if !c.child {
		return c.destination, nil
	}
	name := svnpath.URIBasename(raw)
	if !remote {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", fmt.Errorf("resolve copy source: %w", err)
		}
		name = filepath.Base(abs)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return "", svn.ErrBadFilename
	}
	dst := path.Join(c.destination, name)
	if c.kind != svn.NodeDir {
		return dst, nil
	}
	existing, err := c.session.CheckPath(ctx, dst, c.head)
	if err != nil {
		return "", err
	}
	if existing != svn.NodeNone {
		return "", svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("Path '/%s' already exists", dst))
	}
	return dst, nil
}

func (c *urlCopy) addWorking(ctx context.Context, raw, dst string) error {
	changes, err := workingCopyActions(ctx, c.session, c.root, raw, dst)
	if err != nil {
		return err
	}
	for _, change := range changes {
		rel, _ := svnpath.RelpathSkipAncestor(dst, change.Path)
		c.localPaths[change.Path] = filepath.Join(raw, filepath.FromSlash(rel))
	}
	c.actions = append(c.actions, changes...)
	if !c.options.PinExternals {
		return nil
	}
	pins, err := c.client.workingPins(ctx, raw, dst)
	c.actions = append(c.actions, pins...)
	return err
}

func (c *urlCopy) addRepository(ctx context.Context, src, raw, dst string, rev svn.Revision) error {
	// A historical source can be absent at HEAD; don't query today's lock.
	target, err := c.client.resolveTarget(ctx, src, InfoOptions{Revision: rev})
	if err != nil {
		return err
	}
	kind, catalog, err := c.inspect(ctx, target)
	target.close()
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrFSNotFound, src)
	}
	if target.repositoryRoot != c.root {
		return svn.ErrRAReposRootURLMismatch
	}
	if c.move {
		source, sourceErr := repositoryActionPath(c.root, target.url)
		if sourceErr != nil {
			return sourceErr
		}
		if source == "" || dst == source || strings.HasPrefix(dst, source+"/") {
			return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into its own child '%s'", raw, joinRepositoryURL(c.root, c.destination)))
		}
		c.actions = append(c.actions, Action{Kind: ActionDelete, Path: source, Revision: c.head})
	}
	c.actions = append(c.actions, Action{Kind: ActionCopy, Path: dst, Source: target.url, Revision: target.revision, NodeKind: kind})
	// libsvn_client/copy.c:1501. A repository copy preserves source
	// inheritance even when its new parent has different mergeinfo.
	for _, info := range catalog {
		c.actions = append(c.actions, Action{Kind: ActionSetProperty, Path: dst, PropertyName: props.Mergeinfo, PropertyValue: []byte(mergeinfo.String(info)), NodeKind: kind})
	}
	if !c.options.PinExternals || kind != svn.NodeDir {
		return nil
	}
	pinned, err := c.client.pinnedExternalActions(ctx, target.url, dst, target.revision)
	c.actions = append(c.actions, pinned...)
	return err
}

// inspect returns the kind of a source and, within the same repository, its mergeinfo.
func (c *urlCopy) inspect(ctx context.Context, target *resolvedTarget) (svn.NodeKind, map[string]mergeinfo.Mergeinfo, error) {
	if u := redirectedURL(target.session); u != "" {
		return svn.NodeNone, nil, svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u))
	}
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil || kind == svn.NodeNone || target.repositoryRoot != c.root {
		return kind, nil, err
	}
	// Ask the source itself: its parent may not be readable.
	catalog, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, false)
	return kind, catalog, err
}

// workingHarvest builds the actions that recreate a working copy tree in the repository.
type workingHarvest struct {
	db      *wc.Database
	session ra.Session
	top     *wc.Info
	dst     string
	dirs    map[string]*wc.Info
	actions []Action
}

func workingCopyActions(ctx context.Context, session ra.Session, root, src, dst string) ([]Action, error) {
	db, err := wc.Open(ctx, src, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	top, err := db.Info(ctx, src)
	if err != nil {
		return nil, err
	}
	if top.RepositoryRoot != root {
		return nil, svn.ErrRAReposRootURLMismatch
	}
	if top.Schedule == wc.ScheduleDelete {
		return nil, svn.ErrWCPathNotFound
	}
	h := &workingHarvest{db: db, session: session, top: top, dst: dst, dirs: map[string]*wc.Info{}}
	err = db.Status(ctx, src, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true, IncludeNotPresent: true}, func(st *wc.Status) error {
		return h.visit(ctx, st)
	})
	return h.actions, err
}

func (h *workingHarvest) visit(ctx context.Context, st *wc.Status) error {
	if copied, err := h.copied(st); !copied {
		return err
	}
	rel := st.RelativePath
	parent := h.dirs[svnpath.RelpathDirname(rel)]
	first := rel == h.top.RelativePath
	if !first && parent == nil {
		return nil
	}
	name := path.Join(h.dst, strings.TrimPrefix(strings.TrimPrefix(rel, h.top.RelativePath), "/"))
	info, err := h.db.Info(ctx, st.Path)
	if err != nil {
		return err
	}
	// A mixed-revision or switched child may not exist in the parent's snapshot.
	separate := first || st.Switched || st.NodeStatus == wc.StatusAdded || st.NodeStatus == wc.StatusReplaced || st.NodeStatus == wc.StatusDeleted || info.Revision != parent.Revision
	if separate && !first && parent.Revision.IsValid() {
		if err = h.removeOld(ctx, parent, path.Base(rel), name); err != nil {
			return err
		}
	}
	if st.NodeStatus == wc.StatusDeleted {
		return nil
	}
	if info.Kind == svn.NodeDir {
		h.dirs[rel] = info
	}
	if separate {
		h.addNode(info, name)
	}
	if err = h.addContent(ctx, st, info, name); err != nil {
		return err
	}
	h.addProperties(info, name)
	return nil
}

// copied reports whether a node is part of the copy.
func (h *workingHarvest) copied(st *wc.Status) (bool, error) {
	switch st.NodeStatus { //nolint:exhaustive // the other statuses can be copied
	case wc.StatusUnversioned, wc.StatusIgnored, wc.StatusExternal:
		return false, nil
	case wc.StatusMissing, wc.StatusIncomplete, wc.StatusObstructed:
		return false, svn.NewError(svn.ErrWCPathNotFound, st.Path)
	}
	if st.Conflicted {
		return false, svn.ErrWCFoundConflict
	}
	return !st.FileExternal || st.RelativePath == h.top.RelativePath, nil
}

// removeOld deletes the node that the copy of the parent brings along, if any.
func (h *workingHarvest) removeOld(ctx context.Context, parent *wc.Info, base, name string) error {
	old, err := h.session.CheckPath(ctx, path.Join(parent.RepositoryPath, base), parent.Revision)
	if err != nil {
		return err
	}
	if old != svn.NodeNone {
		h.actions = append(h.actions, Action{Kind: ActionDelete, Path: name, Revision: svn.InvalidRevnum})
	}
	return nil
}

func (h *workingHarvest) addNode(info *wc.Info, name string) {
	if info.Revision.IsValid() {
		h.actions = append(h.actions, Action{Kind: ActionCopy, Path: name, Source: info.URL, Revision: info.Revision, NodeKind: info.Kind})
	} else if info.Kind == svn.NodeDir {
		h.actions = append(h.actions, Action{Kind: ActionMkdir, Path: name})
	}
}

func (h *workingHarvest) addContent(ctx context.Context, st *wc.Status, info *wc.Info, name string) error {
	if info.Kind != svn.NodeFile || info.Revision.IsValid() && st.TextStatus != wc.StatusModified {
		return nil
	}
	data, err := canonicalDiffWorking(ctx, info)
	if err != nil {
		return err
	}
	h.actions = append(h.actions, Action{Kind: ActionPut, Path: name, Content: data, NodeKind: svn.NodeFile, RequireNew: !info.Revision.IsValid()})
	return nil
}

func (h *workingHarvest) addProperties(info *wc.Info, name string) {
	for key, value := range info.WorkingProperties {
		if old, ok := info.BaseProperties[key]; !ok || !bytes.Equal(old, value) || !info.Revision.IsValid() {
			h.actions = append(h.actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, PropertyValue: value, NodeKind: info.Kind})
		}
	}
	if !info.Revision.IsValid() {
		return
	}
	for key := range info.BaseProperties {
		if _, ok := info.WorkingProperties[key]; !ok {
			h.actions = append(h.actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, NodeKind: info.Kind})
		}
	}
}
