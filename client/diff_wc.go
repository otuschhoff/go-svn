package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// libsvn_client/diff.c:785-980. The server describes BASE -> URL. Only the
// reconstructed URL side is compared with disk, never used as a delta base.
type wcDiff struct {
	db        *wc.Database
	pending   map[string]*wc.Status
	children  map[string][]string
	deleted   map[string]bool
	additions []string
	replaced  map[string]*wc.Info // BASE of the nodes that a copy replaces
	local     bool
	copied    bool // the target itself is a copy
}

func workingDiff(ctx context.Context, repo, work *resolvedTarget, display string, reverse, local bool, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	info := work.workingInfo
	id, err := repo.session.UUID(ctx)
	if err != nil {
		return err
	}
	if id != info.RepositoryUUID || !svnpath.URIIsAncestor(info.RepositoryRoot, repo.url) {
		return svn.ErrRAIllegalURL
	}
	w := &wcDiff{db: work.workingCopy, pending: make(map[string]*wc.Status), children: make(map[string][]string), deleted: make(map[string]bool), replaced: make(map[string]*wc.Info), local: local, copied: info.Copied}
	o.workingCopy = true
	o.tempDir = filepath.Join(w.db.RootPath(), ".svn", "tmp")
	e := &diffEditor{wc: w, reverse: reverse, directory: info.Kind == svn.NodeDir, display: filepath.Clean(strings.TrimSuffix(display, "@")), r1: repo.revision, r2: svn.InvalidRevnum, options: o, text: !o.PropertiesOnly || summary != nil, summary: summary, out: diffWriter{ctx, out}, files: make(map[*os.File]bool)}
	defer e.cleanup()
	if reverse {
		e.r1, e.r2 = e.r2, e.r1
	}
	anchor := work.url
	if !e.directory || info.Copied {
		anchor, e.target = svnpath.URISplit(work.url)
		if info.Copied {
			e.target = filepath.Base(info.Path)
		}
	}
	e.gitBase, _ = svnpath.URISkipAncestor(info.RepositoryRoot, anchor)
	label := svnpath.URIJoin(anchor, e.target)
	if e.directory {
		e.gitBase = path.Join(e.gitBase, e.target)
	} else {
		label = w.fileLabel(ctx, info, label)
	}
	if !local {
		e.labels(repo.url, label)
	}
	err = w.db.Status(ctx, info.Path, wc.StatusOptions{Depth: o.Depth, Verbose: true, IncludeHiddenDeletes: true}, func(s *wc.Status) error {
		return w.add(ctx, info.Path, e.target, s)
	})
	if err != nil {
		return err
	}
	if local {
		return e.CloseEdit(ctx)
	}
	if err = work.session.Reparent(ctx, anchor); err != nil {
		return err
	}
	return e.reportWorking(ctx, repo, work)
}

// fileLabel returns the URL of a file below its working parent, or label without one.
func (w *wcDiff) fileLabel(ctx context.Context, info *wc.Info, label string) string {
	parent, err := w.db.Info(ctx, filepath.Dir(info.Path))
	if err != nil {
		return label
	}
	return svnpath.URIJoin(parent.URL, filepath.Base(info.Path))
}

// add records the status of a node to compare. target names the node at root.
func (w *wcDiff) add(ctx context.Context, root, target string, s *wc.Status) error {
	if s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusExternal {
		return nil
	}
	rel, err := filepath.Rel(root, s.Path)
	if err != nil {
		return fmt.Errorf("diff path: %w", err)
	}
	name := target
	if rel != "." {
		name = path.Join(name, filepath.ToSlash(rel))
	}
	if s.NodeStatus == wc.StatusAdded || s.Copied {
		if err := w.findReplaced(ctx, name, s); err != nil {
			return err
		}
	}
	w.pending[name] = s
	if name != "" {
		parent := svnpath.RelpathDirname(name)
		w.children[parent] = append(w.children[parent], name)
	}
	return nil
}

// findReplaced looks for a BASE node that a local add or copy covers inside a
// replaced directory, or that a copy replaces.
func (w *wcDiff) findReplaced(ctx context.Context, name string, s *wc.Status) error {
	base, err := w.db.BaseInfo(ctx, s.Path)
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && base.Presence != wc.PresenceNormal {
		return nil
	}
	if err != nil {
		return err
	}
	if !s.Copied {
		s.NodeStatus, s.Revision = wc.StatusReplaced, base.Revision
		return nil
	}
	if w.copied && !w.local {
		return nil // the server compares with the copy source
	}
	w.replaced[name] = base
	if s.NodeStatus == wc.StatusDeleted {
		return nil
	}
	info, err := w.db.Info(ctx, s.Path)
	if err != nil {
		return err
	}
	s.NodeStatus, s.Revision = wc.StatusReplaced, info.CopyFromRevision
	return nil
}

