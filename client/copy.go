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
	defer session.Close()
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
	var actions []Action
	localPaths := make(map[string]string)
	if parents {
		p := destination
		if !child {
			p = svnpath.RelpathDirname(p)
		}
		for ; p != ""; p = svnpath.RelpathDirname(p) {
			actions = append(actions, Action{Kind: ActionMkdir, Path: p, AllowExisting: true})
		}
	}
	seen := map[string]bool{}
	for _, src := range sources {
		raw, peg, err := SplitPegTarget(src)
		if err != nil {
			return nil, err
		}
		remote := svnpath.IsURL(raw)
		if move && (!remote || revision.Kind != svn.RevisionUnspecified || peg.Kind != svn.RevisionUnspecified) {
			return nil, svn.ErrIllegalTarget
		}
		dst := destination
		if child {
			name := svnpath.URIBasename(raw)
			if !remote {
				abs, err := filepath.Abs(raw)
				if err != nil {
					return nil, err
				}
				name = filepath.Base(abs)
			}
			if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
				return nil, svn.ErrBadFilename
			}
			dst = path.Join(dst, name)
		}
		if child && kind == svn.NodeDir {
			existing, err := session.CheckPath(ctx, dst, head)
			if err != nil {
				return nil, err
			}
			if existing != svn.NodeNone {
				return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("Path '/%s' already exists", dst))
			}
		}
		if seen[dst] {
			return nil, svn.ErrClientDuplicateCommitURL
		}
		seen[dst] = true
		rev := revision
		if rev.Kind == svn.RevisionUnspecified {
			rev = peg
		}
		if !remote && (rev.Kind == svn.RevisionUnspecified || rev.Kind == svn.RevisionWorking) {
			changes, workingCopyActionsErr := workingCopyActions(ctx, session, root, raw, dst)
			if workingCopyActionsErr != nil {
				return nil, workingCopyActionsErr
			}
			for _, change := range changes {
				rel, _ := svnpath.RelpathSkipAncestor(dst, change.Path)
				localPaths[change.Path] = filepath.Join(raw, filepath.FromSlash(rel))
			}
			actions = append(actions, changes...)
			if opts.PinExternals {
				pins, err := client.workingPins(ctx, raw, dst)
				if err != nil {
					return nil, err
				}
				actions = append(actions, pins...)
			}
			continue
		}
		// A historical source can be absent at HEAD; don't query today's lock.
		target, err := client.resolveTarget(ctx, src, InfoOptions{Revision: rev})
		if err != nil {
			return nil, err
		}
		if u := redirectedURL(target.session); u != "" {
			target.close()
			return nil, svn.NewError(svn.ErrRASessionURLMismatch, fmt.Sprintf("Repository moved permanently to '%s'", u))
		}
		kind, err := target.session.CheckPath(ctx, target.path, target.revision)
		var catalog map[string]mergeinfo.Mergeinfo
		if err == nil && kind != svn.NodeNone && target.repositoryRoot == root {
			// Ask the source itself: its parent may not be readable.
			catalog, err = target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, false)
		}
		target.close()
		if err != nil {
			return nil, err
		}
		if kind == svn.NodeNone {
			return nil, fmt.Errorf("%w: %s", svn.ErrFSNotFound, src)
		}
		if target.repositoryRoot != root {
			return nil, svn.ErrRAReposRootURLMismatch
		}
		if move {
			source, err := repositoryActionPath(root, target.url)
			if err != nil {
				return nil, err
			}
			if source == "" || dst == source || strings.HasPrefix(dst, source+"/") {
				return nil, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into its own child '%s'", raw, joinRepositoryURL(root, destination)))
			}
			actions = append(actions, Action{Kind: ActionDelete, Path: source, Revision: head})
		}
		actions = append(actions, Action{Kind: ActionCopy, Path: dst, Source: target.url, Revision: target.revision, NodeKind: kind})
		// libsvn_client/copy.c:1501. A repository copy preserves source
		// inheritance even when its new parent has different mergeinfo.
		for _, info := range catalog {
			actions = append(actions, Action{Kind: ActionSetProperty, Path: dst, PropertyName: props.Mergeinfo, PropertyValue: []byte(mergeinfo.String(info)), NodeKind: kind})
		}
		if opts.PinExternals && kind == svn.NodeDir {
			pinned, err := client.pinnedExternalActions(ctx, target.url, dst, target.revision)
			if err != nil {
				return nil, err
			}
			actions = append(actions, pinned...)
		}
	}
	return client.mucc(ctx, root, actions, MuccOptions{RevisionProperties: opts.RevisionProperties, BaseRevision: head}, localPaths)
}

