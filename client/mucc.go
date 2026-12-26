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
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// ActionKind is the type of an Action.
type ActionKind uint8

// The kinds of Action that Client.Mucc accepts.
const (
	ActionMkdir ActionKind = iota + 1
	ActionPut
	ActionDelete
	ActionCopy
	ActionSetProperty
)

// Action is one repository change of Client.Mucc.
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
	report        func() // runs when the editor has added the node
}

// MuccOptions controls Client.Mucc.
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

var errCommitMissingRevInfo = errors.New("commit completed without revision information")

// Mucc applies several repository changes in one commit.
func (client *Client) Mucc(ctx context.Context, repositoryURL string, actions []Action, options MuccOptions) (*ra.CommitInfo, error) {
	return client.mucc(ctx, repositoryURL, actions, options, nil)
}

func (client *Client) mucc(ctx context.Context, repositoryURL string, actions []Action, options MuccOptions, localPaths map[string]string) (*ra.CommitInfo, error) {
	return client.muccWithSession(ctx, nil, repositoryURL, actions, options, localPaths)
}

func (client *Client) muccWithSession(ctx context.Context, session ra.Session, repositoryURL string, actions []Action, options MuccOptions, localPaths map[string]string) (*ra.CommitInfo, error) {
	if len(actions) == 0 {
		return nil, svn.NewError(svn.ErrIncorrectParams, "no repository actions")
	}
	if session == nil {
		opened, openErr := client.openEditorSession(ctx, repositoryURL, actions[0].Path)
		if openErr != nil {
			return nil, openErr
		}
		defer func() { _ = opened.Close() }()
		session = opened
	} else if u := redirectedURL(session); u != "" {
		return nil, svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u))
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return nil, err
	}
	base := options.BaseRevision
	if !base.IsValid() {
		base, err = session.LatestRevision(ctx)
		if err != nil {
			return nil, err
		}
	}
	grouped, err := groupMuccActions(root, actions)
	if err != nil {
		return nil, err
	}
	if kindErr := findMuccKinds(ctx, session, base, grouped); kindErr != nil {
		return nil, kindErr
	}
	var committed *ra.CommitInfo
	editor, err := session.GetCommitEditor(ctx, options.RevisionProperties, options.LockTokens, options.KeepLocks, func(info *ra.CommitInfo) error {
		if info == nil {
			return errCommitMissingRevInfo
		}
		copied := *info
		committed = &copied
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := driveMucc(ctx, editor, base, grouped, func() { client.notifyCopied(actions, localPaths) }); err != nil {
		return nil, err
	}
	if committed == nil {
		return nil, errCommitMissingRevInfo
	}
	client.notifyMucc(actions, localPaths, committed.Revision)
	return committed, nil
}

func groupMuccActions(root string, actions []Action) (map[string]*muccNode, error) {
	grouped := make(map[string]*muccNode, len(actions))
	for _, action := range actions {
		name, err := repositoryActionPath(root, action.Path)
		if err != nil {
			return nil, err
		}
		action.Path = name
		if action.Kind == ActionCopy && (action.Source == "" || !action.Revision.IsValid()) {
			return nil, svn.NewError(svn.ErrIncorrectParams, "copy requires source and revision")
		}
		if grouped[name] == nil {
			grouped[name] = &muccNode{}
		}
		grouped[name].actions = append(grouped[name].actions, action)
	}
	return grouped, nil
}

func findMuccKinds(ctx context.Context, session ra.Session, base svn.Revnum, grouped map[string]*muccNode) error {
	for _, name := range sortedMuccPaths(grouped) {
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		node := grouped[name]
		kind, err := session.CheckPath(ctx, name, base)
		if err != nil {
			return err
		}
		node.kind = kind
		node.assumeKind()
	}
	return nil
}

// assumeKind takes the kind of a missing node from its actions. A child of a
// copied directory may exist only in the editor's transaction.
func (node *muccNode) assumeKind() {
	if node.kind != svn.NodeNone || node.actions[0].Kind == ActionMkdir || node.actions[0].RequireNew {
		return
	}
	for _, action := range node.actions {
		if (action.Kind == ActionSetProperty || action.Kind == ActionPut) && action.NodeKind != svn.NodeNone {
			node.kind = action.NodeKind
			return
		}
	}
}

func driveMucc(ctx context.Context, editor delta.Editor, base svn.Revnum, grouped map[string]*muccNode, finalizing func()) error {
	directory, err := editor.OpenRoot(ctx, base)
	if err == nil && grouped[""] != nil {
		err = changeMuccRoot(ctx, directory, grouped[""].actions)
		delete(grouped, "")
	}
	if err == nil {
		err = delta.PathDriver(ctx, directory, sortedMuccPaths(grouped), base, func(ctx context.Context, parent delta.DirEditor, name string) (delta.DirEditor, error) {
			return driveMuccNode(ctx, parent, name, base, grouped[name])
		})
	}
	if err == nil {
		err = directory.Close(ctx)
	}
	if err != nil {
		_ = editcleanup.Abort(ctx, editor)
		return err
	}
	if finalizing != nil {
		finalizing()
	}
	return editor.CloseEdit(ctx)
}

func changeMuccRoot(ctx context.Context, directory delta.DirEditor, actions []Action) error {
	for _, action := range actions {
		if action.Kind != ActionSetProperty {
			return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unsupported repository-root action %d", action.Kind))
		}
		if err := directory.ChangeProp(ctx, action.PropertyName, action.PropertyValue); err != nil {
			return err
		}
	}
	return nil
}

// notifyCopied reports the nodes copied from a working copy and that the transaction is about to be committed.
func (client *Client) notifyCopied(actions []Action, localPaths map[string]string) {
	for i, action := range actions {
		local, ok := localPaths[action.Path]
		if !ok {
			continue
		}
		// A WC copy reports one source path even for delete/add replacements.
		if action.Kind == ActionPut {
			client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Path: local, Revision: svn.InvalidRevnum})
		}
		if i == 0 || actions[i-1].Path != action.Path {
			replaced := i+1 < len(actions) && actions[i+1].Path == action.Path
			client.notify(notify.Notify{Action: copiedNotifyAction(action, replaced), Path: local, Copied: true, Revision: svn.InvalidRevnum})
		}
	}
	client.notify(notify.Notify{Action: notify.ActionCommitFinalizing})
}