// reportWorking asks the server for the changes from the working copy to repo.
func (e *diffEditor) reportWorking(ctx context.Context, repo, work *resolvedTarget) error {
	info, o := work.workingInfo, e.options
	// diff.c:929-943: unknown respects the WC's ambient sparse depths.
	depth := o.Depth
	if depth == svn.DepthInfinity {
		depth = svn.DepthUnknown
	}
	ignore := !o.ancestry()
	report, err := work.session.DoDiff(ctx, repo.revision, e.target, depth, ignore, e.text, repo.url, delta.Cancel(ctx, e))
	if err != nil {
		return err
	}
	if !info.Copied {
		return e.wc.db.Crawl(ctx, info.Path, o.Depth, report)
	}
	rev := info.CopyFromRevision
	if ignore {
		rev = 0
	}
	if err = report.SetPath(ctx, "", rev, info.Depth, false, ""); err == nil {
		err = report.LinkPath(ctx, e.target, work.url, rev, info.Depth, false, "")
	}
	if err != nil {
		_ = editcleanup.AbortReport(ctx, report)
		return err
	}
	return report.FinishReport(ctx)
}

func (w *wcDiff) base(ctx context.Context, name string, dst io.Writer) (svn.Props, error) {
	status := w.pending[name]
	if status == nil {
		return nil, svn.ErrWCPathNotFound
	}
	read := w.db.Info
	if !status.Copied && (status.NodeStatus == wc.StatusReplaced || !w.local) {
		read = w.db.BaseInfo
	}
	return w.readBase(ctx, status.Path, read, dst)
}

// reported reads the node that the server's delta is based on: BASE, even if a
// copy replaces it, or the copy source if the target itself is a copy.
func (w *wcDiff) reported(ctx context.Context, name string, dst io.Writer) (svn.Props, error) {
	status := w.pending[name]
	if status == nil || w.local || w.copied {
		return w.base(ctx, name, dst)
	}
	return w.readBase(ctx, status.Path, w.db.BaseInfo, dst)
}

