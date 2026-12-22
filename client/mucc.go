package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// ActionKind identifies the change to make at a repository path.
type ActionKind uint8

// These operations can be combined in one Mucc commit.
const (
	ActionMkdir ActionKind = iota + 1
	ActionPut
	ActionDelete
	ActionCopy
	ActionSetProperty
)

// Action describes one repository change. For a put, OpenContent takes precedence over Content.
type Action struct {
	Kind          ActionKind
	Path          string
	Source        string
	Revision      svn.Revnum
	Content       []byte
	OpenContent   func() (io.ReadCloser, error)
	PropertyName  string
	PropertyValue []byte
	NodeKind      svn.NodeKind
	AllowExisting bool
	RequireNew    bool
}

// MuccOptions sets revision properties, the editor base revision, and lock handling.
type MuccOptions struct {
	RevisionProperties svn.Props
	BaseRevision       svn.Revnum
	LockTokens         map[string]string
	KeepLocks          bool
}

type muccNode struct {
	actions []Action
	kind    svn.NodeKind
}

// Mucc commits a set of actions atomically, preserving their order at each path.
func (client *Client) Mucc(ctx context.Context, repositoryURL string, actions []Action, options MuccOptions) (*ra.CommitInfo, error) {
	return client.mucc(ctx, repositoryURL, actions, options, nil)
}

func (client *Client) mucc(ctx context.Context, repositoryURL string, actions []Action, options MuccOptions, localPaths map[string]string) (*ra.CommitInfo, error) {
	if len(actions) == 0 {
		return nil, fmt.Errorf("%w: no repository actions", svn.ErrIncorrectParams)
	}
	session, err := client.openEditorSession(ctx, repositoryURL, actions[0].Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return nil, errctx.Wrap("read commit repository root", err)
	}
	base := options.BaseRevision
	if !base.IsValid() {
		base, err = session.LatestRevision(ctx)
		if err != nil {
			return nil, errctx.Wrap("read commit HEAD revision", err)
		}
	}
	grouped, err := groupMuccActions(ctx, session, root, base, actions)
	if err != nil {
		return nil, err
	}
	var committed *ra.CommitInfo
	editor, err := session.GetCommitEditor(ctx, options.RevisionProperties, options.LockTokens, options.KeepLocks, func(info *ra.CommitInfo) error {
		snapshot := *info
		committed = &snapshot
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("get commit editor", err)
	}
	if err = driveMuccEditor(ctx, editor, base, grouped); err != nil {
		_ = editor.AbortEdit(ctx)
		return nil, err
	}
	if err = editor.CloseEdit(ctx); err != nil {
		return nil, errctx.Wrap("finish repository commit", err)
	}
	if committed == nil {
		return nil, fmt.Errorf("commit completed without revision information")
	}
	client.notifyMucc(actions, localPaths, committed.Revision)
	return committed, nil
}

func groupMuccActions(ctx context.Context, session ra.Session, root string, base svn.Revnum, actions []Action) (map[string]*muccNode, error) {
	grouped := make(map[string]*muccNode)
	for _, action := range actions {
		name, err := repositoryActionPath(root, action.Path)
		if err != nil {
			return nil, err
		}
		action.Path = name
		if action.Kind == ActionCopy && (action.Source == "" || !action.Revision.IsValid()) {
			return nil, fmt.Errorf("%w: copy requires source and revision", svn.ErrIncorrectParams)
		}
		if grouped[name] == nil {
			grouped[name] = &muccNode{}
		}
		grouped[name].actions = append(grouped[name].actions, action)
	}
	for name, node := range grouped {
		if name == "" {
			continue
		}
		kind, err := session.CheckPath(ctx, name, base)
		if err != nil {
			return nil, errctx.Wrap("check repository action path", err)
		}
		node.kind = node.transactionKind(kind)
	}
	return grouped, nil
}

// A child of a copied directory may exist only in the editor's transaction.
func (node *muccNode) transactionKind(baseKind svn.NodeKind) svn.NodeKind {
	if baseKind != svn.NodeNone || node.actions[0].Kind == ActionMkdir || node.actions[0].RequireNew {
		return baseKind
	}
	for _, action := range node.actions {
		if (action.Kind == ActionSetProperty || action.Kind == ActionPut) && action.NodeKind != svn.NodeNone {
			return action.NodeKind
		}
	}
	return svn.NodeNone
}

func driveMuccEditor(ctx context.Context, editor delta.Editor, base svn.Revnum, grouped map[string]*muccNode) error {
	directory, err := editor.OpenRoot(ctx, base)
	if err != nil {
		return errctx.Wrap("open commit root", err)
	}
	if rootNode := grouped[""]; rootNode != nil {
		for _, action := range rootNode.actions {
			if action.Kind != ActionSetProperty {
				return fmt.Errorf("%w: unsupported repository-root action %d", svn.ErrIncorrectParams, action.Kind)
			}
			if err = directory.ChangeProp(ctx, action.PropertyName, action.PropertyValue); err != nil {
				return errctx.Wrap("change repository root property", err)
			}
		}
		delete(grouped, "")
	}
	err = delta.PathDriver(ctx, directory, sortedMuccPaths(grouped), base, func(ctx context.Context, parent delta.DirEditor, name string) (delta.DirEditor, error) {
		return driveMuccNode(ctx, parent, name, base, grouped[name])
	})
	if err != nil {
		return err //nolint:wrapcheck // PathDriver passes through the caller's Action.OpenContent error unchanged.
	}
	return errctx.Wrap("close commit root", directory.Close(ctx))
}

func (client *Client) notifyMucc(actions []Action, localPaths map[string]string, revision svn.Revnum) {
	for i, action := range actions {
		if local, ok := localPaths[action.Path]; ok {
			client.notifyWorkingCopyAction(actions, i, local, revision)
			continue
		}
		// A copied node's inherited mergeinfo is part of the add.
		if i > 0 && action.Kind == ActionSetProperty && action.PropertyName == props.Mergeinfo && actions[i-1].Kind == ActionCopy && actions[i-1].Path == action.Path {
			continue
		}
		var notifyAction notify.Action
		switch action.Kind {
		case ActionMkdir, ActionCopy:
			notifyAction = notify.ActionCommitAdded
		case ActionDelete:
			notifyAction = notify.ActionCommitDeleted
		case ActionPut, ActionSetProperty:
			notifyAction = notify.ActionCommitModified
		}
		client.notify(notify.Notify{Action: notifyAction, Path: action.Path, Kind: action.NodeKind, Revision: revision})
	}
	client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Revision: revision})
}

