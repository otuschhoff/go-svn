package repos

import (
	"context"
	"fmt"
	"path"
	"slices"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/errctx"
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
		return false, false, errctx.Wrap("read report source node ID", err)
	}
	c, err := b.root.NodeID(ctx, to)
	if err != nil {
		return false, false, errctx.Wrap("read report target node ID", err)
	}
	return a == c || b.ignore, src.Revision() == b.revision && from == to, nil
}

func (b *Report) compareFSFSNodes(ctx context.Context, src *fsfs.Root, from string, target *fsfs.Root, to string) (bool, bool, error) {
	a, err := src.NodeRevisionAt(ctx, from)
	if err != nil {
		return false, false, errctx.Wrap("read report source node revision", err)
	}
	c, err := target.NodeRevisionAt(ctx, to)
	if err != nil {
		return false, false, errctx.Wrap("read report target node revision", err)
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
	return dir.DeleteEntry(ctx, name, deleted) //nolint:wrapcheck // A rejected deletion must propagate the editor callback error unchanged.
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
	var err error
	if info.link != "" && !b.switching {
		e.to = info.link
		e.targetKind, err = b.root.CheckPath(ctx, e.to)
		if err != nil {
			return errctx.Wrap("check linked report target", err)
		}
	}
	if !info.rev.IsValid() {
		e.from, e.sourceKind = "", svn.NodeNone
		return nil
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
	return errctx.Wrap("check reported working-copy path", err)
}

func (b *Report) compareEntry(ctx context.Context, e *reportEntry, empty bool, token string) (bool, bool, error) {
	if e.from != "" && e.sourceKind == svn.NodeNone {
		return false, false, fmt.Errorf("%w: working copy path %q does not exist in repository", svn.ErrFSNotFound, e.name)
	}
	if e.sourceKind == svn.NodeNone || e.sourceKind != e.targetKind {
		return false, false, nil
	}
	related, unchanged, err := b.compareNodes(ctx, e.src, e.from, e.to)
	if err != nil || !unchanged || b.relevant(e.name) || (e.requested > e.wc && e.targetKind != svn.NodeFile) || empty {
		return related, false, err
	}
	current, err := b.lockTokenCurrent(ctx, e.to, token)
	return related, current, err
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): update_entry
func (b *Report) updateEntry(ctx context.Context, dir delta.DirEditor, e *reportEntry, info *pathInfo) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("update report entry", err)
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
		return b.skipPathInfo(e.name)
	}
	allowed, err := b.checkAuth(ctx, e.to)
	if err != nil {
		return err
	}
	if !allowed {
		return b.absentEntry(ctx, dir, e)
	}
	if e.targetKind == svn.NodeDir {
		return b.updateDirectory(ctx, dir, e, related, empty)
	}
	return b.updateFile(ctx, dir, e, related, token)
}

func (b *Report) absentEntry(ctx context.Context, dir delta.DirEditor, e *reportEntry) error {
	if err := b.skipPathInfo(e.name); err != nil {
		return err
	}
	if e.targetKind == svn.NodeDir {
		return dir.AbsentDirectory(ctx, e.name) //nolint:wrapcheck // Preserve the editor's absent-directory callback error.
	}
	return dir.AbsentFile(ctx, e.name) //nolint:wrapcheck // Preserve the editor's absent-file callback error.
}

