package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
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
	local     bool
}

func workingDiff(ctx context.Context, repo, work *resolvedTarget, display string, reverse, local bool, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	info := work.workingInfo
	id, err := repo.session.UUID(ctx)
	if err != nil {
		return errctx.Wrap("read working diff repository UUID", err)
	}
	if id != info.RepositoryUUID || !svnpath.URIIsAncestor(info.RepositoryRoot, repo.url) {
		return svn.ErrRAIllegalURL
	}
	w := &wcDiff{db: work.workingCopy, pending: make(map[string]*wc.Status), children: make(map[string][]string), deleted: make(map[string]bool), local: local}
	o.workingCopy = true
	o.tempDir = filepath.Join(w.db.RootPath(), ".svn", "tmp")
	e := &diffEditor{
		wc: w, reverse: reverse, directory: info.Kind == svn.NodeDir,
		display: filepath.Clean(strings.TrimSuffix(display, "@")),
		r1:      repo.revision, r2: svn.InvalidRevnum,
		out: diffWriter{ctx, out}, options: o, summary: summary,
		text: !o.PropertiesOnly || summary != nil, files: make(map[*os.File]bool),
	}
	defer e.cleanup()
	if reverse {
		e.r1, e.r2 = e.r2, e.r1
	}
	anchor := e.workingAnchor(ctx, repo.url, work)
	err = w.db.Status(ctx, info.Path, wc.StatusOptions{Depth: o.Depth, Verbose: true, IncludeHiddenDeletes: true}, func(s *wc.Status) error {
		return w.recordStatus(ctx, info.Path, e.target, s)
	})
	if err != nil {
		return errctx.Wrap("collect working diff status", err)
	}
	if local {
		return e.CloseEdit(ctx)
	}
	return e.reportWorkingDiff(ctx, repo, work, anchor)
}

func (e *diffEditor) workingAnchor(ctx context.Context, repoURL string, work *resolvedTarget) string {
	info := work.workingInfo
	anchor := work.url
	if !e.directory || info.Copied {
		anchor, e.target = svnpath.URISplit(work.url)
		if info.Copied {
			e.target = filepath.Base(info.Path)
		}
	}
	e.gitBase, _ = svnpath.URISkipAncestor(info.RepositoryRoot, anchor)
	label := svnpath.URIJoin(anchor, e.target)
	if !e.directory && !e.wc.local {
		if parent, infoErr := e.wc.db.Info(ctx, filepath.Dir(info.Path)); infoErr == nil {
			label = svnpath.URIJoin(parent.URL, filepath.Base(info.Path))
		}
	}
	if !e.wc.local {
		e.labels(repoURL, label)
	}
	return anchor
}

func (w *wcDiff) recordStatus(ctx context.Context, root, target string, s *wc.Status) error {
	if s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusExternal {
		return nil
	}
	rel, err := filepath.Rel(root, s.Path)
	if err != nil {
		return errctx.Wrap("relativize working diff path", err)
	}
	name := target
	if rel != "." {
		name = path.Join(name, filepath.ToSlash(rel))
	}
	// A local add can cover a delete inside a replaced directory.
	if s.NodeStatus == wc.StatusAdded && !s.Copied {
		if base, err := w.db.BaseInfo(ctx, s.Path); err == nil && base.Presence == wc.PresenceNormal {
			s.NodeStatus, s.Revision = wc.StatusReplaced, base.Revision
		} else if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return errctx.Wrap("look up replaced diff base", err)
		}
	}
	w.pending[name] = s
	if name != "" {
		parent := path.Dir(name)
		if parent == "." {
			parent = ""
		}
		w.children[parent] = append(w.children[parent], name)
	}
	return nil
}

