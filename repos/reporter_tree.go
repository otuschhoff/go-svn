package repos

import (
	"context"
	"fmt"
	"path"
	"slices"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/svn"
)

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): is_depth_upgrade
func depthUpgrade(wc, requested svn.Depth, kind svn.NodeKind) bool {
	if requested == svn.DepthUnknown || requested <= wc || wc == svn.DepthImmediates {
		return false
	}
	if kind == svn.NodeFile && wc == svn.DepthFiles {
		return false
	}
	return kind != svn.NodeDir || wc != svn.DepthEmpty || requested != svn.DepthFiles
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): DEPTH_BELOW_HERE
func below(depth svn.Depth) svn.Depth {
	if depth == svn.DepthImmediates {
		return svn.DepthEmpty
	}
	return depth
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): update_entry (svn_fs_compare_ids and the unchanged-file fast path)
func (b *Report) compareNodes(ctx context.Context, src fs.Root, from, to string) (bool, bool, error) {
	// FSFS "changed" compares representation identity, not just file bytes.
	s, sok := src.(*fsfs.Root)
	t, tok := b.root.(*fsfs.Root)
	if sok && tok {
		return b.compareFSFSNodes(ctx, s, from, t, to)
	}
	a, err := src.NodeID(ctx, from)
	if err != nil {
		return false, false, err
	}
	c, err := b.root.NodeID(ctx, to)
	if err != nil {
		return false, false, err
	}
	return a == c || b.ignore, src.Revision() == b.revision && from == to, nil
}

func (b *Report) compareFSFSNodes(ctx context.Context, src *fsfs.Root, from string, target *fsfs.Root, to string) (bool, bool, error) {
	a, err := src.NodeRevisionAt(ctx, from)
	if err != nil {
		return false, false, err
	}
	c, err := target.NodeRevisionAt(ctx, to)
	if err != nil {
		return false, false, err
	}
	if a.ID == c.ID {
		return true, true, nil
	}
	related := a.ID.Node == c.ID.Node
	unchanged := false
	if related && !b.ignore && a.Kind == svn.NodeFile {
		unchanged = sameRepKey(a.Properties, c.Properties) && sameRepKey(a.Text, c.Text)
	}
	return related || b.ignore, unchanged, nil
}

// fs_fs.c: svn_fs_fs__noderev_same_rep_key distinguishes writes sharing storage.
func sameRepKey(x, y *fsfs.Representation) bool {
	return x == y || x != nil && y != nil && x.Revision == y.Revision &&
		x.Item == y.Item && x.Uniquifier == y.Uniquifier
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): update_entry, delta_dirs (delete_entry)
func (b *Report) deleteEntry(ctx context.Context, dir delta.DirEditor, name, to string, rev svn.Revnum, replacing bool) error {
	deleted, err := b.repo.GetDeletedRev(ctx, to, rev, b.revision)
	if err != nil {
		return err
	}
	if !deleted.IsValid() && replacing {
		deleted = b.revision - 1
	}
	return dir.DeleteEntry(ctx, name, deleted)
}

// A report entry pairs repository paths with the editor-relative name. An
// explicit path report can override the source revision and either path.
type reportEntry struct {
	src                    fs.Root
	from, to, name         string
	sourceKind, targetKind svn.NodeKind
	wc, requested          svn.Depth
}

func (b *Report) applyPathInfo(ctx context.Context, e *reportEntry, info *pathInfo) error {
	e.wc = info.depth
	if !info.rev.IsValid() {
		e.from, e.sourceKind = "", svn.NodeNone
		return nil
	}
	var err error
	if info.link != "" && !b.switching {
		e.to = info.link
		e.targetKind, err = b.root.CheckPath(ctx, e.to)
		if err != nil {
			return err
		}
	}
	if e.from == "" {
		return nil
	}
	if info.link != "" {
		e.from = info.link
	}
	e.src, err = b.sourceRoot(ctx, info.rev)
	if err != nil {
		return err
	}
	e.sourceKind, err = e.src.CheckPath(ctx, e.from)
	return err
}

func (b *Report) compareEntry(ctx context.Context, e *reportEntry, empty bool, token string) (bool, bool, error) {
	if e.from != "" && e.sourceKind == svn.NodeNone {
		return false, false, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("working copy path %q does not exist in repository", e.name))
	}
	if e.sourceKind == svn.NodeNone || e.sourceKind != e.targetKind {
		return false, false, nil
	}
	related, unchanged, err := b.compareNodes(ctx, e.src, e.from, e.to)
	if err != nil || !unchanged || b.relevant(e.name) || (e.requested > e.wc && e.targetKind != svn.NodeFile) || empty {
		return related, false, err
	}
	if token == "" {
		return related, true, nil
	}
	lock, err := b.repo.GetLock(ctx, e.to)
	if err != nil {
		return false, false, err
	}
	return related, lock != nil && lock.Token == token, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): update_entry