func (client *Client) notifyWorkingCopyAction(actions []Action, i int, local string, revision svn.Revnum) {
	action := actions[i]
	if action.Kind == ActionPut {
		client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Path: local, Revision: svn.InvalidRevnum})
	}
	// A WC copy reports one source path even for delete/add replacements.
	if i > 0 && actions[i-1].Path == action.Path {
		return
	}
	kind := notify.ActionCommitCopied
	if action.Kind == ActionDelete {
		kind = notify.ActionCommitDeleted
		if i+1 < len(actions) && actions[i+1].Path == action.Path {
			kind = notify.ActionCommitReplaced
		}
	} else if action.Kind == ActionSetProperty || action.Kind == ActionPut && !action.RequireNew {
		kind = notify.ActionCommitModified
	}
	client.notify(notify.Notify{Action: kind, Path: local, Copied: true, Revision: revision})
}

func repositoryActionPath(root, value string) (string, error) {
	if !svnpath.IsURL(value) {
		name := strings.TrimPrefix(path.Clean("/"+value), "/")
		if name == "." {
			return "", nil
		}
		return name, nil
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", errctx.Wrap("parse repository action URL", err)
	}
	repository, err := url.Parse(root)
	if err != nil || parsed.Scheme != repository.Scheme || parsed.Host != repository.Host {
		return "", fmt.Errorf("%w: %s", svn.ErrRAIllegalURL, value)
	}
	rootPath := strings.TrimSuffix(repository.Path, "/")
	if parsed.Path != rootPath && !strings.HasPrefix(parsed.Path, rootPath+"/") {
		return "", fmt.Errorf("%w: %s", svn.ErrRAIllegalURL, value)
	}
	return strings.TrimPrefix(strings.TrimPrefix(parsed.Path, rootPath), "/"), nil
}