func (e *diffEditor) reportWorkingDiff(ctx context.Context, repo, work *resolvedTarget, anchor string) error {
	info := work.workingInfo
	if err := work.session.Reparent(ctx, anchor); err != nil {
		return errctx.Wrap("anchor working diff", err)
	}
	// diff.c:929-943: unknown respects the WC's ambient sparse depths.
	depth := e.options.Depth
	if depth == svn.DepthInfinity {
		depth = svn.DepthUnknown
	}
	ignore := !e.options.diffAncestry()
	report, err := work.session.DoDiff(ctx, repo.revision, e.target, depth, ignore, e.text, repo.url, delta.Cancel(ctx, e))
	if err != nil {
		return errctx.Wrap("start working diff", err)
	}
	if info.Copied {
		rev := info.CopyFromRevision
		if ignore {
			rev = 0
		}
		if err = report.SetPath(ctx, "", rev, info.Depth, false, ""); err == nil {
			err = report.LinkPath(ctx, e.target, work.url, rev, info.Depth, false, "")
		}
		if err != nil {
			_ = report.AbortReport(ctx)
			return errctx.Wrap("report copied diff target", err)
		}
		return report.FinishReport(ctx) //nolint:wrapcheck // FinishReport forwards errors from the caller's summary callback.
	}
	return e.wc.db.Crawl(ctx, info.Path, e.options.Depth, report) //nolint:wrapcheck // Crawl finishes the report and forwards summary callback errors.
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
	info, err := read(ctx, status.Path)
	if err != nil {
		return nil, err
	}
	if dst != nil {
		if info.Checksum == nil {
			return nil, svn.ErrWCPathNotFound
		}
		reader, err := w.db.OpenPristine(ctx, *info.Checksum)
		if err != nil {
			return nil, errctx.Wrap("open diff pristine", err)
		}
		defer reader.Close()
		if _, err = io.Copy(diffWriter{ctx, dst}, reader); err != nil {
			return nil, errctx.Wrap("copy diff pristine", err)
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
		if err := e.localChildren(ctx, name); err != nil {
			return err
		}
		if err := e.localNode(ctx, name); err != nil {
			return err
		}
	}
	delete(w.children, parent)
	return errctx.Wrap("finish local diff children", ctx.Err())
}

func (e *diffEditor) localNode(ctx context.Context, name string) error {
	w := e.wc
	s := w.pending[name]
	if s == nil {
		return nil
	}
	if e.options.baseOnly && !w.deleted[name] || s.TreeConflicted && s.NodeStatus == wc.StatusMissing {
		delete(w.pending, name)
		return nil
	}
	missing := w.deleted[name] || s.NodeStatus == wc.StatusAdded || s.Copied && s.NodeStatus != wc.StatusDeleted
	if !missing && s.NodeStatus == wc.StatusNormal && s.PropertyStatus == wc.StatusNormal {
		delete(w.pending, name)
		return nil
	}
	copyBase := missing && s.Copied && !e.reverse && e.summary == nil && !e.options.ShowCopiesAsAdds
	if missing && !copyBase {
		return e.compareWorking(ctx, name, diffNode{}, false)
	}
	return e.compareBase(ctx, name, s, copyBase)
}

func (e *diffEditor) compareBase(ctx context.Context, name string, s *wc.Status, copyBase bool) error {
	kind := s.Kind
	if s.NodeStatus == wc.StatusReplaced && !copyBase {
		base, err := e.wc.db.BaseInfo(ctx, s.Path)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return e.compareWorking(ctx, name, diffNode{}, false)
		}
		if err != nil {
			return errctx.Wrap("read replaced diff node", err)
		}
		kind = base.Kind
	}
	remote, err := e.baseNode(ctx, name, kind)
	if errors.Is(err, svn.ErrWCPathNotFound) && s.NodeStatus == wc.StatusDeleted && s.Copied {
		delete(e.wc.pending, name)
		return nil
	}
	if err != nil {
		return err
	}
	return e.compareWorking(ctx, name, remote, copyBase)
}

func (e *diffEditor) baseNode(ctx context.Context, name string, kind svn.NodeKind) (diffNode, error) {
	var buf bytes.Buffer
	var dst io.Writer
	if kind == svn.NodeFile && e.text {
		dst = &buf
	}
	p, err := e.wc.base(ctx, name, dst)
	if err != nil {
		return diffNode{}, err
	}
	return diffNode{kind: kind, properties: p, content: buf.Bytes()}, nil
}

// With ancestry enabled a replacement is two independent changes.
func (e *diffEditor) splitReplacement(name string, s *wc.Status, kind svn.NodeKind, copyBase bool) bool {
	if s == nil || kind == svn.NodeNone || copyBase {
		return false
	}
	if s.NodeStatus == wc.StatusReplaced {
		return kind != s.Kind || e.options.diffAncestry()
	}
	return e.options.diffAncestry() && (e.wc.deleted[name] || s.Copied || s.NodeStatus == wc.StatusAdded)
}