// reportAdded returns a function that announces a local node when the editor has added it.
func (client *Client) reportAdded(filename string, kind svn.NodeKind, mimeType string) func() {
	return func() {
		if local, err := filepath.Abs(filename); err == nil {
			filename = local
		}
		client.notify(notify.Notify{Action: notify.ActionCommitAdded, Path: filename, Kind: kind, Revision: svn.InvalidRevnum, MimeType: mimeType})
	}
}

// notifyMucc reports the committed nodes that notifyCopied did not.
func (client *Client) notifyMucc(actions []Action, localPaths map[string]string, revision svn.Revnum) {
	for i, action := range actions {
		if _, ok := localPaths[action.Path]; ok || action.report != nil {
			continue
		}
		repeated := i > 0 && actions[i-1].Path == action.Path
		// A copied node's inherited mergeinfo is part of the add.
		if repeated && action.Kind == ActionSetProperty && action.PropertyName == props.Mergeinfo && actions[i-1].Kind == ActionCopy {
			continue
		}
		client.notify(notify.Notify{Action: muccNotifyAction(action.Kind), Path: action.Path, Kind: action.NodeKind, Revision: revision})
	}
	client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Revision: revision})
}

func muccNotifyAction(kind ActionKind) notify.Action {
	switch kind {
	case ActionMkdir, ActionCopy:
		return notify.ActionCommitAdded
	case ActionDelete:
		return notify.ActionCommitDeleted
	case ActionPut, ActionSetProperty:
	}
	return notify.ActionCommitModified
}

