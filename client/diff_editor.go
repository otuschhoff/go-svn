package client

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const maxDiffFileBytes = 256 << 20

type diffWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w diffWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.w.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// libsvn_client/diff.c:725-980. The report session is busy during callbacks;
// use the other resolved session at the repository root for pinned base reads.
func repositoryDiff(ctx context.Context, a, b *resolvedTarget, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	return driveRepositoryDiff(ctx, a, b, out, o, summary, nil)
}

func driveRepositoryDiff(ctx context.Context, a, b *resolvedTarget, out io.Writer, o DiffOptions, summary func(DiffSummary) error, merge *mergeDriver) error {
	root := a.repositoryRoot
	rel, ok := svnpath.URISkipAncestor(root, a.url)
	if !ok || !svnpath.URIIsAncestor(root, b.url) {
		return svn.ErrRAIllegalURL
	}
	id, err := commonRepository(ctx, a, b)
	if err != nil {
		return err
	}
	kind, right, err := diffKinds(ctx, a, b, merge != nil)
	if err != nil {
		return err
	}
	reverse := right == svn.NodeNone
	if reverse {
		a, b = b, a
	}
	if err = b.session.Reparent(ctx, root); err != nil {
		return err
	}
	e := &diffEditor{base: b.session, anchor: rel, r1: a.revision, r2: b.revision, out: diffWriter{ctx, out}, options: o, summary: summary, text: summary == nil && !o.PropertiesOnly, files: make(map[*os.File]bool)}
	defer e.cleanup()
	if merge != nil {
		local, mergeErr := e.startMerge(ctx, merge, a, b, id)
		if mergeErr != nil {
			return mergeErr
		}
		if local != kind {
			return merge.node(ctx, ".", diffNode{kind: kind}, diffNode{kind: right})
		}
	}
	e.reverse = reverse
	if reverse {
		e.r1, e.r2 = e.r2, e.r1
	}
	e.directory = kind != svn.NodeFile && right != svn.NodeFile
	e.display = o.display
	return e.report(ctx, a, b, kind != svn.NodeNone && right != svn.NodeNone)
}

// report asks the server for the changes from a to b. exists tells whether
// both are there.
func (e *diffEditor) report(ctx context.Context, a, b *resolvedTarget, exists bool) error {
	o, root := e.options, a.repositoryRoot
	ignore := !o.Git && !o.ShowCopiesAsAdds && !o.NoticeAncestry
	replaceable := o.NoticeAncestry && a.url != root && b.url != root
	if e.merge != nil {
		ignore, replaceable = e.merge.options.IgnoreAncestry, false
	}
	// diff.c: anchor above the target so a replacement can delete it.
	if !e.directory || !exists || replaceable {
		if err := e.anchorAbove(ctx, a, exists); err != nil {
			return err
		}
	}
	if !e.directory {
		e.gitBase = e.anchor
	}
	e.labels(a.url, b.url)
	report, err := a.session.DoDiff(ctx, b.revision, e.target, o.Depth, ignore, e.text, b.url, delta.Cancel(ctx, e))
	if err != nil {
		return err
	}
	paths := []reportedPath{{"", a.revision}}
	if e.merge != nil {
		paths = e.merge.reportedPaths(a.revision, b.revision)
	}
	for _, p := range paths {
		if err := report.SetPath(ctx, p.name, p.start, svn.DepthInfinity, false, ""); err != nil {
			_ = editcleanup.AbortReport(ctx, report)
			return err
		}
	}
	if err := report.FinishReport(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// commonRepository returns the UUID that both targets share.
func commonRepository(ctx context.Context, a, b *resolvedTarget) (string, error) {
	id, err := a.session.UUID(ctx)
	if err != nil {
		return "", err
	}
	other, err := b.session.UUID(ctx)
	if err != nil {
		return "", err
	}
	if id != other {
		return "", svn.ErrRAIllegalURL
	}
	return id, nil
}

// diffKinds returns the kinds of both targets, at least one of which exists.
func diffKinds(ctx context.Context, a, b *resolvedTarget, merging bool) (svn.NodeKind, svn.NodeKind, error) {
	left, err := a.session.CheckPath(ctx, "", a.revision)
	if err != nil {
		return svn.NodeNone, svn.NodeNone, err
	}
	right, err := b.session.CheckPath(ctx, "", b.revision)
	if err != nil {
		return svn.NodeNone, svn.NodeNone, err
	}
	switch {
	case merging && left == svn.NodeNone:
		rel, _ := svnpath.URISkipAncestor(a.repositoryRoot, a.url)
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("'/%s' path not found", rel))
	case merging && right == svn.NodeNone:
		rel, _ := svnpath.URISkipAncestor(b.repositoryRoot, b.url)
		err = svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("Target path '/%s' does not exist", rel))
	case merging && left != right:
		err = svn.ErrClientUnrelatedResources
	case !merging && a.url != b.url && a.revision == b.revision && (left == svn.NodeNone || right == svn.NodeNone):
		missing := a
		if right == svn.NodeNone {
			missing = b
		}
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("'%s' was not found in the repository at revision %d", missing.url, missing.revision))
	case left == svn.NodeNone && right == svn.NodeNone && a.url == b.url:
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("Diff target '%s' was not found in the repository at revisions '%d' and '%d'", a.url, a.revision, b.revision))
	case left == svn.NodeNone && right == svn.NodeNone:
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("Diff targets '%s' and '%s' were not found in the repository at revisions '%d' and '%d'", a.url, b.url, a.revision, b.revision))
	}
	return left, right, err
}

