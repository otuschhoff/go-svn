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
	if len(actions) == 0 {
		return nil, svn.NewError(svn.ErrIncorrectParams, "no repository actions")
	}
	session, err := client.openEditorSession(ctx, repositoryURL, actions[0].Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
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
	grouped := make(map[string]*muccNode, len(actions))
	for _, action := range actions {
		name, err := repositoryActionPath(root, action.Path)
		if err != nil {
			return nil, err
		}
		action.Path = name
		if action.Kind == ActionCopy {
			if action.Source == "" || !action.Revision.IsValid() {
				return nil, svn.NewError(svn.ErrIncorrectParams, "copy requires source and revision")
			}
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
		node.kind, err = session.CheckPath(ctx, name, base)
		if err != nil {
			return nil, err
		}
		// A child of a copied directory may exist only in the editor's transaction.
		if node.kind == svn.NodeNone && node.actions[0].Kind != ActionMkdir && !node.actions[0].RequireNew {
			for _, action := range node.actions {
				if (action.Kind == ActionSetProperty || action.Kind == ActionPut) && action.NodeKind != svn.NodeNone {
					node.kind = action.NodeKind
					break
				}
			}
		}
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
	directory, err := editor.OpenRoot(ctx, base)
	if err == nil {
		if rootNode := grouped[""]; rootNode != nil {
			for _, action := range rootNode.actions {
				if action.Kind != ActionSetProperty {
					err = svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unsupported repository-root action %d", action.Kind))
					break
				}
				if err = directory.ChangeProp(ctx, action.PropertyName, action.PropertyValue); err != nil {
					break
				}
			}
			delete(grouped, "")
		}
	}
	if err == nil {
		err = delta.PathDriver(ctx, directory, sortedMuccPaths(grouped), base, func(ctx context.Context, parent delta.DirEditor, name string) (delta.DirEditor, error) {
			return driveMuccNode(ctx, parent, name, base, grouped[name])
		})
	}
	if err == nil {
		err = directory.Close(ctx)
	}
	if err == nil {
		err = editor.CloseEdit(ctx)
	} else {
		_ = editor.AbortEdit(context.WithoutCancel(ctx))
	}
	if err != nil {
		return nil, err
	}
	if committed == nil {
		return nil, errCommitMissingRevInfo
	}
	for i, action := range actions {
		if local, ok := localPaths[action.Path]; ok {
			// A WC copy reports one source path even for delete/add replacements.
			if action.Kind == ActionPut {
				client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Path: local, Revision: svn.InvalidRevnum})
			}
			if i > 0 && actions[i-1].Path == action.Path {
				continue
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
			client.notify(notify.Notify{Action: kind, Path: local, Copied: true, Revision: committed.Revision})
			continue
		}
		// A copied node's inherited mergeinfo is part of the add.
		if i > 0 && action.Kind == ActionSetProperty && action.PropertyName == props.Mergeinfo && actions[i-1].Kind == ActionCopy && actions[i-1].Path == action.Path {
			continue
		}
		notifyAction := notify.ActionCommitModified
		switch action.Kind {
		case ActionMkdir, ActionCopy:
			notifyAction = notify.ActionCommitAdded
		case ActionDelete:
			notifyAction = notify.ActionCommitDeleted
		}
		client.notify(notify.Notify{Action: notifyAction, Path: action.Path, Kind: action.NodeKind, Revision: committed.Revision})
	}
	client.notify(notify.Notify{Action: notify.ActionCommitPostfixTxdelta, Revision: committed.Revision})
	return committed, nil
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
		return "", err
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

func driveMuccNode(ctx context.Context, parent delta.DirEditor, name string, base svn.Revnum, node *muccNode) (delta.DirEditor, error) {
	if node == nil {
		return parent.OpenDirectory(ctx, name, base)
	}
	var directory delta.DirEditor
	var file delta.FileEditor
	for _, action := range node.actions {
		switch action.Kind {
		case ActionMkdir:
			if directory != nil || file != nil {
				return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("duplicate add for %s", name))
			}
			var err error
			switch {
			case node.kind == svn.NodeDir && action.AllowExisting:
				directory, err = parent.OpenDirectory(ctx, name, base)
			case node.kind != svn.NodeNone:
				return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("File already exists: path '/%s'", name))
			default:
				directory, err = parent.AddDirectory(ctx, name, nil)
			}
			if err != nil {
				return nil, err
			}
		case ActionPut:
			if file == nil {
				var err error
				if action.RequireNew && node.kind != svn.NodeNone {
					return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("%s already exists", name))
				}
				if node.kind == svn.NodeFile {
					file, err = parent.OpenFile(ctx, name, base)
				} else {
					file, err = parent.AddFile(ctx, name, nil)
				}
				if err != nil {
					return nil, err
				}
			}
			if err := sendMuccActionContent(ctx, file, action); err != nil {
				return nil, err
			}
		case ActionDelete:
			if directory != nil || file != nil {
				return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("delete must precede other actions for %s", name))
			}
			if err := parent.DeleteEntry(ctx, name, action.Revision); err != nil {
				return nil, err
			}
			node.kind = svn.NodeNone
		case ActionCopy:
			source := &delta.CopySource{Path: action.Source, Rev: action.Revision}
			if action.NodeKind == svn.NodeDir {
				var err error
				directory, err = parent.AddDirectory(ctx, name, source)
				if err != nil {
					return nil, err
				}
			} else {
				var err error
				file, err = parent.AddFile(ctx, name, source)
				if err != nil {
					return nil, err
				}
			}
		case ActionSetProperty:
			if directory == nil && file == nil {
				var err error
				switch node.kind {
				case svn.NodeDir:
					directory, err = parent.OpenDirectory(ctx, name, base)
				case svn.NodeFile:
					file, err = parent.OpenFile(ctx, name, base)
				case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
					return nil, svn.NewError(svn.ErrFSNotFound, name)
				}
				if err != nil {
					return nil, err
				}
			}
			if directory != nil {
				if err := directory.ChangeProp(ctx, action.PropertyName, action.PropertyValue); err != nil {
					return nil, err
				}
			} else if err := file.ChangeProp(ctx, action.PropertyName, action.PropertyValue); err != nil {
				return nil, err
			}
		default:
			return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unknown repository action %d", action.Kind))
		}
	}
	if file != nil {
		if err := file.Close(ctx, nil); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return directory, nil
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
		root, name, rev, err := client.ResolveCommitURL(ctx, target)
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
	err = walkDiff(ctx, diffTree{}, diffTree{target, false}, svn.DepthInfinity, false, func(name string, _, node diffNode) error {
		value := node.properties[props.Externals]
		if node.kind != svn.NodeDir || len(value) == 0 {
			return nil
		}
		definingURL := target.url
		if name != "." {
			definingURL = joinRepositoryURL(definingURL, name)
		}
		pinned, err := client.pinDefinitions(ctx, value, target.repositoryRoot, definingURL)
		if err != nil || pinned == nil {
			return err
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
			return nil, err
		}
		if len(defs) == 0 {
			continue
		}
		d := defs[0]
		if d.PegRevision.Kind != svn.RevisionUnspecified && d.PegRevision.Kind != svn.RevisionHead {
			if d.Legacy && d.OperativeRevision.Kind == svn.RevisionNumber {
				fmt.Fprintf(&out, "%s -r%d %s\n", quoteExternalField(d.LocalPath), d.OperativeRevision.Number, quoteExternalField(d.URL))
			} else {
				out.WriteString(strings.TrimSpace(line) + "\n")
			}
			continue
		}
		var rev svn.Revnum
		if root != "" {
			u, err := resolveExportExternalURL(root, defining, d.URL)
			if err != nil {
				return nil, err
			}
			session, _, err := ra.Open(ctx, u, client.Callbacks)
			if err != nil {
				return nil, err
			}
			rev, err = session.LatestRevision(ctx)
			_ = session.Close()
			if err != nil {
				return nil, err
			}
		} else {
			rev, err = checkedOutExternal(ctx, filepath.Join(defining, filepath.FromSlash(d.LocalPath)))
			if err != nil {
				return nil, err
			}
		}
		changed = true
		if d.Legacy {
			fmt.Fprintf(&out, "%s -r%d %s\n", quoteExternalField(d.LocalPath), rev, quoteExternalField(d.URL))
			continue
		}
		if d.OperativeRevision.Kind != svn.RevisionUnspecified && d.OperativeRevision.Kind != svn.RevisionHead {
			fmt.Fprintf(&out, "-r%s ", d.OperativeRevision.String())
		}
		fmt.Fprintf(&out, "%s %s\n", quoteExternalField(fmt.Sprintf("%s@%d", d.URL, rev)), quoteExternalField(d.LocalPath))
	}
	if !changed {
		return nil, nil
	}
	return []byte(out.String()), nil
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
		return nil, err
	}
	var actions []Action
	err = db.WalkInfo(ctx, src, svn.DepthInfinity, func(info *wc.Info) error {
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
			return err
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