func copiedNotifyAction(action Action, replaced bool) notify.Action {
	switch {
	case action.Kind == ActionDelete && replaced:
		return notify.ActionCommitReplaced
	case action.Kind == ActionDelete:
		return notify.ActionCommitDeleted
	case action.Kind == ActionSetProperty || action.Kind == ActionPut && !action.RequireNew:
		return notify.ActionCommitModified
	default:
		return notify.ActionCommitCopied
	}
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
		return "", fmt.Errorf("parse action URL: %w", err)
	}
	repository, err := url.Parse(root)
	if err != nil || parsed.Scheme != repository.Scheme || parsed.Host != repository.Host {
		return "", svn.NewError(svn.ErrRAIllegalURL, value)
	}
	rootPath := strings.TrimSuffix(repository.Path, "/")
	if parsed.Path != rootPath && !strings.HasPrefix(parsed.Path, rootPath+"/") {
		return "", svn.NewError(svn.ErrRAIllegalURL, value)
	}
	return strings.TrimPrefix(strings.TrimPrefix(parsed.Path, rootPath), "/"), nil
}

func sortedMuccPaths(nodes map[string]*muccNode) []string {
	paths := make([]string, 0, len(nodes))
	for name := range nodes {
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return paths
}

type muccNodeDriver struct {
	parent    delta.DirEditor
	name      string
	base      svn.Revnum
	kind      svn.NodeKind
	directory delta.DirEditor
	file      delta.FileEditor
}

func driveMuccNode(ctx context.Context, parent delta.DirEditor, name string, base svn.Revnum, node *muccNode) (delta.DirEditor, error) {
	if node == nil {
		return parent.OpenDirectory(ctx, name, base)
	}
	driver := &muccNodeDriver{parent: parent, name: name, base: base, kind: node.kind}
	for _, action := range node.actions {
		if err := driver.apply(ctx, action); err != nil {
			return nil, err
		}
	}
	if driver.file != nil {
		return nil, driver.file.Close(ctx, nil)
	}
	return driver.directory, nil
}

func (d *muccNodeDriver) apply(ctx context.Context, action Action) error {
	switch action.Kind {
	case ActionMkdir:
		return d.mkdir(ctx, action)
	case ActionPut:
		return d.put(ctx, action)
	case ActionDelete:
		if d.directory != nil || d.file != nil {
			return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("delete must precede other actions for %s", d.name))
		}
		d.kind = svn.NodeNone
		return d.parent.DeleteEntry(ctx, d.name, action.Revision)
	case ActionCopy:
		var err error
		source := &delta.CopySource{Path: action.Source, Rev: action.Revision}
		if action.NodeKind == svn.NodeDir {
			d.directory, err = d.parent.AddDirectory(ctx, d.name, source)
		} else {
			d.file, err = d.parent.AddFile(ctx, d.name, source)
		}
		return err
	case ActionSetProperty:
		return d.setProperty(ctx, action)
	default:
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unknown repository action %d", action.Kind))
	}
}

func (d *muccNodeDriver) mkdir(ctx context.Context, action Action) error {
	if d.directory != nil || d.file != nil {
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("duplicate add for %s", d.name))
	}
	var err error
	switch {
	case d.kind == svn.NodeDir && action.AllowExisting:
		d.directory, err = d.parent.OpenDirectory(ctx, d.name, d.base)
	case d.kind != svn.NodeNone:
		err = svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("File already exists: path '/%s'", d.name))
	default:
		d.directory, err = d.parent.AddDirectory(ctx, d.name, nil)
	}
	if err == nil && action.report != nil {
		action.report()
	}
	return err
}

func (d *muccNodeDriver) put(ctx context.Context, action Action) error {
	if d.file != nil {
		return sendMuccActionContent(ctx, d.file, action)
	}
	if action.RequireNew && d.kind != svn.NodeNone {
		return svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("%s already exists", d.name))
	}
	var err error
	if d.kind == svn.NodeFile {
		d.file, err = d.parent.OpenFile(ctx, d.name, d.base)
	} else {
		d.file, err = d.parent.AddFile(ctx, d.name, nil)
	}
	if err != nil {
		return err
	}
	if action.report != nil {
		action.report()
	}
	return sendMuccActionContent(ctx, d.file, action)
}