// startMerge connects the editor to a merge and returns the kind of the merge target.
func (e *diffEditor) startMerge(ctx context.Context, merge *mergeDriver, a, b *resolvedTarget, uuid string) (svn.NodeKind, error) {
	e.merge = merge
	if merge.options.RecordOnly {
		e.text = false
	}
	root := b.repositoryRoot
	right, ok := svnpath.URISkipAncestor(root, b.url)
	if !ok {
		return svn.NodeNone, svn.ErrRAIllegalURL
	}
	merge.base = e.base
	merge.left = mergeSourceVersion{Root: root, UUID: uuid, Path: e.anchor, Revision: a.revision}
	merge.right = mergeSourceVersion{Root: root, UUID: uuid, Path: right, Revision: b.revision}
	info, err := merge.db.Info(ctx, merge.root)
	if err != nil {
		return svn.NodeNone, err
	}
	return info.Kind, nil
}

// anchorAbove reports from the parent of the target. If the parent of an
// existing directory is not readable, it stays at the target.
func (e *diffEditor) anchorAbove(ctx context.Context, a *resolvedTarget, exists bool) error {
	anchor := e.anchor
	parent, target := svnpath.URISplit(a.url)
	e.target = target
	e.anchor, _ = svnpath.URISkipAncestor(a.repositoryRoot, parent)
	if err := a.session.Reparent(ctx, parent); err != nil {
		return err
	}
	if !e.directory || !exists {
		return nil
	}
	_, err := a.session.CheckPath(ctx, "", a.revision)
	if errors.Is(err, svn.ErrRADAVForbidden) || errors.Is(err, svn.ErrRANotAuthorized) {
		e.target, e.anchor = "", anchor
		return a.session.Reparent(ctx, a.url)
	}
	return err
}

type diffEditor struct {
	merge                            *mergeDriver
	wc                               *wcDiff
	base                             ra.Session
	reverse, directory               bool
	gitBase, leftSuffix, rightSuffix string
	anchor, target, display          string
	r1, r2                           svn.Revnum
	out                              io.Writer
	options                          DiffOptions
	summary                          func(DiffSummary) error
	text                             bool
	files                            map[*os.File]bool
}

// libsvn_client/diff_patch.c:191-239. Keep escapes in URL label suffixes.
func (e *diffEditor) labels(left, right string) {
	common := svnpath.URILongestAncestor(left, right)
	suffix := func(u string) string {
		rel, _ := svnpath.URISkipAncestor(common, u)
		if rel == "" {
			return ""
		}
		return "\t(.../" + svnpath.URIEncode(rel) + ")"
	}
	e.leftSuffix, e.rightSuffix = suffix(left), suffix(right)
	if e.reverse {
		e.leftSuffix, e.rightSuffix = e.rightSuffix, e.leftSuffix
	}
}

func (e *diffEditor) temp() (*os.File, error) {
	f, err := os.CreateTemp("", "svn-diff-*")
	if err != nil {
		return nil, fmt.Errorf("create diff temp file: %w", err)
	}
	e.files[f] = true
	return f, nil
}

func (e *diffEditor) release(f *os.File) {
	if f != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		delete(e.files, f)
	}
}