func (b *Report) updateEntry(ctx context.Context, dir delta.DirEditor, src fs.Root, from string, sk svn.NodeKind, to string, tk svn.NodeKind, name string, info *pathInfo, wc, requested svn.Depth, treeDepth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if treeDepth > maxReposTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "report directory nesting exceeds maximum depth")
	}
	e := &reportEntry{
		src: src, from: from, to: to, name: name,
		sourceKind: sk, targetKind: tk, wc: wc, requested: requested,
	}
	var token string
	empty := false
	if info != nil {
		token, empty = info.token, info.empty
		if err := b.applyPathInfo(ctx, e, info); err != nil {
			return err
		}
	}
	related, skip, err := b.compareEntry(ctx, e, empty, token)
	if err != nil || skip {
		return err
	}
	if e.sourceKind != svn.NodeNone && !related {
		if err = b.deleteEntry(ctx, dir, e.name, e.to, e.src.Revision(), e.targetKind != svn.NodeNone); err != nil {
			return err
		}
		e.from = ""
	}
	if e.targetKind == svn.NodeNone {
		return b.skipPathInfo(ctx, e.name)
	}
	allowed, err := b.checkAuth(ctx, e.to)
	if err != nil {
		return err
	}
	if !allowed {
		return b.absentEntry(ctx, dir, e)
	}
	if e.targetKind == svn.NodeDir {
		return b.updateDirectory(ctx, dir, e, related, empty, treeDepth)
	}
	return b.updateFile(ctx, dir, e, related, token)
}

func (b *Report) absentEntry(ctx context.Context, dir delta.DirEditor, e *reportEntry) error {
	if err := b.skipPathInfo(ctx, e.name); err != nil {
		return err
	}
	if e.targetKind == svn.NodeDir {
		return dir.AbsentDirectory(ctx, e.name)
	}
	return dir.AbsentFile(ctx, e.name)
}

func (b *Report) updateDirectory(ctx context.Context, dir delta.DirEditor, e *reportEntry, related, empty bool, treeDepth int) error {
	var child delta.DirEditor
	var err error
	if related {
		child, err = dir.OpenDirectory(ctx, e.name, e.src.Revision())
	} else {
		child, err = dir.AddDirectory(ctx, e.name, nil)
	}
	if err != nil {
		return err
	}
	if child == nil {
		return svn.NewError(svn.ErrIncorrectParams, "report editor returned nil directory")
	}
	if err = b.deltaDirs(ctx, child, e.src, e.from, e.to, e.name, empty, e.wc, e.requested, treeDepth+1); err != nil {
		return err
	}
	return child.Close(ctx)
}

func (b *Report) updateFile(ctx context.Context, dir delta.DirEditor, e *reportEntry, related bool, token string) error {
	var file delta.FileEditor
	var err error
	if related {
		file, err = dir.OpenFile(ctx, e.name, e.src.Revision())
	} else {
		file, e.src, e.from, err = b.addFileSmartly(ctx, dir, e.name, e.to)
	}
	if err != nil {
		return err
	}
	if file == nil {
		return svn.NewError(svn.ErrIncorrectParams, "report editor returned nil file")
	}
	return b.deltaFiles(ctx, file, e.src, e.from, e.to, token)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs (svn_fs_dir_entries)
func reportEntries(ctx context.Context, root fs.Root, name string) (map[string]fs.DirEntry, error) {
	if name == "" {
		return nil, nil
	}
	entries, err := root.DirEntries(ctx, name)
	if err != nil {
		return nil, err
	}
	result := make(map[string]fs.DirEntry, len(entries))
	for _, e := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		result[e.Name] = e
	}
	return result, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs (svn_fs_dir_optimal_order)
func (b *Report) optimalOrder(ctx context.Context, to string, entries map[string]fs.DirEntry) ([]string, error) {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	return b.optimalOrderNames(ctx, to, names)
}

func (b *Report) optimalOrderNames(ctx context.Context, to string, names []string) ([]string, error) {
	if len(names) <= 1 {
		return names, nil
	}
	// libsvn_fs_fs: compare_dir_entries_format7 sorts logical entries by
	// name; compare_dir_entries_format6 sorts physical entries by location.
	store, ok := b.repo.fs.(*fsfs.FS)
	if !ok || store.Format().Addressing == fsfs.AddressingLogical {
		slices.Sort(names)
		return names, nil
	}
	fsRoot, ok := b.root.(*fsfs.Root)
	if !ok {
		slices.Sort(names)
		return names, nil
	}
	if err := fsRoot.SortDirEntries(ctx, to, names); err != nil {
		return nil, fmt.Errorf("sort dir entries: %w", err)
	}
	return names, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs
func (b *Report) deltaDirs(ctx context.Context, dir delta.DirEditor, src fs.Root, from, to, name string, empty bool, wc, requested svn.Depth, treeDepth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if treeDepth > maxReposTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "report directory nesting exceeds maximum depth")
	}
	base := from
	if empty {
		base = ""
	}
	if err := b.deltaProps(ctx, src, base, to, "", dir.ChangeProp); err != nil {
		return err
	}
	if requested == svn.DepthEmpty {
		return b.skipPathInfo(ctx, name)
	}
	old, err := reportEntries(ctx, src, base)
	if err != nil {
		return err
	}
	entries, err := reportEntries(ctx, b.root, to)
	if err != nil {
		return err
	}
	e := &reportEntry{src: src, from: from, to: to, name: name, wc: wc, requested: requested}
	// Consume explicit reports (and intermediate directories) before
	// reconciling unreported children at their inherited revision.
	for b.relevant(e.name) {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = b.reportedChild(ctx, dir, e, old, entries, treeDepth); err != nil {
			return err
		}
	}
	if err = b.deleteMissing(ctx, dir, e, old, entries); err != nil {
		return err
	}
	return b.unreportedChildren(ctx, dir, e, old, entries, treeDepth)
}