func (w *wcDiff) readBase(ctx context.Context, local string, read func(context.Context, string) (*wc.Info, error), dst io.Writer) (svn.Props, error) {
	info, err := read(ctx, local)
	if err != nil {
		return nil, err
	}
	if dst != nil {
		if info.Checksum == nil {
			return nil, svn.ErrWCPathNotFound
		}
		reader, err := w.db.OpenPristine(ctx, *info.Checksum)
		if err != nil {
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		if _, err = io.Copy(diffWriter{ctx, dst}, reader); err != nil {
			return nil, err
		}
	}
	// An incomplete directory is reported start-empty, so its property list is sent in full.
	if info.Kind == svn.NodeDir && info.Presence == wc.PresenceIncomplete && !w.local {
		return nil, nil
	}
	return info.BaseProperties, nil
}

// libsvn_wc/diff_editor.c:578-919,1788-1926,2363-2385. Children visited
// by the report have already been consumed when their parent closes.
func (e *diffEditor) localChildren(ctx context.Context, parent string) error {
	w := e.wc
	for _, name := range w.children[parent] {
		s := w.pending[name]
		if s == nil {
			continue
		}
		if w.deleted[parent] {
			w.deleted[name] = true
		}
		if e.replacesTree(name) {
			if err := e.deleteReplaced(ctx, name); err != nil {
				return err
			}
		}
		if err := e.localChildren(ctx, name); err != nil {
			return err
		}
		if err := e.localNode(ctx, name); err != nil {
			return err
		}
	}
	delete(w.children, parent)
	return ctx.Err()
}

func (e *diffEditor) localNode(ctx context.Context, name string) error {
	w := e.wc
	s := w.pending[name]
	if s == nil {
		return nil
	}
	if e.unreported(name, s) {
		delete(w.pending, name)
		return nil
	}
	if w.replaced[name] != nil && !w.deleted[name] {
		return e.replacedNode(ctx, name)
	}
	if s.NodeStatus == wc.StatusDeleted && s.Copied && (w.local || !w.copied) {
		delete(w.pending, name) // Deleted from a copy: neither BASE nor the working copy has it.
		return nil
	}
	missing := w.missing(name, s)
	copyBase := missing && s.Copied && !e.reverse && e.summary == nil && !e.options.ShowCopiesAsAdds
	if missing && !copyBase {
		return e.compareWorking(ctx, name, diffNode{}, false)
	}
	remote, err := e.unchangedNode(ctx, name, s, copyBase)
	if errors.Is(err, svn.ErrWCPathNotFound) && s.NodeStatus == wc.StatusDeleted && s.Copied {
		delete(w.pending, name)
		return nil
	}
	if err != nil {
		return err
	}
	return e.compareWorking(ctx, name, remote, copyBase)
}

// missing reports whether BASE or the reported tree lacks the node.
func (w *wcDiff) missing(name string, s *wc.Status) bool {
	return w.deleted[name] || s.NodeStatus == wc.StatusAdded || s.Copied && s.NodeStatus != wc.StatusDeleted
}

// unreported reports whether a node that the server did not mention has no difference.
func (e *diffEditor) unreported(name string, s *wc.Status) bool {
	return e.options.baseOnly && !e.wc.deleted[name] || s.TreeConflicted && s.NodeStatus == wc.StatusMissing ||
		!e.wc.missing(name, s) && s.NodeStatus == wc.StatusNormal && s.PropertyStatus == wc.StatusNormal
}

// replacedNode compares a copy with the BASE node that it replaces.
func (e *diffEditor) replacedNode(ctx context.Context, name string) error {
	w := e.wc
	s, base := w.pending[name], w.replaced[name]
	if s == nil || base == nil {
		return nil
	}
	if s.Kind == svn.NodeDir && s.NodeStatus != wc.StatusDeleted && s.PropertyStatus == wc.StatusNormal && !e.replacesTree(name) {
		delete(w.pending, name) // svn ignores the properties of the copy source
		return nil
	}
	remote := diffNode{kind: base.Kind}
	var content bytes.Buffer
	var dst io.Writer
	if remote.kind == svn.NodeFile && e.text {
		dst = &content
	}
	var err error
	if remote.properties, err = w.readBase(ctx, s.Path, w.db.BaseInfo, dst); err != nil {
		return err
	}
	remote.content = content.Bytes()
	node := *e
	if w.local {
		node.setOldRevision(base.Revision)
	}
	if s.NodeStatus == wc.StatusDeleted {
		delete(w.pending, name)
		if e.options.excludes(s) {
			return nil
		}
		return node.emit(ctx, name, remote, diffNode{}, true)
	}
	return node.compareWorking(ctx, name, remote, false)
}

// replacesTree reports whether name is deleted and added instead of modified.
func (e *diffEditor) replacesTree(name string) bool {
	base, pending := e.wc.replaced[name], e.wc.pending[name]
	return base != nil && pending != nil && !e.options.baseOnly && (e.options.ancestry() || base.Kind != pending.Kind)
}

// deleteReplaced reports the deletion of a replaced tree before its addition.
func (e *diffEditor) deleteReplaced(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w := e.wc
	for _, child := range w.children[name] {
		if err := e.deleteReplaced(ctx, child); err != nil {
			return err
		}
	}
	s := w.pending[name]
	if s == nil || w.deleted[name] || w.replaced[name] == nil && s.NodeStatus != wc.StatusDeleted {
		return nil
	}
	return e.localNode(ctx, name)
}

// unchangedNode returns the base of a node that the server did not mention, or
// an empty node for a replacement without one.
func (e *diffEditor) unchangedNode(ctx context.Context, name string, s *wc.Status, copyBase bool) (diffNode, error) {
	remote := diffNode{kind: s.Kind}
	if s.NodeStatus == wc.StatusReplaced && !copyBase {
		base, err := e.wc.db.BaseInfo(ctx, s.Path)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return diffNode{}, nil
		}
		if err != nil {
			return diffNode{}, err
		}
		remote.kind = base.Kind
	}
	var err error
	remote.properties, remote.content, err = e.readBase(ctx, name, remote.kind)
	return remote, err
}

func (e *diffEditor) readBase(ctx context.Context, name string, kind svn.NodeKind) (svn.Props, []byte, error) {
	var buf bytes.Buffer
	var dst io.Writer
	if kind == svn.NodeFile && e.text {
		dst = &buf
	}
	p, err := e.wc.base(ctx, name, dst)
	return p, buf.Bytes(), err
}

// ancestry reports whether a replacement is a deletion and an addition.
func (o DiffOptions) ancestry() bool {
	return o.Git || o.ShowCopiesAsAdds || o.NoticeAncestry
}

// excludes reports whether a changelist filter rejects the node.
func (o DiffOptions) excludes(s *wc.Status) bool {
	return len(o.Changelists) > 0 && (s == nil || !slices.Contains(o.Changelists, s.Changelist))
}

func (e *diffEditor) compareWorking(ctx context.Context, name string, remote diffNode, copyBase bool) error {
	w := e.wc
	s := w.pending[name]
	if e.options.excludes(s) {
		delete(w.pending, name)
		return nil
	}
	// A directory replacement implicitly removes the entire reported subtree.
	if name != "" && w.deleted[svnpath.RelpathDirname(name)] {
		w.deleted[name] = true
	}
	// With ancestry enabled a replacement is two independent changes.
	ancestry := e.options.ancestry()
	if !copyBase && w.isReplacement(s, name, remote, ancestry) {
		if err := e.emit(ctx, name, remote, diffNode{}, true); err != nil {
			return err
		}
		if e.postponeAddition(name, s, ancestry) {
			return nil
		}
		remote = diffNode{}
	}
	defer delete(w.pending, name)
	disk, err := e.workingNode(ctx, name, s, remote, copyBase)
	if err != nil || remote.kind == svn.NodeNone && disk.kind == svn.NodeNone {
		return err
	}
	node := *e
	node.useRevision(name, s, copyBase)
	return node.emit(ctx, name, remote, disk, remote.incomingText || !bytes.Equal(remote.content, disk.content))
}