func sortedMuccPaths(nodes map[string]*muccNode) []string {
	paths := make([]string, 0, len(nodes))
	for name := range nodes {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	return paths
}

// Actions at one path share the editor opened by the first add or change.
type muccEdit struct {
	parent    delta.DirEditor
	name      string
	base      svn.Revnum
	kind      svn.NodeKind
	directory delta.DirEditor
	file      delta.FileEditor
}

func driveMuccNode(ctx context.Context, parent delta.DirEditor, name string, base svn.Revnum, node *muccNode) (delta.DirEditor, error) {
	if node == nil {
		directory, err := parent.OpenDirectory(ctx, name, base)
		return directory, errctx.Wrap("open commit directory", err)
	}
	edit := muccEdit{parent: parent, name: name, base: base, kind: node.kind}
	for i := range node.actions {
		if err := edit.apply(ctx, &node.actions[i]); err != nil {
			return nil, err
		}
	}
	if edit.file != nil {
		return nil, errctx.Wrap("close commit file", edit.file.Close(ctx, nil))
	}
	return edit.directory, nil
}

func (edit *muccEdit) apply(ctx context.Context, action *Action) error {
	switch action.Kind {
	case ActionMkdir:
		return edit.mkdir(ctx, action.AllowExisting)
	case ActionPut:
		return edit.put(ctx, action)
	case ActionDelete:
		if edit.directory != nil || edit.file != nil {
			return fmt.Errorf("%w: delete must precede other actions for %s", svn.ErrIncorrectParams, edit.name)
		}
		if err := edit.parent.DeleteEntry(ctx, edit.name, action.Revision); err != nil {
			return errctx.Wrap("delete repository entry", err)
		}
		edit.kind = svn.NodeNone
		return nil
	case ActionCopy:
		source := &delta.CopySource{Path: action.Source, Rev: action.Revision}
		var err error
		if action.NodeKind == svn.NodeDir {
			edit.directory, err = edit.parent.AddDirectory(ctx, edit.name, source)
		} else {
			edit.file, err = edit.parent.AddFile(ctx, edit.name, source)
		}
		return errctx.Wrap("copy repository node", err)
	case ActionSetProperty:
		return edit.changeProp(ctx, action.PropertyName, action.PropertyValue)
	default:
		return fmt.Errorf("%w: unknown repository action %d", svn.ErrIncorrectParams, action.Kind)
	}
}

func (edit *muccEdit) mkdir(ctx context.Context, allowExisting bool) error {
	if edit.directory != nil || edit.file != nil {
		return fmt.Errorf("%w: duplicate add for %s", svn.ErrIncorrectParams, edit.name)
	}
	var err error
	switch {
	case edit.kind == svn.NodeDir && allowExisting:
		edit.directory, err = edit.parent.OpenDirectory(ctx, edit.name, edit.base)
	case edit.kind != svn.NodeNone:
		return errctx.Wrap("create repository directory", svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("File already exists: path '/%s'", edit.name)))
	default:
		edit.directory, err = edit.parent.AddDirectory(ctx, edit.name, nil)
	}
	return errctx.Wrap("prepare repository directory", err)
}

func (edit *muccEdit) put(ctx context.Context, action *Action) error {
	if edit.file != nil {
		return sendMuccActionContent(ctx, edit.file, action)
	}
	if action.RequireNew && edit.kind != svn.NodeNone {
		return fmt.Errorf("%w: %s already exists", svn.ErrFSAlreadyExists, edit.name)
	}
	var err error
	if edit.kind == svn.NodeFile {
		edit.file, err = edit.parent.OpenFile(ctx, edit.name, edit.base)
	} else {
		edit.file, err = edit.parent.AddFile(ctx, edit.name, nil)
	}
	if err != nil {
		return errctx.Wrap("prepare repository file", err)
	}
	return sendMuccActionContent(ctx, edit.file, action)
}

func (edit *muccEdit) changeProp(ctx context.Context, name string, value []byte) error {
	if edit.directory == nil && edit.file == nil {
		var err error
		switch edit.kind {
		case svn.NodeDir:
			edit.directory, err = edit.parent.OpenDirectory(ctx, edit.name, edit.base)
		case svn.NodeFile:
			edit.file, err = edit.parent.OpenFile(ctx, edit.name, edit.base)
		case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
			return fmt.Errorf("%w: %s", svn.ErrFSNotFound, edit.name)
		}
		if err != nil {
			return errctx.Wrap("open repository property target", err)
		}
	}
	if edit.directory != nil {
		return errctx.Wrap("change directory property", edit.directory.ChangeProp(ctx, name, value))
	}
	return errctx.Wrap("change file property", edit.file.ChangeProp(ctx, name, value))
}