func (e *diffEditor) cleanup() {
	for f := range e.files {
		e.release(f)
	}
}
func (e *diffEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }
func (e *diffEditor) CloseEdit(ctx context.Context) error {
	if e.wc != nil {
		if err := e.localChildren(ctx, ""); err != nil {
			return err
		}
		if err := e.localNode(ctx, ""); err != nil {
			return err
		}
		for _, name := range e.wc.additions {
			if err := e.localNode(ctx, name); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
func (e *diffEditor) AbortEdit(context.Context) error { e.cleanup(); return nil }
func (e *diffEditor) OpenRoot(_ context.Context, base svn.Revnum) (delta.DirEditor, error) {
	return &diffDir{diffItem: diffItem{e: e, base: base}}, nil
}

// libsvn_client/repos_diff.c:319,509,620,879-1063. A file open alone does
// not signal a text change; a delta with no windows does.
type diffItem struct {
	e        *diffEditor
	name     string
	base     svn.Revnum
	added    bool
	changes  svn.Props
	copyFrom *delta.CopySource
}
type (
	diffDir  struct{ diffItem }
	diffFile struct {
		diffItem
		changed        bool
		source, result *os.File
		props          svn.Props
	}
)

func (d *diffDir) OpenDirectory(ctx context.Context, name string, base svn.Revnum) (delta.DirEditor, error) {
	if d.e.merge != nil && d.e.directory {
		dir := diffNode{kind: svn.NodeDir}
		if err := d.e.merge.node(ctx, name, dir, dir); err != nil {
			return nil, err
		}
	}
	return &diffDir{diffItem{e: d.e, name: name, base: base}}, nil
}

func (d *diffDir) AddDirectory(ctx context.Context, name string, c *delta.CopySource) (delta.DirEditor, error) {
	// Create parents before the editor visits children; properties arrive at Close.
	if d.e.merge != nil {
		if err := d.e.merge.node(ctx, name, diffNode{}, diffNode{kind: svn.NodeDir}); err != nil {
			return nil, err
		}
	}
	return &diffDir{diffItem{e: d.e, name: name, added: true, copyFrom: c}}, nil
}

func (d *diffDir) OpenFile(_ context.Context, name string, base svn.Revnum) (delta.FileEditor, error) {
	return &diffFile{diffItem: diffItem{e: d.e, name: name, base: base}}, nil
}

func (d *diffDir) AddFile(_ context.Context, name string, c *delta.CopySource) (delta.FileEditor, error) {
	return &diffFile{diffItem: diffItem{e: d.e, name: name, added: true, copyFrom: c}}, nil
}

func (d *diffDir) AbsentFile(ctx context.Context, name string) error {
	return d.AbsentDirectory(ctx, name)
}

func (d *diffDir) AbsentDirectory(ctx context.Context, name string) error {
	if m := d.e.merge; m != nil && d.e.directory {
		return m.node(ctx, name, diffNode{}, diffNode{})
	}
	return nil
}

func (n *diffItem) ChangeProp(_ context.Context, key string, v []byte) error {
	if svn.IsRegularProp(key) {
		if n.changes == nil {
			n.changes = make(svn.Props)
		}
		n.changes[key] = bytes.Clone(v)
	}
	return nil
}

func (n *diffItem) basePath() (string, svn.Revnum) {
	if n.copyFrom != nil {
		return strings.TrimPrefix(n.copyFrom.Path, "/"), n.copyFrom.Rev
	}
	// The subtrees of a merge target can start at other revisions.
	if n.e.merge != nil && n.base.IsValid() {
		return path.Join(n.e.anchor, n.name), n.base
	}
	return path.Join(n.e.anchor, n.name), n.e.r1
}

func (n *diffItem) finish(ctx context.Context, kind svn.NodeKind, p svn.Props, old, next []byte, changed bool) error {
	if n.e.wc == nil && !n.added && !changed && len(n.changes) == 0 {
		return nil
	}
	before := diffNode{kind: kind, properties: regularProps(p), content: old}
	after := diffNode{kind: kind, content: next, properties: make(svn.Props)}
	maps.Copy(after.properties, before.properties)
	for k, v := range n.changes {
		if v == nil {
			delete(after.properties, k)
		} else {
			after.properties[k] = v
		}
	}
	if n.added && n.e.merge != nil && kind == svn.NodeDir {
		before = diffNode{kind: kind}
		if len(after.properties) == 0 {
			return nil
		}
	} else if n.added {
		before = diffNode{}
	}
	if n.e.wc != nil {
		after.incomingText = changed
		return n.e.compareWorking(ctx, n.name, after, false)
	}
	return n.e.emit(ctx, n.name, before, after, changed)
}

func (d *diffDir) Close(ctx context.Context) error {
	if d.e.merge != nil {
		d.e.merge.flushDeletes(cmp.Or(d.name, "."))
	}
	if d.e.wc != nil {
		if err := d.e.localChildren(ctx, d.name); err != nil {
			return err
		}
	}
	if d.name == "" && d.e.target != "" || d.added && d.e.merge != nil && d.e.merge.closeShadowed(d.name) {
		return nil
	}
	p, err := d.baseProps(ctx)
	if err != nil {
		return err
	}
	return d.finish(ctx, svn.NodeDir, p, nil, nil, false)
}

func (d *diffDir) baseProps(ctx context.Context) (svn.Props, error) {
	if d.e.wc != nil {
		if d.added {
			return nil, nil
		}
		return d.e.wc.reported(ctx, d.name, nil)
	}
	if d.copyFrom == nil && (d.added || len(d.changes) == 0) {
		return nil, nil
	}
	name, r := d.basePath()
	_, _, p, err := d.e.base.GetDir(ctx, name, r, 0)
	return p, err
}

func (f *diffFile) load(ctx context.Context, w io.Writer) error {
	if f.added && f.copyFrom == nil {
		return nil
	}
	if f.e.wc != nil {
		var err error
		f.props, err = f.e.wc.reported(ctx, f.name, w)
		return err
	}
	name, r := f.basePath()
	_, p, err := f.e.base.GetFile(ctx, name, r, w, true)
	f.props = p
	return err
}

func (f *diffFile) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	f.changed = true
	if !f.e.text {
		return delta.WindowHandlerFunc(func(*delta.Window) error { return ctx.Err() }), nil
	}
	var err error
	f.source, err = f.e.temp()
	if err != nil {
		return nil, err
	}
	digest := md5.New()
	if err = f.load(ctx, diffWriter{ctx, io.MultiWriter(f.source, digest)}); err != nil {
		return nil, err
	}
	size, err := f.source.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, fmt.Errorf("measure diff temp file: %w", err)
	}
	if base != nil && !base.Equal(svn.Checksum{Kind: svn.ChecksumMD5, Digest: digest.Sum(nil)}) {
		return nil, svn.ErrChecksumMismatch
	}
	f.result, err = f.e.temp()
	if err != nil {
		return nil, err
	}
	var view, targetBuf []byte
	return delta.WindowHandlerFunc(func(w *delta.Window) error {
		if w == nil || ctx.Err() != nil {
			return ctx.Err()
		}
		if w.SourceOffset < 0 || w.SourceLength < 0 || w.SourceLength > delta.MaxWindowSize || w.TargetLength < 0 || w.TargetLength > delta.MaxWindowSize || w.SourceOffset > size-int64(w.SourceLength) {
			return svn.ErrSvndiffCorruptWindow
		}
		if cap(view) < w.SourceLength {
			view = make([]byte, w.SourceLength)
		}
		view = view[:w.SourceLength]
		return f.applyWindow(w, view, &targetBuf)
	}), nil
}

func (f *diffFile) applyWindow(w *delta.Window, view []byte, targetBuf *[]byte) error {
	if _, err := f.source.ReadAt(view, w.SourceOffset); err != nil {
		return fmt.Errorf("read diff temp file: %w", err)
	}
	data, err := delta.ApplyWindowInto(*targetBuf, view, *w)
	if err != nil {
		return err
	}
	*targetBuf = data
	if _, err := f.result.Write(data); err != nil {
		return fmt.Errorf("write diff temp file: %w", err)
	}
	return nil
}

func readDiffFile(file *os.File, sum *svn.Checksum) ([]byte, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind diff temp file: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxDiffFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDiffFileBytes {
		return nil, svn.NewError(svn.ErrMalformedFile, "diff temporary file exceeds maximum size")
	}
	if sum != nil && !svn.Sum(sum.Kind, data).Equal(*sum) {
		return nil, svn.ErrChecksumMismatch
	}
	return data, nil
}

func (f *diffFile) Close(ctx context.Context, sum *svn.Checksum) error {
	defer f.e.release(f.source)
	defer f.e.release(f.result)
	old, next, err := f.contents(ctx, sum)
	if err != nil {
		return err
	}
	return f.finish(ctx, svn.NodeFile, f.props, old, next, f.changed)
}

// contents returns the old and new text and loads the old properties.
func (f *diffFile) contents(ctx context.Context, sum *svn.Checksum) ([]byte, []byte, error) {
	if f.result != nil {
		old, err := readDiffFile(f.source, nil)
		if err != nil {
			return nil, nil, err
		}
		next, err := readDiffFile(f.result, sum)
		return old, next, err
	}
	unchanged := f.e.wc != nil || f.copyFrom != nil
	if !unchanged && len(f.changes) == 0 {
		return nil, nil, nil
	}
	var buf bytes.Buffer
	var w io.Writer
	if unchanged && f.e.text {
		w = &buf
	}
	err := f.load(ctx, w)
	return nil, buf.Bytes(), err
}

func (d *diffDir) DeleteEntry(ctx context.Context, name string, _ svn.Revnum) error {
	if d.e.wc != nil {
		d.e.wc.deleted[name] = true
		return nil
	}
	kind, err := d.e.base.CheckPath(ctx, path.Join(d.e.anchor, name), d.e.r1)
	if err != nil {
		return err
	}
	if d.e.merge != nil && kind == svn.NodeDir {
		return d.e.emit(ctx, name, diffNode{kind: kind}, diffNode{}, true)
	}
	depth := d.e.options.Depth
	if name != d.e.target && depth == svn.DepthImmediates {
		depth = svn.DepthEmpty
	}
	return d.e.deleted(ctx, name, kind, depth)
}

func (e *diffEditor) deleted(ctx context.Context, name string, kind svn.NodeKind, depth svn.Depth) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	node := diffNode{kind: kind}
	var err error
	switch kind { //nolint:exhaustive // only files and directories can be deleted
	case svn.NodeFile:
		err = e.readDeletedFile(ctx, name, &node)
	case svn.NodeDir:
		node.properties, err = e.deletedChildren(ctx, name, depth)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return e.emit(ctx, name, node, diffNode{}, true)
}

func (e *diffEditor) readDeletedFile(ctx context.Context, name string, node *diffNode) error {
	if e.summary != nil {
		return nil
	}
	var buf bytes.Buffer
	var w io.Writer
	if e.text && !e.options.NoDiffDeleted {
		w = diffWriter{ctx, &buf}
	}
	_, props, err := e.base.GetFile(ctx, path.Join(e.anchor, name), e.r1, w, true)
	if err != nil {
		return err
	}
	node.content = buf.Bytes()
	node.properties = regularProps(props)
	return nil
}

// deletedChildren reports the children of a deleted directory and returns its properties.
func (e *diffEditor) deletedChildren(ctx context.Context, name string, depth svn.Depth) (svn.Props, error) {
	entries, _, p, err := e.base.GetDir(ctx, path.Join(e.anchor, name), e.r1, svn.DirentKind)
	if err != nil {
		return nil, err
	}
	if depth <= svn.DepthEmpty {
		return regularProps(p), nil
	}
	slices.SortFunc(entries, func(i, j svn.Dirent) int { return cmp.Compare(i.Path, j.Path) })
	sub := svn.DepthEmpty
	if depth == svn.DepthInfinity {
		sub = depth
	}
	for _, entry := range entries {
		if depth == svn.DepthFiles && entry.Kind != svn.NodeFile {
			continue
		}
		if err := e.deleted(ctx, path.Join(name, entry.Path), entry.Kind, sub); err != nil {
			return nil, err
		}
	}
	return regularProps(p), nil
}

func (e *diffEditor) emit(ctx context.Context, name string, a, b diffNode, changed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.reverse {
		a, b = b, a
	}
	if e.directory && e.target != "" {
		name = strings.TrimPrefix(strings.TrimPrefix(name, e.target), "/")
	}
	if name == "" {
		name = "."
	}
	if e.merge != nil {
		if !e.directory {
			name = "."
		}
		return e.merge.node(ctx, name, a, b)
	}
	display := name
	if e.display != "" {
		display = e.display
		if e.directory {
			display = filepath.Join(display, filepath.FromSlash(name))
		} else if child, ok := strings.CutPrefix(name, e.target+"/"); ok {
			display = filepath.Join(display, filepath.FromSlash(child)) // below a directory that the target replaces
		}
	}
	if e.summary != nil {
		return e.summarize(display, a, b, changed)
	}
	a.displayPath, b.displayPath = display, display
	a.labelSuffix, b.labelSuffix = e.leftSuffix, e.rightSuffix
	if e.gitBase != "" {
		a.repositoryPath = path.Join(e.gitBase, name)
		b.repositoryPath = a.repositoryPath
	}
	return emitDiffNode(ctx, e.out, name, a, b, e.r1, e.r2, e.options, nil)
}

func (e *diffEditor) summarize(display string, a, b diffNode, changed bool) error {
	if !e.directory && e.display == "" {
		display = "."
	}
	result := DiffSummary{Path: display, Kind: b.kind, NodeStatus: 'M', TextModified: true}
	switch {
	case a.kind == svn.NodeNone:
		result.NodeStatus = 'A'
	case b.kind == svn.NodeNone:
		result.NodeStatus = 'D'
		result.Kind = a.kind
	default:
		result.TextModified = changed
		result.PropertiesChanged = !e.options.IgnoreProperties && !equalProps(a.properties, b.properties)
		if !changed && !result.PropertiesChanged {
			return nil
		}
	}
	return e.summary(result)
}
