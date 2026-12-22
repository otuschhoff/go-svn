package client

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type diffWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w diffWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, errctx.Wrap("write diff output", err)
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
	id, err := diffRepositoryUUID(ctx, a, b)
	if err != nil {
		return err
	}
	kind, right, err := diffTargetKinds(ctx, a, b, merge != nil)
	if err != nil {
		return err
	}
	r1, r2 := a.revision, b.revision
	reverse := right == svn.NodeNone
	if reverse {
		a, b = b, a
	}
	if err = b.session.Reparent(ctx, root); err != nil {
		return errctx.Wrap("anchor diff base at repository root", err)
	}
	e := &diffEditor{
		base: b.session, anchor: rel, display: o.display,
		r1: r1, r2: r2, reverse: reverse, merge: merge,
		out: diffWriter{ctx, out}, options: o, summary: summary,
		text: summary == nil && !o.PropertiesOnly, files: make(map[*os.File]bool),
	}
	defer e.cleanup()
	if merge != nil {
		localKind, infoErr := e.prepareMerge(ctx, root, id, b.url)
		if infoErr != nil {
			return infoErr
		}
		if localKind != kind {
			return merge.node(ctx, ".", diffNode{kind: kind}, diffNode{kind: right})
		}
	}
	if err = e.anchorRepositoryDiff(ctx, a, b, root, kind, right); err != nil {
		return err
	}
	if !e.directory {
		e.gitBase = e.anchor
	}
	e.labels(a.url, b.url)
	return e.reportRepositoryDiff(ctx, a, b)
}

func diffRepositoryUUID(ctx context.Context, a, b *resolvedTarget) (string, error) {
	id, err := a.session.UUID(ctx)
	if err != nil {
		return "", errctx.Wrap("read left diff repository UUID", err)
	}
	other, err := b.session.UUID(ctx)
	if err != nil {
		return "", errctx.Wrap("read right diff repository UUID", err)
	}
	if id != other {
		return "", svn.ErrRAIllegalURL
	}
	return id, nil
}

func diffTargetKinds(ctx context.Context, a, b *resolvedTarget, merging bool) (svn.NodeKind, svn.NodeKind, error) {
	kind, err := a.session.CheckPath(ctx, "", a.revision)
	if err != nil {
		return svn.NodeNone, svn.NodeNone, errctx.Wrap("check left diff target", err)
	}
	right, err := b.session.CheckPath(ctx, "", b.revision)
	if err != nil {
		return svn.NodeNone, svn.NodeNone, errctx.Wrap("check right diff target", err)
	}
	if merging && kind != right {
		return svn.NodeNone, svn.NodeNone, svn.ErrClientUnrelatedResources
	}
	if !merging && a.url != b.url && a.revision == b.revision && (kind == svn.NodeNone || right == svn.NodeNone) {
		missing := a
		if right == svn.NodeNone {
			missing = b
		}
		message := fmt.Sprintf("'%s' was not found in the repository at revision %d", missing.url, missing.revision)
		return svn.NodeNone, svn.NodeNone, errctx.Wrap("check diff targets", svn.NewError(svn.ErrFSNotFound, message))
	}
	if kind == svn.NodeNone && right == svn.NodeNone {
		return svn.NodeNone, svn.NodeNone, svn.ErrFSNotFound
	}
	return kind, right, nil
}

func (e *diffEditor) prepareMerge(ctx context.Context, root, id, rightURL string) (svn.NodeKind, error) {
	merge := e.merge
	if merge.options.RecordOnly {
		e.text = false
	}
	rightRel, ok := svnpath.URISkipAncestor(root, rightURL)
	if !ok {
		return svn.NodeNone, svn.ErrRAIllegalURL
	}
	merge.base = e.base
	merge.left = mergeSourceVersion{Root: root, UUID: id, Path: e.anchor, Revision: e.r1}
	merge.right = mergeSourceVersion{Root: root, UUID: id, Path: rightRel, Revision: e.r2}
	info, err := merge.db.Info(ctx, merge.root)
	if err != nil {
		return svn.NodeNone, errctx.Wrap("read merge target", err)
	}
	return info.Kind, nil
}

// diff.c: anchor above the target so a replacement can delete it.
func (e *diffEditor) anchorRepositoryDiff(ctx context.Context, a, b *resolvedTarget, root string, left, right svn.NodeKind) error {
	e.directory = left != svn.NodeFile && right != svn.NodeFile
	checkParent := e.directory && left != svn.NodeNone && right != svn.NodeNone
	if checkParent && (e.merge != nil || !e.options.NoticeAncestry || a.url == root || b.url == root) {
		return nil
	}
	rel := e.anchor
	parent, target := svnpath.URISplit(a.url)
	e.target = target
	e.anchor, _ = svnpath.URISkipAncestor(root, parent)
	if err := a.session.Reparent(ctx, parent); err != nil {
		return errctx.Wrap("anchor diff at parent", err)
	}
	if !checkParent {
		return nil
	}
	_, err := a.session.CheckPath(ctx, "", a.revision)
	if errors.Is(err, svn.ErrRADAVForbidden) || errors.Is(err, svn.ErrRANotAuthorized) {
		e.target, e.anchor = "", rel
		return errctx.Wrap("restore diff anchor", a.session.Reparent(ctx, a.url))
	}
	return errctx.Wrap("check diff parent", err)
}