func sendMuccActionContent(ctx context.Context, file delta.FileEditor, action *Action) error {
	var reader io.Reader = bytes.NewReader(action.Content)
	if action.OpenContent != nil {
		rc, err := action.OpenContent()
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		reader = rc
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		return fmt.Errorf("apply mucc text delta: %w", err)
	}
	if _, err = delta.SendStream(bytes.NewReader(nil), reader, handler); err != nil {
		return fmt.Errorf("send mucc stream: %w", err)
	}
	return nil
}

// MkdirURL creates directories in one revision, optionally creating missing parents.
func (client *Client) MkdirURL(ctx context.Context, repositoryURL string, paths []string, parents bool, revprops svn.Props) (*ra.CommitInfo, error) {
	actions := make([]Action, 0, len(paths))
	seen := make(map[string]bool)
	for _, name := range paths {
		name = strings.TrimPrefix(path.Clean("/"+name), "/")
		if parents {
			parts := strings.Split(name, "/")
			for index := range parts {
				parent := strings.Join(parts[:index+1], "/")
				if !seen[parent] {
					actions = append(actions, Action{Kind: ActionMkdir, Path: parent, AllowExisting: true})
					seen[parent] = true
				}
			}
		} else if !seen[name] {
			actions = append(actions, Action{Kind: ActionMkdir, Path: name})
			seen[name] = true
		}
	}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: revprops, BaseRevision: svn.InvalidRevnum})
}

// ResolveCommitURL returns an editor root, repository-relative path and HEAD.
// Unlike read operations, mutations must not silently follow a moved repository.
func (client *Client) ResolveCommitURL(ctx context.Context, value string) (string, string, svn.Revnum, error) {
	value = svnpath.URICanonicalize(value)
	session, err := client.openEditorSession(ctx, value, "")
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	defer func() { _ = session.Close() }()
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return "", "", svn.InvalidRevnum, errctx.Wrap("read commit repository root", err)
	}
	rel, err := repositoryActionPath(root, value)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	rev, err := session.LatestRevision(ctx)
	return root, rel, rev, errctx.Wrap("read commit HEAD revision", err)
}

func (client *Client) openEditorSession(ctx context.Context, anchor, change string) (ra.Session, error) {
	session, _, err := ra.Open(ctx, anchor, client.Callbacks)
	if errors.Is(err, svn.ErrRADAVForbidden) && change != "" {
		name, pathErr := repositoryActionPath(anchor, change)
		if pathErr == nil && svnpath.RelpathDirname(name) != "" {
			session, err = client.openBelow(ctx, anchor, svnpath.URIJoin(anchor, svnpath.RelpathDirname(name)))
		}
	}
	if err != nil {
		return nil, err
	}
	if u := redirectedURL(session); u != "" {
		_ = session.Close()
		return nil, errctx.Wrap("open commit session", svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u)))
	}
	return session, nil
}

// DeleteURLs preflights all targets, then commits once per repository.
// A failure in a later repository cannot roll back earlier commits.
func (client *Client) DeleteURLs(ctx context.Context, targets []string, revprops svn.Props, committed func(*ra.CommitInfo)) error {
	type group struct {
		paths    []string
		revision svn.Revnum
	}
	groups := map[string]*group{}
	var roots []string
	for _, target := range targets {
		root, name, rev, err := client.ResolveCommitURL(ctx, target)
		if err != nil {
			return err
		}
		if name == "" {
			return errctx.Wrap("validate deletion URL", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' not within a repository", target)))
		}
		if groups[root] == nil {
			groups[root] = &group{revision: rev}
			roots = append(roots, root)
		}
		groups[root].paths = append(groups[root].paths, name)
	}
	for _, root := range roots {
		g := groups[root]
		info, err := client.DeleteURL(ctx, root, g.paths, g.revision, revprops)
		if err != nil {
			return err
		}
		if committed != nil {
			committed(info)
		}
	}
	return nil
}

// DeleteURL deletes paths in one repository using revision as the edit base.
func (client *Client) DeleteURL(ctx context.Context, repositoryURL string, paths []string, revision svn.Revnum, revprops svn.Props) (*ra.CommitInfo, error) {
	actions := make([]Action, len(paths))
	for index, name := range paths {
		actions[index] = Action{Kind: ActionDelete, Path: name, Revision: revision}
	}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: revprops, BaseRevision: revision})
}

