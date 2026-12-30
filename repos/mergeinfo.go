package repos

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type mergeinfoChange struct {
	added   mergeinfo.Rangelist
	deleted mergeinfo.Rangelist
}

// MergeinfoChanges collects ranges added to or removed from the effective mergeinfo of the targets.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): get_merged_mergeinfo.
func (repository *Repository) MergeinfoChanges(ctx context.Context, revision svn.Revnum, targetPaths []string) (map[string]mergeinfo.Rangelist, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if slices.ContainsFunc(targetPaths, invalidEditPath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	result := make(mergeinfo.Mergeinfo)
	if revision == 0 {
		return result, nil
	}
	current, resolved, err := repository.Root(ctx, revision)
	if err != nil || resolved == 0 {
		return result, err
	}
	changes, err := current.PathsChanged(ctx)
	if err != nil {
		return nil, err
	}
	return repository.collectTargetsMergeinfoDelta(ctx, current, resolved, changes, targetPaths, result)
}

func (repository *Repository) collectTargetsMergeinfoDelta(ctx context.Context, current fs.Root, resolved svn.Revnum, changes map[string]fs.PathChange, targetPaths []string, result mergeinfo.Mergeinfo) (mergeinfo.Mergeinfo, error) {
	var previous fs.Root
	for _, target := range targetPaths {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		name := "/" + clean(target)
		ok, authzErr := repository.readable(ctx, name)
		if authzErr != nil {
			return nil, authzErr
		}
		if !ok || !ancestorPropsChanged(changes, name) {
			continue
		}
		if previous == nil {
			var rootErr error
			previous, _, rootErr = repository.Root(ctx, resolved-1)
			if rootErr != nil {
				return nil, rootErr
			}
		}
		delta, err := targetMergeinfoChanges(ctx, previous, current, name)
		if err != nil {
			return nil, err
		}
		if delta != nil {
			result = mergeinfo.Merge(result, delta)
		}
	}
	return result, nil
}

func ancestorPropsChanged(changes map[string]fs.PathChange, name string) bool {
	for changed, c := range changes {
		if c.PropsModified && svnpath.FspathIsAncestor(changed, name) {
			return true
		}
	}
	return false
}

func targetMergeinfoChanges(ctx context.Context, previous, current fs.Root, name string) (mergeinfo.Mergeinfo, error) {
	kind, err := previous.CheckPath(ctx, name)
	if err != nil || kind == svn.NodeNone {
		return nil, err
	}
	before, err := inheritedMergeinfo(ctx, previous, name)
	if err == nil {
		var after mergeinfo.Mergeinfo
		after, err = inheritedMergeinfo(ctx, current, name)
		if err == nil {
			deleted, added := mergeinfo.Diff(before, after, false)
			return mergeinfo.Merge(added, deleted), nil
		}
	}
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil
	}
	return nil, err
}

func inheritedMergeinfo(ctx context.Context, root fs.Root, name string) (mergeinfo.Mergeinfo, error) {
	name = "/" + clean(name)
	for parent := name; ; parent = path.Dir(parent) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := nodeMergeinfo(ctx, root, parent)
		if err != nil {
			return nil, err
		}
		if info != nil {
			if parent == name {
				return info, nil
			}
			return adjustMergeinfo(info, strings.TrimPrefix(name, parent)), nil
		}
		if parent == "/" {
			return nil, nil
		}
	}
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): fs_mergeinfo_changed, get_combined_mergeinfo_changes.
func (repository *Repository) mergeinfoChanges(ctx context.Context, current fs.Root, changes map[string]fs.PathChange, targetPaths []string) (map[string]mergeinfoChange, error) {
	if len(changes) == 0 || current.Revision() <= 0 {
		return make(map[string]mergeinfoChange), nil
	}
	previous, _, err := repository.Root(ctx, current.Revision()-1)
	if err != nil {
		return nil, err
	}
	diff := mergeinfoComparison{previous: previous, current: current, targets: targetPaths, result: make(map[string]mergeinfoChange)}
	for changedPath, change := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !change.PropsModified || change.Kind == fs.ChangeDelete {
			continue
		}
		base, basePath, err := repository.mergeinfoBase(ctx, previous, current, changedPath, change)
		if err != nil {
			return nil, err
		}
		before, err := nodeMergeinfo(ctx, base, basePath)
		var after mergeinfo.Mergeinfo
		if err == nil {
			after, err = nodeMergeinfo(ctx, current, changedPath)
		}
		if errors.Is(err, svn.ErrMergeinfoParseError) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err = diff.collect(ctx, base, basePath, changedPath, before, after); err != nil {
			return nil, err
		}
	}
	return diff.result, nil
}