func (e *diffEditor) deferAddition(name string, s *wc.Status) bool {
	w := e.wc
	if e.options.diffAncestry() && !w.local && !e.reverse && !s.Copied && s.NodeStatus == wc.StatusReplaced && s.Kind == svn.NodeFile {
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

func (e *diffEditor) compareWorking(ctx context.Context, name string, remote diffNode, copyBase bool) error {
	w := e.wc
	s := w.pending[name]
	if len(e.options.Changelists) > 0 && (s == nil || !slices.Contains(e.options.Changelists, s.Changelist)) {
		delete(w.pending, name)
		return nil
	}
	// A directory replacement implicitly removes the entire reported subtree.
	if name != "" && w.deleted[svnpath.RelpathDirname(name)] {
		w.deleted[name] = true
	}
	if e.splitReplacement(name, s, remote.kind, copyBase) {
		if err := e.emit(ctx, name, remote, diffNode{}, true); err != nil {
			return err
		}
		if e.deferAddition(name, s) {
			return nil
		}
		remote = diffNode{}
	}
	defer delete(w.pending, name)
	disk, err := e.workingNode(ctx, name, s, remote, copyBase)
	if err != nil {
		return err
	}
	if remote.kind == svn.NodeNone && disk.kind == svn.NodeNone {
		return nil
	}
	node := *e
	if s != nil {
		node.setWorkingRevisions(name, s, copyBase)
	}
	return node.emit(ctx, name, remote, disk, remote.incomingText || !bytes.Equal(remote.content, disk.content))
}

func (e *diffEditor) workingNode(ctx context.Context, name string, s *wc.Status, remote diffNode, copyBase bool) (diffNode, error) {
	if s == nil {
		return diffNode{}, nil
	}
	w := e.wc
	if w.local && (s.NodeStatus == wc.StatusMissing || s.NodeStatus == wc.StatusObstructed) {
		info, err := w.db.Info(ctx, s.Path)
		if err != nil {
			return diffNode{}, errctx.Wrap("read missing diff node properties", err)
		}
		remote.properties = info.WorkingProperties
		return remote, nil
	}
	if e.options.baseOnly {
		if s.NodeStatus == wc.StatusAdded || s.NodeStatus == wc.StatusDeleted && !w.deleted[name] {
			return diffNode{}, nil
		}
		info, err := w.db.BaseInfo(ctx, s.Path)
		if err != nil {
			return diffNode{}, errctx.Wrap("read pristine diff node", err)
		}
		return e.baseNode(ctx, name, info.Kind)
	}
	if s.NodeStatus == wc.StatusDeleted || s.NodeStatus == wc.StatusMissing {
		return diffNode{}, nil
	}
	return e.diskNode(ctx, s.Path, copyBase)
}

func (e *diffEditor) diskNode(ctx context.Context, path string, copyBase bool) (diffNode, error) {
	info, err := e.wc.db.Info(ctx, path)
	if err != nil {
		return diffNode{}, errctx.Wrap("read working diff node", err)
	}
	disk := diffNode{kind: info.Kind, properties: info.WorkingProperties, copied: copyBase, moved: copyBase && info.MovedFrom != "", copyFromPath: info.CopyFromPath}
	if disk.kind == svn.NodeFile && e.text {
		if len(e.options.ExternalDiff) > 0 && len(info.WorkingProperties["svn:keywords"]) == 0 && len(info.WorkingProperties["svn:eol-style"]) == 0 && len(info.WorkingProperties["svn:special"]) == 0 {
			disk.workingPath = info.Path
		}
		disk.content, err = canonicalDiffWorking(info)
		if err != nil {
			return diffNode{}, err
		}
	}
	if copyBase {
		disk.copyFromPath = strings.TrimPrefix(info.CopyFromPath, "/")
	}
	return disk, nil
}

func (e *diffEditor) setWorkingRevisions(name string, s *wc.Status, copyBase bool) {
	w := e.wc
	if w.deleted[name] && !s.Copied && (s.NodeStatus == wc.StatusNormal || e.options.baseOnly && s.NodeStatus == wc.StatusModified) && s.Kind == svn.NodeFile {
		if e.reverse {
			e.r1 = s.Revision
		} else {
			e.r2 = s.Revision
		}
	}
	if w.local || copyBase {
		if e.reverse {
			e.r2 = s.Revision
		} else {
			e.r1 = s.Revision
		}
	}
}