// CopyURL copies a repository node at revision to a new path, preserving history.
func (client *Client) CopyURL(ctx context.Context, repositoryURL, source, destination string, revision svn.Revnum, kind svn.NodeKind, revprops svn.Props) (*ra.CommitInfo, error) {
	return client.CopyURLWithOptions(ctx, repositoryURL, source, destination, revision, kind, CopyURLOptions{RevisionProperties: revprops})
}

// CopyURLOptions controls revision properties, mixed revisions, and external handling.
type CopyURLOptions struct {
	AllowMixedRevisions bool // Local moves only; mixed trees become copy plus delete.
	RevisionProperties  svn.Props
	PinExternals        bool
	IgnoreExternals     bool
}

// CopyURLWithOptions copies a repository node and can pin directory externals in the same commit.
func (client *Client) CopyURLWithOptions(ctx context.Context, repositoryURL, source, destination string, revision svn.Revnum, kind svn.NodeKind, options CopyURLOptions) (*ra.CommitInfo, error) {
	actions := []Action{{Kind: ActionCopy, Path: destination, Source: source, Revision: revision, NodeKind: kind}}
	if options.PinExternals && kind == svn.NodeDir {
		pinned, err := client.pinnedExternalActions(ctx, source, destination, revision)
		if err != nil {
			return nil, err
		}
		actions = append(actions, pinned...)
	}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: options.RevisionProperties, BaseRevision: svn.InvalidRevnum})
}

func (client *Client) pinnedExternalActions(ctx context.Context, source, destination string, revision svn.Revnum) ([]Action, error) {
	target, err := client.resolveTarget(ctx, source, InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: revision}})
	if err != nil {
		return nil, err
	}
	defer target.close()
	var actions []Action
	err = walkDiff(ctx, diffTree{}, diffTree{target, false}, svn.DepthInfinity, false, func(name string, _, node diffNode) error {
		value := node.properties[props.Externals]
		if node.kind != svn.NodeDir || len(value) == 0 {
			return nil
		}
		definingURL := target.url
		if name != "." {
			definingURL = joinRepositoryURL(definingURL, name)
		}
		pinned, pinDefinitionsErr := client.pinDefinitions(ctx, value, target.repositoryRoot, definingURL)
		if pinDefinitionsErr != nil || pinned == nil {
			return pinDefinitionsErr
		}
		propertyPath := destination
		if name != "." {
			propertyPath = path.Join(destination, name)
		}
		actions = append(actions, Action{Kind: ActionSetProperty, Path: propertyPath, PropertyName: props.Externals, PropertyValue: pinned, NodeKind: svn.NodeDir})
		return nil
	})
	return actions, err
}

// libsvn_client/copy.c:pin_externals_prop. A peg pins identity, not the operative revision.
func (client *Client) pinDefinitions(ctx context.Context, value []byte, root, defining string) ([]byte, error) {
	var out strings.Builder
	changed := false
	for _, line := range strings.Split(string(value), "\n") {
		defs, err := wc.ParseExternals(line)
		if err != nil {
			return nil, errctx.Wrap("parse external definition", err)
		}
		if len(defs) == 0 {
			continue
		}
		d := defs[0]
		if d.PegRevision.Kind != svn.RevisionUnspecified && d.PegRevision.Kind != svn.RevisionHead {
			if d.Legacy && d.OperativeRevision.Kind == svn.RevisionNumber {
				writePinnedExternal(&out, d, d.OperativeRevision.Number)
				continue
			}
			out.WriteString(strings.TrimSpace(line) + "\n")
			continue
		}
		rev, err := client.externalPinRevision(ctx, root, defining, d)
		if err != nil {
			return nil, err
		}
		changed = true
		writePinnedExternal(&out, d, rev)
	}
	if !changed {
		return nil, nil
	}
	return []byte(out.String()), nil
}