// Compare a copied node against its source, including copies of its parent.
func (repository *Repository) mergeinfoBase(ctx context.Context, previous, current fs.Root, changedPath string, change fs.PathChange) (fs.Root, string, error) {
	if change.Kind == fs.ChangeAdd || change.Kind == fs.ChangeReplace {
		if !change.CopyFromRev.IsValid() {
			return nil, changedPath, nil
		}
		base, _, err := repository.Root(ctx, change.CopyFromRev)
		return base, change.CopyFromPath, err
	}
	if change.Kind == fs.ChangeModify {
		appeared, prev, err := repository.previousLocation(ctx, current, changedPath)
		if err != nil {
			return nil, "", err
		}
		if appeared == current.Revision() {
			base, _, rootErr := repository.Root(ctx, prev.Revision)
			return base, prev.Path, rootErr
		}
	}
	return previous, changedPath, nil
}

type mergeinfoComparison struct {
	previous, current fs.Root
	targets           []string
	result            map[string]mergeinfoChange
}

func (diff *mergeinfoComparison) collect(ctx context.Context, base fs.Root, basePath, changedPath string, before, after mergeinfo.Mergeinfo) error {
	var err error
	if before == nil && after == nil {
		return nil
	}
	if before == nil && base != nil {
		before, err = inheritedMergeinfo(ctx, base, basePath)
	} else if after == nil {
		after, err = inheritedMergeinfo(ctx, diff.current, changedPath)
	}
	if err != nil {
		return err
	}
	for _, target := range diff.targets {
		if svnpath.FspathIsAncestor(target, changedPath) {
			diff.addRanges(before, after)
			continue
		}
		// Issue #4022: a first inherited mergeinfo value isn't a merge on the child.
		if len(before) == 0 || !svnpath.FspathIsAncestor(changedPath, target) {
			continue
		}
		from, err := inheritedMergeinfo(ctx, diff.previous, target)
		if err != nil {
			return err
		}
		to, err := inheritedMergeinfo(ctx, diff.current, target)
		if err != nil {
			return err
		}
		diff.addRanges(from, to)
	}
	return nil
}

func (diff *mergeinfoComparison) addRanges(from, to mergeinfo.Mergeinfo) {
	deleted, added := mergeinfo.Diff(from, to, false)
	for source, ranges := range added {
		item := diff.result[source]
		item.added = mergeinfo.MergeRangelists(item.added, ranges)
		diff.result[source] = item
	}
	for source, ranges := range deleted {
		item := diff.result[source]
		item.deleted = mergeinfo.MergeRangelists(item.deleted, ranges)
		diff.result[source] = item
	}
}