func (d *muccNodeDriver) setProperty(ctx context.Context, action Action) error {
	if d.directory == nil && d.file == nil {
		var err error
		switch d.kind {
		case svn.NodeDir:
			d.directory, err = d.parent.OpenDirectory(ctx, d.name, d.base)
		case svn.NodeFile:
			d.file, err = d.parent.OpenFile(ctx, d.name, d.base)
		case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
			err = svn.NewError(svn.ErrFSNotFound, d.name)
		}
		if err != nil {
			return err
		}
	}
	if d.directory != nil {
		return d.directory.ChangeProp(ctx, action.PropertyName, action.PropertyValue)
	}
	return d.file.ChangeProp(ctx, action.PropertyName, action.PropertyValue)
}

func sendMuccActionContent(ctx context.Context, file delta.FileEditor, action Action) error {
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

// MkdirURL creates repository directories in one commit.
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
	return client.resolveCommitURL(ctx, value, false)
}

func (client *Client) resolveCommitURL(ctx context.Context, value string, mustExist bool) (string, string, svn.Revnum, error) {
	value = svnpath.URICanonicalize(value)
	session, err := client.openEditorSession(ctx, value, "")
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	defer func() { _ = session.Close() }()
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	rel, err := repositoryActionPath(root, value)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	rev, err := session.LatestRevision(ctx)
	if err != nil || !mustExist {
		return root, rel, rev, err
	}
	kind, err := session.CheckPath(ctx, "", rev)
	if err == nil && kind == svn.NodeNone {
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("URL '%s' does not exist", value))
	}
	return root, rel, rev, err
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
		return nil, svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u))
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
		root, name, rev, err := client.resolveCommitURL(ctx, target, true)
		if err != nil {
			return err
		}
		if name == "" {
			return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' not within a repository", target))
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

// DeleteURL deletes repository paths in one commit.
func (client *Client) DeleteURL(ctx context.Context, repositoryURL string, paths []string, revision svn.Revnum, revprops svn.Props) (*ra.CommitInfo, error) {
	actions := make([]Action, len(paths))
	for index, name := range paths {
		actions[index] = Action{Kind: ActionDelete, Path: name, Revision: revision}
	}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: revprops, BaseRevision: revision})
}

// CopyURL copies a path within the repository in one commit.
func (client *Client) CopyURL(ctx context.Context, repositoryURL, source, destination string, revision svn.Revnum, kind svn.NodeKind, revprops svn.Props) (*ra.CommitInfo, error) {
	return client.CopyURLWithOptions(ctx, repositoryURL, source, destination, revision, kind, CopyURLOptions{RevisionProperties: revprops})
}

// CopyURLOptions controls copies in the repository.
type CopyURLOptions struct {
	AllowMixedRevisions bool // Local moves only; mixed trees become copy plus delete.
	RevisionProperties  svn.Props
	PinExternals        bool
	IgnoreExternals     bool
}

