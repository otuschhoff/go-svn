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
		return err
	}
	if id != info.RepositoryUUID || !svnpath.URIIsAncestor(info.RepositoryRoot, repo.url) {
		return svn.ErrRAIllegalURL
	}
	w := &wcDiff{db: work.workingCopy, pending: make(map[string]*wc.Status), children: make(map[string][]string), deleted: make(map[string]bool), local: local}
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
	if !e.directory && !local {
		if parent, infoErr := w.db.Info(ctx, filepath.Dir(info.Path)); infoErr == nil {
			label = svnpath.URIJoin(parent.URL, filepath.Base(info.Path))
		}
	}
	if !local {
		e.labels(repo.url, label)
	}
	err = w.db.Status(ctx, info.Path, wc.StatusOptions{Depth: o.Depth, Verbose: true, IncludeHiddenDeletes: true}, func(s *wc.Status) error {
		switch s.NodeStatus {
		case wc.StatusUnversioned, wc.StatusIgnored, wc.StatusExternal:
			return nil
		}
		rel, err := filepath.Rel(info.Path, s.Path)
		if err != nil {
			return err
		}
		name := e.target
		if rel != "." {
			name = path.Join(name, filepath.ToSlash(rel))
		}
		// A local add can cover a delete inside a replaced directory.
		if s.NodeStatus == wc.StatusAdded && !s.Copied {
			if base, err := w.db.BaseInfo(ctx, s.Path); err == nil && base.Presence == wc.PresenceNormal {
				s.NodeStatus, s.Revision = wc.StatusReplaced, base.Revision
			} else if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
				return err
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
	})
	if err != nil {
		return err
	}
	if local {
		return e.CloseEdit(ctx)
	}
	if err := work.session.Reparent(ctx, anchor); err != nil {
		return err
	}
	// diff.c:929-943: unknown respects the WC's ambient sparse depths.
	depth := o.Depth
	if depth == svn.DepthInfinity {
		depth = svn.DepthUnknown
	}
	ignore := !o.Git && !o.ShowCopiesAsAdds && !o.NoticeAncestry
	report, err := work.session.DoDiff(ctx, repo.revision, e.target, depth, ignore, e.text, repo.url, delta.Cancel(ctx, e))
	if err != nil {
		return err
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
			return err
		}
		return report.FinishReport(ctx)
	}
	return w.db.Crawl(ctx, info.Path, o.Depth, report)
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
			return nil, err
		}
		defer reader.Close()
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
	if e.options.baseOnly && !w.deleted[name] || s.TreeConflicted && s.NodeStatus == wc.StatusMissing {
		delete(w.pending, name)
		return nil
	}
	missing := w.deleted[name] || s.NodeStatus == wc.StatusAdded || s.Copied && s.NodeStatus != wc.StatusDeleted
	if !missing && s.NodeStatus == wc.StatusNormal && s.PropertyStatus == wc.StatusNormal {
		delete(w.pending, name)
		return nil
	}
	var remote diffNode
	copyBase := missing && s.Copied && !e.reverse && e.summary == nil && !e.options.ShowCopiesAsAdds
	if !missing || copyBase {
		remote.kind = s.Kind
		var buf bytes.Buffer
		var dst io.Writer
		if s.NodeStatus == wc.StatusReplaced && !copyBase {
			base, err := w.db.BaseInfo(ctx, s.Path)
			if errors.Is(err, svn.ErrWCPathNotFound) {
				return e.compareWorking(ctx, name, diffNode{}, false)
			}
			if err != nil {
				return err
			}
			remote.kind = base.Kind
		}
		if remote.kind == svn.NodeFile && e.text {
			dst = &buf
		}
		p, err := w.base(ctx, name, dst)
		if errors.Is(err, svn.ErrWCPathNotFound) && s.NodeStatus == wc.StatusDeleted && s.Copied {
			delete(w.pending, name)
			return nil
		}
		if err != nil {
			return err
		}
		remote.content = buf.Bytes()
		remote.properties = p
	}
	return e.compareWorking(ctx, name, remote, copyBase)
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
	// With ancestry enabled a replacement is two independent changes.
	ancestry := e.options.Git || e.options.ShowCopiesAsAdds || e.options.NoticeAncestry
	if s != nil && remote.kind != svn.NodeNone && !copyBase && (s.NodeStatus == wc.StatusReplaced && (remote.kind != s.Kind || ancestry) || ancestry && (w.deleted[name] || s.Copied || s.NodeStatus == wc.StatusAdded)) {
		if err := e.emit(ctx, name, remote, diffNode{}, true); err != nil {
			return err
		}
		if ancestry && !w.local && !e.reverse && !s.Copied && s.NodeStatus == wc.StatusReplaced && s.Kind == svn.NodeFile {
			// Emit all deletions before re-adding files in a replaced tree (diff.c).
			w.deleted[name] = true
			w.additions = append(w.additions, name)
			return nil
		}
		if w.deleted[name] || s.Copied {
			// Let localNode replay the WC side with its own copy source and revision.
			w.deleted[name] = true
			return nil
		}
		remote = diffNode{}
	}
	defer delete(w.pending, name)
	var disk diffNode
	switch {
	case s != nil && w.local && (s.NodeStatus == wc.StatusMissing || s.NodeStatus == wc.StatusObstructed):
		info, err := w.db.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		disk = remote
		disk.properties = info.WorkingProperties
	case s != nil && e.options.baseOnly && s.NodeStatus != wc.StatusAdded && (s.NodeStatus != wc.StatusDeleted || w.deleted[name]):
		info, err := w.db.BaseInfo(ctx, s.Path)
		if err != nil {
			return err
		}
		disk.kind = info.Kind
		var buf bytes.Buffer
		var dst io.Writer
		if disk.kind == svn.NodeFile && e.text {
			dst = &buf
		}
		disk.properties, err = w.base(ctx, name, dst)
		if err != nil {
			return err
		}
		disk.content = buf.Bytes()
	case s != nil && !e.options.baseOnly && s.NodeStatus != wc.StatusDeleted && s.NodeStatus != wc.StatusMissing:
		info, err := w.db.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		disk = diffNode{kind: info.Kind, properties: info.WorkingProperties, copied: copyBase, moved: copyBase && info.MovedFrom != "", copyFromPath: info.CopyFromPath}
		if disk.kind == svn.NodeFile && e.text {
			if len(e.options.ExternalDiff) > 0 && len(info.WorkingProperties["svn:keywords"]) == 0 && len(info.WorkingProperties["svn:eol-style"]) == 0 && len(info.WorkingProperties["svn:special"]) == 0 {
				disk.workingPath = info.Path
			}
			disk.content, err = canonicalDiffWorking(info)
			if err != nil {
				return err
			}
		}
		if copyBase {
			disk.copyFromPath = strings.TrimPrefix(info.CopyFromPath, "/")
		}
	}
	if remote.kind == svn.NodeNone && disk.kind == svn.NodeNone {
		return nil
	}
	node := *e
	if s != nil && w.deleted[name] && !s.Copied && (s.NodeStatus == wc.StatusNormal || e.options.baseOnly && s.NodeStatus == wc.StatusModified) && s.Kind == svn.NodeFile {
		if e.reverse {
			node.r1 = s.Revision
		} else {
			node.r2 = s.Revision
		}
	}
	if s != nil && (w.local || copyBase) {
		if e.reverse {
			node.r2 = s.Revision
		} else {
			node.r1 = s.Revision
		}
	}
	return node.emit(ctx, name, remote, disk, remote.incomingText || !bytes.Equal(remote.content, disk.content))
}