func (client *Client) externalPinRevision(ctx context.Context, root, defining string, d wc.ExternalDefinition) (svn.Revnum, error) {
	if root == "" {
		return checkedOutExternal(ctx, filepath.Join(defining, filepath.FromSlash(d.LocalPath)))
	}
	u, err := resolveExportExternalURL(root, defining, d.URL)
	if err != nil {
		return 0, err
	}
	session, _, err := ra.Open(ctx, u, client.Callbacks)
	if err != nil {
		return 0, errctx.Wrap("open external repository", err)
	}
	defer func() { _ = session.Close() }()
	rev, err := session.LatestRevision(ctx)
	return rev, errctx.Wrap("read external HEAD revision", err)
}

func writePinnedExternal(out *strings.Builder, d wc.ExternalDefinition, rev svn.Revnum) {
	if d.Legacy {
		fmt.Fprintf(out, "%s -r%d %s\n", quoteExternalField(d.LocalPath), rev, quoteExternalField(d.URL))
		return
	}
	if d.OperativeRevision.Kind != svn.RevisionUnspecified && d.OperativeRevision.Kind != svn.RevisionHead {
		fmt.Fprintf(out, "-r%s ", d.OperativeRevision.String())
	}
	fmt.Fprintf(out, "%s %s\n", quoteExternalField(fmt.Sprintf("%s@%d", d.URL, rev)), quoteExternalField(d.LocalPath))
}

func checkedOutExternal(ctx context.Context, p string) (svn.Revnum, error) {
	fail := func(reason string) error {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot pin external '%s': %s", p, reason))
	}
	db, err := wc.Open(ctx, p, wc.Options{})
	if err != nil {
		return 0, errctx.Wrap("open external working copy", err)
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, p)
	if err != nil || !info.FileExternal && info.Path != db.RootPath() {
		return 0, fail("not checked out")
	}
	if info.FileExternal {
		return info.Revision, nil
	}
	err = db.Status(ctx, p, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
		if s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored {
			return nil
		}
		if s.Switched {
			return fail("switched subtree")
		}
		if s.NodeStatus != wc.StatusNormal || s.PropertyStatus != wc.StatusNormal || s.Conflicted {
			return fail("local modifications")
		}
		if s.Revision != info.Revision {
			return fail("mixed-revision working copy")
		}
		return nil
	})
	return info.Revision, errctx.Wrap("check external status", err)
}

func (client *Client) workingPins(ctx context.Context, src, dst string) ([]Action, error) {
	db, err := wc.Open(ctx, src, wc.Options{})
	if err != nil {
		return nil, errctx.Wrap("open working copy for pinning", err)
	}
	defer func() { _ = db.Close() }()
	base, err := filepath.Abs(src)
	if err != nil {
		return nil, errctx.Wrap("resolve working copy source", err)
	}
	var actions []Action
	walkErr := db.WalkInfo(ctx, src, svn.DepthInfinity, func(info *wc.Info) error {
		value := info.WorkingProperties[props.Externals]
		if info.Kind != svn.NodeDir || info.Schedule == wc.ScheduleDelete || len(value) == 0 {
			return nil
		}
		pinned, err := client.pinDefinitions(ctx, value, "", info.Path)
		if err != nil || pinned == nil {
			return err
		}
		rel, err := filepath.Rel(base, info.Path)
		if err != nil {
			return errctx.Wrap("resolve external property path", err)
		}
		actions = append(actions, Action{Kind: ActionSetProperty, Path: path.Join(dst, filepath.ToSlash(rel)), PropertyName: props.Externals, PropertyValue: pinned, NodeKind: svn.NodeDir})
		return nil
	})
	return actions, errctx.Wrap("walk working copy externals", walkErr)
}

func quoteExternalField(value string) string {
	if !strings.ContainsAny(value, " \t\r\n\"'") {
		return value
	}
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

// MoveURL copies a node with history and deletes its source in one revision.
func (client *Client) MoveURL(ctx context.Context, repositoryURL, source, destination string, revision svn.Revnum, kind svn.NodeKind, revprops svn.Props) (*ra.CommitInfo, error) {
	actions := []Action{{Kind: ActionDelete, Path: source, Revision: revision}, {Kind: ActionCopy, Path: destination, Source: source, Revision: revision, NodeKind: kind}}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: revprops, BaseRevision: revision})
}