// CopyURLWithOptions is CopyURL with options.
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
	err = walkDiff(ctx, diffTree{}, diffTree{resolvedTarget: target}, walkOptions{depth: svn.DepthInfinity, dirsOnly: true}, func(name string, _, node diffNode) error {
		value := node.properties[props.Externals]
		if node.kind != svn.NodeDir || len(value) == 0 {
			return nil
		}
		definingURL := target.url
		if name != "." {
			definingURL = joinRepositoryURL(definingURL, name)
		}
		pinned, pinErr := client.pinDefinitions(ctx, value, target.repositoryRoot, definingURL)
		if pinErr != nil || pinned == nil {
			return pinErr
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
	for line := range strings.SplitSeq(string(value), "\n") {
		defs, err := wc.ParseExternals(line)
		if err != nil {
			return nil, err
		}
		if len(defs) == 0 {
			continue
		}
		d := defs[0]
		if d.PegRevision.Kind != svn.RevisionUnspecified && d.PegRevision.Kind != svn.RevisionHead {
			if d.Legacy && d.OperativeRevision.Kind == svn.RevisionNumber {
				line = pinnedDefinition(d, d.OperativeRevision.Number)
			}
			out.WriteString(strings.TrimSpace(line) + "\n")
			continue
		}
		rev, err := client.pinnedRevision(ctx, d, root, defining)
		if err != nil {
			return nil, err
		}
		changed = true
		out.WriteString(pinnedDefinition(d, rev))
	}
	if !changed {
		return nil, nil
	}
	return []byte(out.String()), nil
}

func (client *Client) pinnedRevision(ctx context.Context, d wc.ExternalDefinition, root, defining string) (svn.Revnum, error) {
	if root == "" {
		return checkedOutExternal(ctx, filepath.Join(defining, filepath.FromSlash(d.LocalPath)))
	}
	u, err := resolveExportExternalURL(root, defining, d.URL)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	session, _, err := ra.Open(ctx, u, client.Callbacks)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = session.Close() }()
	return session.LatestRevision(ctx)
}

func pinnedDefinition(d wc.ExternalDefinition, rev svn.Revnum) string {
	if d.Legacy {
		return fmt.Sprintf("%s -r%d %s\n", quoteExternalField(d.LocalPath), rev, quoteExternalField(d.URL))
	}
	operative := ""
	if d.OperativeRevision.Kind != svn.RevisionUnspecified && d.OperativeRevision.Kind != svn.RevisionHead {
		operative = fmt.Sprintf("-r%s ", d.OperativeRevision.String())
	}
	return fmt.Sprintf("%s%s %s\n", operative, quoteExternalField(fmt.Sprintf("%s@%d", d.URL, rev)), quoteExternalField(d.LocalPath))
}

func checkedOutExternal(ctx context.Context, p string) (svn.Revnum, error) {
	fail := func(reason string) error {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot pin external '%s': %s", p, reason))
	}
	db, err := wc.Open(ctx, p, wc.Options{})
	if err != nil {
		return 0, err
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
	return info.Revision, err
}

func (client *Client) workingPins(ctx context.Context, src, dst string) ([]Action, error) {
	db, err := wc.Open(ctx, src, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	base, err := filepath.Abs(src)
	if err != nil {
		return nil, fmt.Errorf("resolve copy source: %w", err)
	}
	var actions []Action
	err = db.WalkInfo(ctx, src, svn.DepthInfinity, func(info *wc.Info) error {
		value := info.WorkingProperties[props.Externals]
		if info.Kind != svn.NodeDir || info.Schedule == wc.ScheduleDelete || len(value) == 0 {
			return nil
		}
		pinned, pinErr := client.pinDefinitions(ctx, value, "", info.Path)
		if pinErr != nil || pinned == nil {
			return pinErr
		}
		rel, relErr := filepath.Rel(base, info.Path)
		if relErr != nil {
			return fmt.Errorf("pinned external path: %w", relErr)
		}
		actions = append(actions, Action{Kind: ActionSetProperty, Path: path.Join(dst, filepath.ToSlash(rel)), PropertyName: props.Externals, PropertyValue: pinned, NodeKind: svn.NodeDir})
		return nil
	})
	return actions, err
}

func quoteExternalField(value string) string {
	if !strings.ContainsAny(value, " \t\r\n\"'") {
		return value
	}
	return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
}

// MoveURL moves a path within the repository in one commit.
func (client *Client) MoveURL(ctx context.Context, repositoryURL, source, destination string, revision svn.Revnum, kind svn.NodeKind, revprops svn.Props) (*ra.CommitInfo, error) {
	actions := []Action{{Kind: ActionDelete, Path: source, Revision: revision}, {Kind: ActionCopy, Path: destination, Source: source, Revision: revision, NodeKind: kind}}
	return client.Mucc(ctx, repositoryURL, actions, MuccOptions{RevisionProperties: revprops, BaseRevision: revision})
}
