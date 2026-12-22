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
func (b *Report) compareNodes(ctx context.Context, src fs.Root, from, to string) (related, unchanged bool, err error) {
	// FSFS "changed" compares representation identity, not just file bytes.
	s, sok := src.(*fsfs.Root)
	t, tok := b.root.(*fsfs.Root)
	if sok && tok {
		a, err := s.NodeRevisionAt(ctx, from)
		if err != nil {
			return false, false, err
		}
		c, err := t.NodeRevisionAt(ctx, to)
		if err != nil {
			return false, false, err
		}
		if a.ID == c.ID {
			return true, true, nil
		}
		related = a.ID.Node == c.ID.Node
		if related && !b.ignore && a.Kind == svn.NodeFile {
			// fs_fs.c: svn_fs_fs__noderev_same_rep_key distinguishes writes sharing storage.
			same := func(x, y *fsfs.Representation) bool {
				return x == y || x != nil && y != nil && x.Revision == y.Revision &&
					x.Item == y.Item && x.Uniquifier == y.Uniquifier
			}
			unchanged = same(a.Properties, c.Properties) && same(a.Text, c.Text)
		}
		return related || b.ignore, unchanged, nil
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

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): update_entry
func (b *Report) updateEntry(ctx context.Context, dir delta.DirEditor, src fs.Root, from string, sk svn.NodeKind, to string, tk svn.NodeKind, name string, info *pathInfo, wc, requested svn.Depth) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	var token string
	empty := false
	if info != nil {
		token, empty = info.token, info.empty
		if info.link != "" && !b.switching {
			to = info.link
			tk, err = b.root.CheckPath(ctx, to)
			if err != nil {
				return err
			}
		}
		if !info.rev.IsValid() {
			from, sk = "", svn.NodeNone
		} else if from != "" {
			if info.link != "" {
				from = info.link
			}
			src, err = b.sourceRoot(ctx, info.rev)
			if err != nil {
				return err
			}
			sk, err = src.CheckPath(ctx, from)
			if err != nil {
				return err
			}
		}
	}
	if from != "" && sk == svn.NodeNone {
		return fmt.Errorf("%w: working copy path %q does not exist in repository", svn.ErrFSNotFound, name)
	}
	related := false
	if sk != svn.NodeNone && sk == tk {
		var unchanged bool
		related, unchanged, err = b.compareNodes(ctx, src, from, to)
		if err != nil {
			return err
		}
		if unchanged && !b.relevant(name) && (requested <= wc || tk == svn.NodeFile) && !empty {
			if token == "" {
				return nil
			}
			lock, getLockErr := b.repo.GetLock(ctx, to)
			if getLockErr != nil {
				return getLockErr
			}
			if lock != nil && lock.Token == token {
				return nil
			}
		}
	}
	if sk != svn.NodeNone && !related {
		if err = b.deleteEntry(ctx, dir, name, to, src.Revision(), tk != svn.NodeNone); err != nil {
			return err
		}
		from = ""
	}
	if tk == svn.NodeNone {
		return b.skipPathInfo(name)
	}
	allowed, err := b.checkAuth(ctx, to)
	if err != nil {
		return err
	}
	if !allowed {
		if skipPathInfoErr := b.skipPathInfo(name); skipPathInfoErr != nil {
			return skipPathInfoErr
		}
		if tk == svn.NodeDir {
			return dir.AbsentDirectory(ctx, name)
		}
		return dir.AbsentFile(ctx, name)
	}
	if tk == svn.NodeDir {
		var child delta.DirEditor
		if related {
			child, err = dir.OpenDirectory(ctx, name, src.Revision())
		} else {
			child, err = dir.AddDirectory(ctx, name, nil)
		}
		if err != nil {
			return err
		}
		if err = b.deltaDirs(ctx, child, src, from, to, name, empty, wc, requested); err != nil {
			return err
		}
		return child.Close(ctx)
	}
	var file delta.FileEditor
	if related {
		file, err = dir.OpenFile(ctx, name, src.Revision())
	} else {
		file, src, from, err = b.addFileSmartly(ctx, dir, name, to)
	}
	if err != nil {
		return err
	}
	return b.deltaFiles(ctx, file, src, from, to, token)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_dirs (svn_fs_dir_entries)
func reportEntries(ctx context.Context, root fs.Root, name string) (map[string]svn.NodeKind, error) {
	if name == "" {
		return nil, nil
	}
	entries, err := root.DirEntries(ctx, name)
	if err != nil {
		return nil, err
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
func (b *Report) deltaDirs(ctx context.Context, dir delta.DirEditor, src fs.Root, from, to, name string, empty bool, wc, requested svn.Depth) error {
	base := from
	if empty {
		base = ""
	}
	if err := b.deltaProps(ctx, src, base, to, "", dir.ChangeProp); err != nil {
		return err
	}
	if requested == svn.DepthEmpty {
		return b.skipPathInfo(name)
	}
	old, err := reportEntries(ctx, src, base)
	if err != nil {
		return err
	}
	entries, err := reportEntries(ctx, b.root, to)
	if err != nil {
		return err
	}
	// Consume explicit reports (and intermediate directories) before
	// reconciling unreported children at their inherited revision.
	for b.relevant(name) {
		child, info, fetchPathInfoErr := b.fetchPathInfo(name)
		if fetchPathInfoErr != nil {
			return fetchPathInfoErr
		}
		if child == "" {
			return svn.ErrReposBadRevisionReport
		}
		if info != nil && !info.rev.IsValid() && info.depth != svn.DepthExclude {
			delete(old, child)
			continue
		}
		out := path.Join(name, child)
		sk, tk := old[child], entries[child]
		excluded := info != nil && info.depth == svn.DepthExclude
		skipDir := requested == svn.DepthFiles && (sk == svn.NodeDir || tk == svn.NodeDir)
		if !excluded && !skipDir {
			source := ""
			if from != "" {
				source = path.Join(from, child)
			}
			depth := below(wc)
			if info != nil {
				depth = info.depth
			}
			if fetchPathInfoErr = b.updateEntry(ctx, dir, src, source, sk, path.Join(to, child), tk, out, info, depth, below(requested)); fetchPathInfoErr != nil {
				return fetchPathInfoErr
			}
		}
		if fetchPathInfoErr = b.skipPathInfo(out); fetchPathInfoErr != nil {
			return fetchPathInfoErr
		}
		delete(entries, child)
		if !excluded || tk != svn.NodeNone {
			delete(old, child)
		}
	}
	for _, child := range reportKeys(old) {
		if entries[child] != svn.NodeNone {
			continue
		}
		kind := old[child]
		if kind == svn.NodeFile && wc < svn.DepthFiles || kind == svn.NodeDir && (wc < svn.DepthImmediates || requested == svn.DepthFiles) {
			continue
		}
		if err = b.deleteEntry(ctx, dir, path.Join(name, child), path.Join(to, child), src.Revision(), false); err != nil {
			return err
		}
	}
	ordered, err := b.optimalOrder(ctx, to, entries)
	if err != nil {
		return err
	}
	for _, child := range ordered {
		tk := entries[child]
		sk := svn.NodeNone
		source := ""
		if !depthUpgrade(wc, requested, tk) {
			if tk == svn.NodeFile && requested == svn.DepthUnknown && wc < svn.DepthFiles {
				continue
			}
			if tk == svn.NodeDir && (wc < svn.DepthImmediates || requested == svn.DepthFiles) {
				continue
			}
			sk = old[child]
			if sk != svn.NodeNone {
				source = path.Join(from, child)
			}
		}
		if err = b.updateEntry(ctx, dir, src, source, sk, path.Join(to, child), tk, path.Join(name, child), nil, below(wc), below(requested)); err != nil {
			return err
		}
	}
	return nil
}