func (e *reportEntry) childSource(name string) string {
	if e.from == "" {
		return ""
	}
	return path.Join(e.from, name)
}

func (b *Report) reportedChild(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]fs.DirEntry, treeDepth int) error {
	name, info, err := b.fetchPathInfo(e.name)
	if err != nil {
		return err
	}
	if name == "" {
		return svn.ErrReposBadRevisionReport
	}
	excluded := info != nil && info.depth == svn.DepthExclude
	if info != nil && !info.rev.IsValid() && !excluded {
		delete(old, name)
		return nil
	}
	sk, tk := old[name].Kind, entries[name].Kind
	out := path.Join(e.name, name)
	skipDir := e.requested == svn.DepthFiles && (sk == svn.NodeDir || tk == svn.NodeDir)
	if !excluded && !skipDir {
		if err = b.updateEntry(ctx, dir, e.src, e.childSource(name), sk, path.Join(e.to, name), tk, out, info, below(e.wc), below(e.requested), treeDepth); err != nil {
			return err
		}
	}
	if err = b.skipPathInfo(ctx, out); err != nil {
		return err
	}
	delete(entries, name)
	if !excluded || tk != svn.NodeNone {
		delete(old, name)
	}
	return nil
}

func (b *Report) deleteMissing(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]fs.DirEntry) error {
	for _, child := range reportKeys(old) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entries[child].Kind != svn.NodeNone {
			continue
		}
		kind := old[child].Kind
		if kind == svn.NodeFile && e.wc < svn.DepthFiles || kind == svn.NodeDir && (e.wc < svn.DepthImmediates || e.requested == svn.DepthFiles) {
			continue
		}
		if err := b.deleteEntry(ctx, dir, path.Join(e.name, child), path.Join(e.to, child), e.src.Revision(), false); err != nil {
			return err
		}
	}
	return nil
}

func (b *Report) unreportedChildren(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]fs.DirEntry, treeDepth int) error {
	childWC, childReq := below(e.wc), below(e.requested)
	candidates := make([]string, 0, len(entries))
	for child, te := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.needsUnreportedUpdate(te, old[child], childWC, childReq) {
			candidates = append(candidates, child)
		}
	}
	ordered, err := b.optimalOrderNames(ctx, e.to, candidates)
	if err != nil {
		return err
	}
	for _, child := range ordered {
		tk := entries[child].Kind
		sk := svn.NodeNone
		source := ""
		if !depthUpgrade(e.wc, e.requested, tk) {
			sk = old[child].Kind
			if sk != svn.NodeNone {
				source = e.childSource(child)
			}
		}
		if err = b.updateEntry(ctx, dir, e.src, source, sk, path.Join(e.to, child), tk, path.Join(e.name, child), nil, childWC, childReq, treeDepth); err != nil {
			return err
		}
	}
	return nil
}

func (e *reportEntry) needsUnreportedUpdate(te, oe fs.DirEntry, childWC, childReq svn.Depth) bool {
	tk := te.Kind
	if depthUpgrade(e.wc, e.requested, tk) {
		return true
	}
	if e.skipChild(tk) {
		return false
	}
	// Fast path matching libsvn_repos/reporter.c:delta_dirs: identical
	// immutable node-revision IDs skip opening both FSFS nodes.
	return oe.Kind != tk || oe.ID == "" || oe.ID != te.ID || (childReq > childWC && tk != svn.NodeFile)
}

func (e *reportEntry) skipChild(kind svn.NodeKind) bool {
	return kind == svn.NodeFile && e.requested == svn.DepthUnknown && e.wc < svn.DepthFiles ||
		kind == svn.NodeDir && (e.wc < svn.DepthImmediates || e.requested == svn.DepthFiles)
}