func nodeMergeinfo(ctx context.Context, root fs.Root, nodePath string) (mergeinfo.Mergeinfo, error) {
	if root == nil {
		return nil, nil
	}
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil || kind == svn.NodeNone {
		return nil, err
	}
	props, err := root.NodeProps(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found {
		return nil, nil
	}
	return mergeinfo.Parse(string(raw))
}

// FSFS tree.c: get_mergeinfo_for_path_internal calls svn_mergeinfo_inheritable2
// and svn_fs__append_to_merged_froms only when inheriting from an ancestor.
func adjustMergeinfo(info mergeinfo.Mergeinfo, suffix string) mergeinfo.Mergeinfo {
	result := make(mergeinfo.Mergeinfo)
	for source, ranges := range mergeinfo.InheritableMergeinfo(info) {
		result[path.Join(source, suffix)] = ranges
	}
	return result
}

// GetMergeinfo returns mergeinfo for readable paths under the requested
// inheritance rules. If descendants is true, it also includes explicit
// mergeinfo below each target.
//
// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_get_mergeinfo2.
func (repository *Repository) GetMergeinfo(ctx context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if slices.ContainsFunc(paths, invalidEditPath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	root, _, err := repository.Root(ctx, revision)
	if err != nil {
		return nil, err
	}
	result := make(map[string]mergeinfo.Mergeinfo)
	for _, nodePath := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target := clean(nodePath)
		ok, authzErr := repository.readable(ctx, target)
		if authzErr != nil {
			return nil, authzErr
		}
		if !ok {
			continue
		}
		info, err := mergeinfoForPath(ctx, root, target, inheritance)
		if err != nil {
			return nil, err
		}
		if info != nil {
			result[nodePath] = info
		}
		if descendants {
			if err := repository.copyReadableDescendantMergeinfo(ctx, root, target, result); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

type filteredMergeinfoRoot interface {
	MergeinfoFiltered(ctx context.Context, nodePath string, descendants bool, readable func(context.Context, string) (bool, error)) (map[string]mergeinfo.Mergeinfo, error)
}

func (repository *Repository) copyReadableDescendantMergeinfo(ctx context.Context, root fs.Root, target string, dst map[string]mergeinfo.Mergeinfo) error {
	if repository.readHistory == nil {
		catalog, err := root.Mergeinfo(ctx, target, true)
		if err != nil {
			return err
		}
		delete(catalog, target)
		maps.Copy(dst, catalog)
		return nil
	}
	descReadable := func(checkCtx context.Context, relPath string) (bool, error) {
		if relPath == target {
			return false, nil
		}
		return repository.readable(checkCtx, relPath)
	}
	if filtered, ok := root.(filteredMergeinfoRoot); ok {
		catalog, err := filtered.MergeinfoFiltered(ctx, target, true, descReadable)
		if err != nil {
			return err
		}
		maps.Copy(dst, catalog)
		return nil
	}
	return repository.walkReadableDescendantMergeinfo(ctx, root, target, dst)
}

func (repository *Repository) walkReadableDescendantMergeinfo(ctx context.Context, root fs.Root, dir string, dst map[string]mergeinfo.Mergeinfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	kind, err := root.CheckPath(ctx, dir)
	if err != nil || kind != svn.NodeDir {
		return err
	}
	entries, err := root.DirEntries(ctx, dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		child := path.Join(dir, entry.Name)
		if err = repository.collectReadableNodeMergeinfo(ctx, root, child, dst); err != nil {
			return err
		}
		if entry.Kind == svn.NodeDir {
			if err = repository.walkReadableDescendantMergeinfo(ctx, root, child, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

func (repository *Repository) collectReadableNodeMergeinfo(ctx context.Context, root fs.Root, child string, dst map[string]mergeinfo.Mergeinfo) error {
	ok, err := repository.readable(ctx, child)
	if err != nil || !ok {
		return err
	}
	props, err := root.NodeProps(ctx, child)
	if err != nil {
		return err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found {
		return nil
	}
	parsed, err := mergeinfo.Parse(string(raw))
	if err != nil {
		return err
	}
	dst[child] = parsed
	return nil
}

type inheritedMergeinfoRoot interface {
	MergeinfoForPaths(ctx context.Context, paths []string, inheritance mergeinfo.Inheritance, includeDescendants, adjustInherited bool) (mergeinfo.Catalog, error)
}

func mergeinfoForPath(ctx context.Context, root fs.Root, target string, inheritance mergeinfo.Inheritance) (mergeinfo.Mergeinfo, error) {
	if fast, ok := root.(inheritedMergeinfoRoot); ok {
		cat, err := fast.MergeinfoForPaths(ctx, []string{target}, inheritance, false, true)
		if err != nil {
			return nil, err
		}
		return cat[target], nil
	}
	targetFS := "/"
	if target != "" {
		targetFS = "/" + target
	}
	for currentFS := targetFS; ; currentFS = svnpath.FspathDirname(currentFS) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		props, err := root.NodeProps(ctx, currentFS)
		if err != nil {
			return nil, err
		}
		raw, ok := props[svnprops.Mergeinfo]
		if ok && (currentFS != targetFS || inheritance != mergeinfo.InheritanceNearestAncestor) {
			return parsePathMergeinfo(raw, strings.TrimPrefix(currentFS, "/"), target)
		}
		if inheritance == mergeinfo.InheritanceExplicit || currentFS == "/" {
			return nil, nil
		}
	}
}

func parsePathMergeinfo(raw []byte, current, target string) (mergeinfo.Mergeinfo, error) {
	info, err := mergeinfo.Parse(string(raw))
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil // FSFS issue #3896: invalid mergeinfo masks ancestors.
	}
	if err != nil {
		return nil, err
	}
	if current != target {
		info = adjustMergeinfo(info, strings.TrimPrefix(target, current))
	}
	return info, nil
}