func workingCopyActions(ctx context.Context, session ra.Session, root, src, dst string) ([]Action, error) {
	db, err := wc.Open(ctx, src, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer db.Close()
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
	var actions []Action
	dirs := map[string]*wc.Info{}
	err = db.Status(ctx, src, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true, IncludeNotPresent: true}, func(st *wc.Status) error {
		switch st.NodeStatus {
		case wc.StatusUnversioned, wc.StatusIgnored, wc.StatusExternal:
			return nil
		case wc.StatusMissing, wc.StatusIncomplete, wc.StatusObstructed:
			return fmt.Errorf("%w: %s", svn.ErrWCPathNotFound, st.Path)
		}
		if st.Conflicted {
			return svn.ErrWCFoundConflict
		}
		if st.FileExternal && st.RelativePath != top.RelativePath {
			return nil
		}
		rel := st.RelativePath
		parent := dirs[svnpath.RelpathDirname(rel)]
		first := rel == top.RelativePath
		if !first && parent == nil {
			return nil
		}
		name := path.Join(dst, strings.TrimPrefix(strings.TrimPrefix(rel, top.RelativePath), "/"))
		info, err := db.Info(ctx, st.Path)
		if err != nil {
			return err
		}
		// A mixed-revision or switched child may not exist in the parent's snapshot.
		separate := first || st.Switched || st.NodeStatus == wc.StatusAdded || st.NodeStatus == wc.StatusReplaced || st.NodeStatus == wc.StatusDeleted || info.Revision != parent.Revision
		if separate && !first && parent.Revision.IsValid() {
			old, err := session.CheckPath(ctx, path.Join(parent.RepositoryPath, path.Base(rel)), parent.Revision)
			if err != nil {
				return err
			}
			if old != svn.NodeNone {
				actions = append(actions, Action{Kind: ActionDelete, Path: name, Revision: svn.InvalidRevnum})
			}
		}
		if st.NodeStatus == wc.StatusDeleted {
			return nil
		}
		if info.Kind == svn.NodeDir {
			dirs[rel] = info
		}
		if separate {
			if info.Revision.IsValid() {
				actions = append(actions, Action{Kind: ActionCopy, Path: name, Source: info.URL, Revision: info.Revision, NodeKind: info.Kind})
			} else if info.Kind == svn.NodeDir {
				actions = append(actions, Action{Kind: ActionMkdir, Path: name})
			}
		}
		if info.Kind == svn.NodeFile && (!info.Revision.IsValid() || st.TextStatus == wc.StatusModified) {
			data, err := canonicalDiffWorking(info)
			if err != nil {
				return err
			}
			actions = append(actions, Action{Kind: ActionPut, Path: name, Content: data, NodeKind: svn.NodeFile, RequireNew: !info.Revision.IsValid()})
		}
		for key, value := range info.WorkingProperties {
			if old, ok := info.BaseProperties[key]; !ok || !bytes.Equal(old, value) || !info.Revision.IsValid() {
				actions = append(actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, PropertyValue: value, NodeKind: info.Kind})
			}
		}
		if info.Revision.IsValid() {
			for key := range info.BaseProperties {
				if _, ok := info.WorkingProperties[key]; !ok {
					actions = append(actions, Action{Kind: ActionSetProperty, Path: name, PropertyName: key, NodeKind: info.Kind})
				}
			}
		}
		return nil
	})
	return actions, err
}