func (e *diffEditor) reportRepositoryDiff(ctx context.Context, a, b *resolvedTarget) error {
	ignore := !e.options.diffAncestry()
	if e.merge != nil {
		ignore = e.merge.options.IgnoreAncestry
	}
	report, err := a.session.DoDiff(ctx, b.revision, e.target, e.options.Depth, ignore, e.text, b.url, delta.Cancel(ctx, e))
	if err != nil {
		return errctx.Wrap("start repository diff", err)
	}
	if err := report.SetPath(ctx, "", a.revision, svn.DepthInfinity, false, ""); err != nil {
		_ = report.AbortReport(ctx)
		return errctx.Wrap("report repository diff base", err)
	}
	if err := report.FinishReport(ctx); err != nil {
		return err //nolint:wrapcheck // FinishReport forwards errors from the caller's summary callback.
	}
	return errctx.Wrap("finish repository diff", ctx.Err())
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
	if err == nil {
		e.files[f] = true
	}
	return f, errctx.Wrap("create diff temporary file", err)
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
	return errctx.Wrap("close diff edit", ctx.Err())
}
func (e *diffEditor) AbortEdit(context.Context) error { e.cleanup(); return nil }
func (e *diffEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return &diffDir{diffItem: diffItem{e: e}}, nil
}