// postponeAddition reports whether the working side of a replacement is emitted later.
func (e *diffEditor) postponeAddition(name string, s *wc.Status, ancestry bool) bool {
	w := e.wc
	if ancestry && !w.local && !e.reverse && !s.Copied && s.NodeStatus == wc.StatusReplaced && s.Kind == svn.NodeFile {
		// Emit all deletions before re-adding files in a replaced tree (diff.c).
		w.deleted[name] = true
		w.additions = append(w.additions, name)
		return true
	}
	if w.deleted[name] || s.Copied {
		// Let localNode replay the WC side with its own copy source and revision.
		w.deleted[name] = true
		return true
	}
	return false
}

// isReplacement reports whether the node differs from remote by a deletion and an addition.
func (w *wcDiff) isReplacement(s *wc.Status, name string, remote diffNode, ancestry bool) bool {
	if s == nil || remote.kind == svn.NodeNone {
		return false
	}
	if s.NodeStatus == wc.StatusReplaced && remote.kind != s.Kind {
		return true
	}
	return ancestry && (s.NodeStatus == wc.StatusReplaced || w.deleted[name] || s.Copied || s.NodeStatus == wc.StatusAdded)
}

// workingNode returns the working side of a comparison, empty if there is none.
func (e *diffEditor) workingNode(ctx context.Context, name string, s *wc.Status, remote diffNode, copyBase bool) (diffNode, error) {
	w := e.wc
	switch {
	case s == nil:
	case w.local && (s.NodeStatus == wc.StatusMissing || s.NodeStatus == wc.StatusObstructed):
		info, err := w.db.Info(ctx, s.Path)
		if err != nil {
			return diffNode{}, err
		}
		remote.properties = info.WorkingProperties
		return remote, nil
	case e.options.baseOnly && s.NodeStatus != wc.StatusAdded && (s.NodeStatus != wc.StatusDeleted || w.deleted[name]):
		info, err := w.db.BaseInfo(ctx, s.Path)
		if err != nil {
			return diffNode{}, err
		}
		disk := diffNode{kind: info.Kind}
		disk.properties, disk.content, err = e.readBase(ctx, name, info.Kind)
		return disk, err
	case !e.options.baseOnly && s.NodeStatus != wc.StatusDeleted && s.NodeStatus != wc.StatusMissing:
		info, err := w.db.Info(ctx, s.Path)
		if err != nil {
			return diffNode{}, err
		}
		return e.diskNode(ctx, info, copyBase)
	}
	return diffNode{}, nil
}

func (e *diffEditor) diskNode(ctx context.Context, info *wc.Info, copyBase bool) (diffNode, error) {
	disk := diffNode{kind: info.Kind, properties: info.WorkingProperties, copied: copyBase, moved: copyBase && info.MovedFrom != "", copyFromPath: info.CopyFromPath}
	if copyBase {
		disk.copyFromPath = strings.TrimPrefix(info.CopyFromPath, "/")
	}
	if disk.kind != svn.NodeFile || !e.text {
		return disk, nil
	}
	p := info.WorkingProperties
	if len(e.options.ExternalDiff) > 0 && len(p[props.Keywords]) == 0 && len(p[props.EOLStyle]) == 0 && len(p[props.Special]) == 0 {
		disk.workingPath = info.Path
	}
	var err error
	disk.content, err = canonicalDiffWorking(ctx, info)
	return disk, err
}

// useRevision labels the working side, or the base of a local comparison, with
// the revision of the node.
func (e *diffEditor) useRevision(name string, s *wc.Status, copyBase bool) {
	if s == nil {
		return
	}
	next := &e.r2
	if e.reverse {
		next = &e.r1
	}
	unmodified := s.NodeStatus == wc.StatusNormal || e.options.baseOnly && s.NodeStatus == wc.StatusModified
	if e.wc.deleted[name] && !s.Copied && unmodified && s.Kind == svn.NodeFile {
		*next = s.Revision
	}
	if copyBase || e.wc.local && e.wc.replaced[name] == nil {
		e.setOldRevision(s.Revision)
	}
}

func (e *diffEditor) setOldRevision(revision svn.Revnum) {
	if e.reverse {
		e.r2 = revision
	} else {
		e.r1 = revision
	}
}