func (b *Report) updateDirectory(ctx context.Context, dir delta.DirEditor, e *reportEntry, related, empty bool) error {
	var child delta.DirEditor
	var err error
	if related {
		child, err = dir.OpenDirectory(ctx, e.name, e.src.Revision())
	} else {
		child, err = dir.AddDirectory(ctx, e.name, nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // Propagate the directory open/add callback's original error.
	}
	if err = b.deltaDirs(ctx, child, e, empty); err != nil {
		return err
	}
	return child.Close(ctx) //nolint:wrapcheck // Preserve the editor's directory-close error for the caller.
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
	return b.deltaFiles(ctx, file, e.src, e.from, e.to, token)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs (svn_fs_dir_entries)
func reportEntries(ctx context.Context, root fs.Root, name string) (map[string]svn.NodeKind, error) {
	if name == "" {
		return nil, nil
	}
	entries, err := root.DirEntries(ctx, name)
	if err != nil {
		return nil, errctx.Wrap("list report directory", err)
	}
	result := make(map[string]svn.NodeKind, len(entries))
	for _, e := range entries {
		result[e.Name] = e.Kind
	}
	return result, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs (svn_fs_dir_optimal_order)
func (b *Report) optimalOrder(ctx context.Context, to string, entries map[string]svn.NodeKind) ([]string, error) {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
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
func (b *Report) deltaDirs(ctx context.Context, dir delta.DirEditor, e *reportEntry, empty bool) error {
	base := e.from
	if empty {
		base = ""
	}
	if err := b.deltaProps(ctx, e.src, base, e.to, "", dir.ChangeProp); err != nil {
		return err
	}
	if e.requested == svn.DepthEmpty {
		return b.skipPathInfo(e.name)
	}
	old, err := reportEntries(ctx, e.src, base)
	if err != nil {
		return err
	}
	entries, err := reportEntries(ctx, b.root, e.to)
	if err != nil {
		return err
	}
	// Consume explicit reports (and intermediate directories) before
	// reconciling unreported children at their inherited revision.
	for b.relevant(e.name) {
		if err = b.reportedChild(ctx, dir, e, old, entries); err != nil {
			return err
		}
	}
	if err = b.deleteMissing(ctx, dir, e, old, entries); err != nil {
		return err
	}
	return b.unreportedChildren(ctx, dir, e, old, entries)
}

func (e *reportEntry) child(name, out, base string, sk, tk svn.NodeKind) reportEntry {
	from := ""
	if base != "" {
		from = path.Join(base, name)
	}
	return reportEntry{
		src: e.src, from: from, to: path.Join(e.to, name), name: out,
		sourceKind: sk, targetKind: tk, wc: below(e.wc), requested: below(e.requested),
	}
}

func (b *Report) reportedChild(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]svn.NodeKind) error {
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
	sk, tk := old[name], entries[name]
	out := path.Join(e.name, name)
	skipDir := e.requested == svn.DepthFiles && (sk == svn.NodeDir || tk == svn.NodeDir)
	if !excluded && !skipDir {
		child := e.child(name, out, e.from, sk, tk)
		if err = b.updateEntry(ctx, dir, &child, info); err != nil {
			return err
		}
	}
	if err = b.skipPathInfo(out); err != nil {
		return err
	}
	delete(entries, name)
	if !excluded || tk != svn.NodeNone {
		delete(old, name)
	}
	return nil
}

func (b *Report) deleteMissing(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]svn.NodeKind) error {
	for _, child := range reportKeys(old) {
		if entries[child] != svn.NodeNone {
			continue
		}
		kind := old[child]
		if kind == svn.NodeFile && e.wc < svn.DepthFiles || kind == svn.NodeDir && (e.wc < svn.DepthImmediates || e.requested == svn.DepthFiles) {
			continue
		}
		if err := b.deleteEntry(ctx, dir, path.Join(e.name, child), path.Join(e.to, child), e.src.Revision(), false); err != nil {
			return err
		}
	}
	return nil
}

func (b *Report) unreportedChildren(ctx context.Context, dir delta.DirEditor, e *reportEntry, old, entries map[string]svn.NodeKind) error {
	ordered, err := b.optimalOrder(ctx, e.to, entries)
	if err != nil {
		return err
	}
	for _, name := range ordered {
		tk := entries[name]
		upgrade := depthUpgrade(e.wc, e.requested, tk)
		if !upgrade && e.skipChild(tk) {
			continue
		}
		base, sk := "", svn.NodeNone
		if !upgrade {
			sk = old[name]
			if sk != svn.NodeNone {
				base = e.from
			}
		}
		child := e.child(name, path.Join(e.name, name), base, sk, tk)
		if err = b.updateEntry(ctx, dir, &child, nil); err != nil {
			return err
		}
	}
	return nil
}

func (e *reportEntry) skipChild(kind svn.NodeKind) bool {
	return kind == svn.NodeFile && e.requested == svn.DepthUnknown && e.wc < svn.DepthFiles ||
		kind == svn.NodeDir && (e.wc < svn.DepthImmediates || e.requested == svn.DepthFiles)
}