// libsvn_client/repos_diff.c:319,509,620,879-1063. A file open alone does
// not signal a text change; a delta with no windows does.
type diffItem struct {
	e        *diffEditor
	name     string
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

func (d *diffDir) OpenDirectory(ctx context.Context, name string, _ svn.Revnum) (delta.DirEditor, error) {
	if d.e.merge != nil && d.e.directory {
		dir := diffNode{kind: svn.NodeDir}
		if err := d.e.merge.node(ctx, name, dir, dir); err != nil {
			return nil, err
		}
	}
	return &diffDir{diffItem{e: d.e, name: name}}, nil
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

func (d *diffDir) OpenFile(_ context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	return &diffFile{diffItem: diffItem{e: d.e, name: name}}, nil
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
	return path.Join(n.e.anchor, n.name), n.e.r1
}

func (n *diffItem) finish(ctx context.Context, kind svn.NodeKind, p svn.Props, old, next []byte, changed bool) error {
	if n.e.wc == nil && !n.added && !changed && len(n.changes) == 0 {
		return nil
	}
	before := diffNode{kind: kind, properties: regularProps(p), content: old}
	after := diffNode{kind: kind, content: next, properties: make(svn.Props)}
	for k, v := range before.properties {
		after.properties[k] = v
	}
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
	if d.e.wc != nil {
		if err := d.e.localChildren(ctx, d.name); err != nil {
			return err
		}
	}
	if d.name == "" && d.e.target != "" {
		return nil
	}
	var p svn.Props
	var err error
	switch {
	case d.e.wc != nil:
		if !d.added {
			p, err = d.e.wc.base(ctx, d.name, nil)
			if err != nil {
				return err
			}
		}
	case d.copyFrom != nil || !d.added && len(d.changes) > 0:
		name, r := d.basePath()
		_, _, p, err = d.e.base.GetDir(ctx, name, r, 0)
		if err != nil {
			return errctx.Wrap("read diff base directory properties", err)
		}
	}
	return d.finish(ctx, svn.NodeDir, p, nil, nil, false)
}

func (f *diffFile) load(ctx context.Context, w io.Writer) error {
	if f.added && f.copyFrom == nil {
		return nil
	}
	if f.e.wc != nil {
		var err error
		f.props, err = f.e.wc.base(ctx, f.name, w)
		return err
	}
	name, r := f.basePath()
	_, p, err := f.e.base.GetFile(ctx, name, r, w, true)
	f.props = p
	return errctx.Wrap("load diff base file", err)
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
		return nil, errctx.Wrap("measure diff source", err)
	}
	if base != nil && !base.Equal(svn.Checksum{Kind: svn.ChecksumMD5, Digest: digest.Sum(nil)}) {
		return nil, svn.ErrChecksumMismatch
	}
	f.result, err = f.e.temp()
	if err != nil {
		return nil, err
	}
	return delta.WindowHandlerFunc(func(w *delta.Window) error {
		return f.applyWindow(ctx, w, size)
	}), nil
}

func (f *diffFile) applyWindow(ctx context.Context, w *delta.Window, size int64) error {
	if w == nil || ctx.Err() != nil {
		return errctx.Wrap("apply diff window", ctx.Err())
	}
	if w.SourceOffset < 0 || w.SourceLength < 0 || w.SourceOffset > size-int64(w.SourceLength) {
		return svn.ErrSvndiffCorruptWindow
	}
	view := make([]byte, w.SourceLength)
	if _, err := f.source.ReadAt(view, w.SourceOffset); err != nil {
		return errctx.Wrap("read diff source window", err)
	}
	data, err := delta.ApplyWindow(view, *w)
	if err != nil {
		return errctx.Wrap("apply diff window", err)
	}
	_, err = f.result.Write(data)
	return errctx.Wrap("write diff result window", err)
}

func readDiffFile(file *os.File, sum *svn.Checksum) ([]byte, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, errctx.Wrap("rewind diff temporary file", err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, errctx.Wrap("read diff temporary file", err)
	}
	if sum != nil && !svn.Sum(sum.Kind, data).Equal(*sum) {
		return nil, svn.ErrChecksumMismatch
	}
	return data, nil
}

func (f *diffFile) Close(ctx context.Context, sum *svn.Checksum) error {
	defer f.e.release(f.source)
	defer f.e.release(f.result)
	if f.result != nil {
		old, err := readDiffFile(f.source, nil)
		if err != nil {
			return err
		}
		next, err := readDiffFile(f.result, sum)
		if err != nil {
			return err
		}
		return f.finish(ctx, svn.NodeFile, f.props, old, next, f.changed)
	}
	var next []byte
	if f.e.wc != nil || len(f.changes) > 0 || f.copyFrom != nil {
		var buf bytes.Buffer
		var w io.Writer
		if (f.e.wc != nil || f.copyFrom != nil) && f.e.text {
			w = &buf
		}
		if err := f.load(ctx, w); err != nil {
			return err
		}
		next = buf.Bytes()
	}
	return f.finish(ctx, svn.NodeFile, f.props, nil, next, f.changed)
}

func (d *diffDir) DeleteEntry(ctx context.Context, name string, _ svn.Revnum) error {
	if d.e.wc != nil {
		d.e.wc.deleted[name] = true
		return nil
	}
	kind, err := d.e.base.CheckPath(ctx, path.Join(d.e.anchor, name), d.e.r1)
	if err != nil {
		return errctx.Wrap("check deleted diff entry", err)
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
		return errctx.Wrap("visit deleted diff node", err)
	}
	src := path.Join(e.anchor, name)
	node := diffNode{kind: kind}
	switch kind {
	case svn.NodeFile:
		if e.summary == nil {
			var buf bytes.Buffer
			var w io.Writer
			if e.text && !e.options.NoDiffDeleted {
				w = diffWriter{ctx, &buf}
			}
			_, props, err := e.base.GetFile(ctx, src, e.r1, w, true)
			if err != nil {
				return errctx.Wrap("read deleted diff file", err)
			}
			node.content = buf.Bytes()
			node.properties = regularProps(props)
		}
	case svn.NodeDir:
		entries, _, p, err := e.base.GetDir(ctx, src, e.r1, svn.DirentKind)
		if err != nil {
			return errctx.Wrap("read deleted diff directory", err)
		}
		node.properties = regularProps(p)
		if err := e.deletedChildren(ctx, name, entries, depth); err != nil {
			return err
		}
	case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
		fallthrough
	default:
		return nil
	}
	return e.emit(ctx, name, node, diffNode{}, true)
}

func (e *diffEditor) deletedChildren(ctx context.Context, name string, entries []svn.Dirent, depth svn.Depth) error {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if depth <= svn.DepthEmpty {
		return nil
	}
	sub := diffChildDepth(depth)
	for _, entry := range entries {
		if depth == svn.DepthFiles && entry.Kind != svn.NodeFile {
			continue
		}
		if err := e.deleted(ctx, path.Join(name, entry.Path), entry.Kind, sub); err != nil {
			return err
		}
	}
	return nil
}

func (e *diffEditor) emit(ctx context.Context, name string, a, b diffNode, changed bool) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("emit diff node", err)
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
	status := byte('M')
	kind := b.kind
	if a.kind == svn.NodeNone {
		status = 'A'
	} else if b.kind == svn.NodeNone {
		status = 'D'
		kind = a.kind
	}
	props := !e.options.IgnoreProperties && status == 'M' && !equalProps(a.properties, b.properties)
	if status == 'M' && !changed && !props {
		return nil
	}
	if !e.directory && e.display == "" {
		display = "."
	}
	return e.summary(DiffSummary{Path: display, Kind: kind, NodeStatus: status, TextModified: changed || status != 'M', PropertiesChanged: props})
}
