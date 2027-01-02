package fsfs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func projectInheritedMergeinfo(info mergeinfo.Mergeinfo, suffix string) mergeinfo.Mergeinfo {
	projected := make(mergeinfo.Mergeinfo)
	for source, ranges := range mergeinfo.InheritableMergeinfo(info) {
		projected[path.Join(source, suffix)] = ranges
	}
	return projected
}

type mergeinfoWalkState struct {
	nearestNode NodeRevision
	nearestPath string
	nearestRaw  []byte
	hasNearest  bool
	targetNode  NodeRevision
	targetRaw   []byte
	hasTarget   bool
}

func (root *Root) loadExplicitMergeinfoRaw(ctx context.Context, node NodeRevision, trustCounts bool) ([]byte, bool, error) {
	if trustCounts && !node.MergeinfoHere {
		return nil, false, nil
	}
	if node.Properties == nil {
		if trustCounts {
			return nil, false, svn.NewError(svn.ErrFSCorrupt, "missing properties on minfo-here node")
		}
		return nil, false, nil
	}
	props, err := root.rawNodeProps(ctx, node)
	if err != nil {
		return nil, false, err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found && trustCounts {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "missing svn:mergeinfo on minfo-here node")
	}
	return raw, found, nil
}

func (root *Root) stepMergeinfoChild(ctx context.Context, parent NodeRevision, name, cleaned string, trustCounts bool) (NodeRevision, error) {
	if parent.Kind != svn.NodeDir {
		return NodeRevision{}, svn.NewError(svn.ErrFSNotDirectory, cleaned)
	}
	entries, err := root.directoryEntries(ctx, parent)
	if err != nil {
		return NodeRevision{}, err
	}
	entry, ok := entries[name]
	if !ok {
		return NodeRevision{}, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: revision %d, path '%s'", root.revision, cleaned))
	}
	child, err := root.filesystem.readNode(ctx, entry.id)
	if err != nil {
		return NodeRevision{}, err
	}
	if trustCounts && !validNodeMergeinfoCounts(child) {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return child, nil
}

func (root *Root) walkMergeinfoAncestry(
	ctx context.Context,
	cleaned string,
	inheritance mergeinfo.Inheritance,
	trustCounts bool,
) (mergeinfoWalkState, error) {
	var st mergeinfoWalkState
	node := root.root
	if trustCounts && !validNodeMergeinfoCounts(node) {
		return st, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	// Slice prefixes of cleaned directly instead of rebuilding curPath with
	// path.Join on every depth step (avoiding O(depth^2) string copying).
	for rest := cleaned[1:]; rest != ""; {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		curPath := cleaned[:max(1, len(cleaned)-len(rest)-1)]
		if err := root.recordAncestorMergeinfo(ctx, node, curPath, inheritance, trustCounts, &st); err != nil {
			return st, err
		}
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		var stepErr error
		node, stepErr = root.stepMergeinfoChild(ctx, node, name, cleaned, trustCounts)
		if stepErr != nil {
			return st, stepErr
		}
	}
	st.targetNode = node
	if inheritance != mergeinfo.InheritanceNearestAncestor {
		raw, found, err := root.loadExplicitMergeinfoRaw(ctx, node, trustCounts)
		if err != nil {
			return st, err
		}
		st.targetRaw, st.hasTarget = raw, found
	}
	return st, nil
}

func (root *Root) recordAncestorMergeinfo(
	ctx context.Context,
	node NodeRevision,
	curPath string,
	inheritance mergeinfo.Inheritance,
	trustCounts bool,
	st *mergeinfoWalkState,
) error {
	if inheritance == mergeinfo.InheritanceExplicit {
		return nil
	}
	if trustCounts {
		if node.MergeinfoHere {
			st.nearestNode, st.nearestPath, st.hasNearest = node, curPath, true
		}
		return nil
	}
	raw, found, err := root.loadExplicitMergeinfoRaw(ctx, node, false)
	if err != nil {
		return err
	}
	if found {
		st.nearestNode, st.nearestPath, st.nearestRaw, st.hasNearest = node, curPath, raw, true
	}
	return nil
}

func (root *Root) selectWalkedMergeinfo(
	ctx context.Context,
	cleaned string,
	st mergeinfoWalkState,
	inheritance mergeinfo.Inheritance,
	adjustInherited, trustCounts bool,
) (mergeinfo.Mergeinfo, error) {
	useTarget := false
	useNearest := false
	switch inheritance {
	case mergeinfo.InheritanceExplicit:
		useTarget = st.hasTarget
	case mergeinfo.InheritanceInherited:
		if st.hasTarget {
			useTarget = true
		} else {
			useNearest = st.hasNearest
		}
	case mergeinfo.InheritanceNearestAncestor:
		useNearest = st.hasNearest
	}
	if !useTarget && !useNearest {
		return nil, nil
	}
	raw := st.targetRaw
	chosenPath := cleaned
	if useNearest {
		chosenPath = st.nearestPath
		raw = st.nearestRaw
		if trustCounts {
			var found bool
			var err error
			raw, found, err = root.loadExplicitMergeinfoRaw(ctx, st.nearestNode, true)
			if err != nil || !found {
				return nil, err
			}
		}
	}
	parsed, err := mergeinfo.Parse(string(raw))
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil // Subversion Issue #3896: malformed mergeinfo masks ancestors.
	}
	if err != nil {
		return nil, err
	}
	if chosenPath != cleaned && adjustInherited {
		suffix := strings.TrimPrefix(strings.TrimPrefix(cleaned, chosenPath), "/")
		return projectInheritedMergeinfo(parsed, suffix), nil
	}
	return parsed, nil
}

// MergeinfoForPaths resolves explicit, inherited, or nearest-ancestor mergeinfo
// across paths in a single O(depth) top-down DAG pass per target (porting
// Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:svn_fs_fs__get_mergeinfo).
func (root *Root) MergeinfoForPaths(
	ctx context.Context,
	paths []string,
	inheritance mergeinfo.Inheritance,
	includeDescendants, adjustInherited bool,
) (mergeinfo.Catalog, error) {
	if root == nil || root.filesystem == nil || inheritance > mergeinfo.InheritanceNearestAncestor {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanedPaths := make([]string, len(paths))
	for i, p := range paths {
		cleaned, err := cleanPath(p)
		if err != nil {
			return nil, err
		}
		cleanedPaths[i] = cleaned
	}
	trustCounts := root.filesystem.format.Number >= minMergeinfoFormat && root.filesystem.format.Layout == LayoutSharded
	catalog := make(mergeinfo.Catalog)
	for _, cleaned := range cleanedPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st, err := root.walkMergeinfoAncestry(ctx, cleaned, inheritance, trustCounts)
		if err != nil {
			return nil, err
		}
		info, err := root.selectWalkedMergeinfo(ctx, cleaned, st, inheritance, adjustInherited, trustCounts)
		if err != nil {
			return nil, err
		}
		if info != nil {
			catalog[strings.TrimPrefix(cleaned, "/")] = info
		}
		if err = root.collectTargetDescendantsMergeinfo(ctx, cleaned, st.targetNode, includeDescendants, trustCounts, catalog); err != nil {
			return nil, err
		}
	}
	return catalog, nil
}

func (root *Root) collectTargetDescendantsMergeinfo(
	ctx context.Context,
	cleaned string,
	targetNode NodeRevision,
	includeDescendants, trustCounts bool,
	catalog mergeinfo.Catalog,
) error {
	if !includeDescendants || targetNode.Kind != svn.NodeDir {
		return nil
	}
	remaining := targetNode.MergeinfoCount
	if trustCounts {
		if targetNode.MergeinfoHere {
			remaining--
		}
		if remaining <= 0 {
			return nil
		}
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:crawl_directory_dag_for_mergeinfo
	// suppresses SVN_ERR_MERGEINFO_PARSE_ERROR per descendant node (Issue #3896)
	// while continuing to collect valid siblings and deeper descendants.
	return root.collectChildrenMergeinfo(ctx, cleaned, targetNode, trustCounts, true, remaining, nil, catalog, 0)
}

// Mergeinfo returns explicit mergeinfo on nodePath and, when descendants is true, on its descendants.
func (root *Root) Mergeinfo(ctx context.Context, nodePath string, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	return root.MergeinfoFiltered(ctx, nodePath, descendants, nil)
}

// MergeinfoFiltered returns explicit mergeinfo on readable nodes at nodePath and,
// when descendants is true, below it. When readable is non-nil, it is checked
// before loading or parsing a node's properties so unreadable nodes (including
// any with malformed svn:mergeinfo) are omitted without error while readable
// descendants under unreadable directories remain discoverable.
func (root *Root) MergeinfoFiltered(ctx context.Context, nodePath string, descendants bool, readable func(context.Context, string) (bool, error)) (map[string]mergeinfo.Mergeinfo, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	node, err := root.nodeAt(ctx, cleaned)
	if err != nil {
		return nil, err
	}
	result := make(map[string]mergeinfo.Mergeinfo)
	// Sharded repositories are always created at format >= 3 (in-place upgrades
	// from format 1/2 preserve LayoutLinear), where FSFS requires accurate
	// minfo-cnt and minfo-here headers on every noderev (enforced by Apache
	// verify.c E160004 and relied on unconditionally by libsvn_fs_fs/tree.c:3835-3960;
	// because low_level.c omits minfo-cnt when count == 0, zero-mergeinfo trees
	// have no minfo-cnt header on root and cannot fall back to O(N) full scans
	// without scanning every node on every merge/log -g query). Linear repositories
	// fall back to full scanning so pre-upgrade format 1/2 revisions work too.
	trustCounts := root.filesystem.format.Number >= minMergeinfoFormat && root.filesystem.format.Layout == LayoutSharded
	if err := root.collectMergeinfoDAG(ctx, cleaned, node, descendants, trustCounts, false, readable, result, 0); err != nil {
		return nil, err
	}
	return result, nil
}

func sortedDirectoryNames(entries map[string]directoryEntry, scratch *[stackSortedDirKeySlots]string) []string {
	var names []string
	if len(entries) <= len(scratch) {
		names = scratch[:0]
	} else {
		names = make([]string, 0, len(entries))
	}
	for name := range maps.Keys(entries) {
		names = append(names, name)
	}
	if len(names) > 1 {
		slices.Sort(names)
	}
	return names
}

func validNodeMergeinfoCounts(node NodeRevision) bool {
	if node.MergeinfoCount < 0 {
		return false
	}
	if node.Kind != svn.NodeDir {
		if node.MergeinfoHere {
			return node.MergeinfoCount == 1
		}
		return node.MergeinfoCount == 0
	}
	return !node.MergeinfoHere || node.MergeinfoCount >= 1
}

func (root *Root) collectMergeinfoDAG(
	ctx context.Context,
	nodePath string,
	node NodeRevision,
	descendants, trustCounts, ignoreParseErr bool,
	readable func(context.Context, string) (bool, error),
	result map[string]mergeinfo.Mergeinfo,
	depth int,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTxnTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "mergeinfo traversal exceeds maximum directory depth")
	}
	if trustCounts {
		if !validNodeMergeinfoCounts(node) {
			return svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
		}
		if node.MergeinfoCount <= 0 {
			return nil
		}
	}
	if node.Properties != nil && (!trustCounts || node.MergeinfoHere) {
		if propErr := root.collectNodeMergeinfo(ctx, nodePath, node, ignoreParseErr, readable, result); propErr != nil {
			return propErr
		}
	}
	if !descendants || node.Kind != svn.NodeDir {
		return nil
	}
	remaining := node.MergeinfoCount
	if trustCounts {
		if node.MergeinfoHere {
			remaining--
		}
		if remaining <= 0 {
			return nil
		}
	}
	return root.collectChildrenMergeinfo(ctx, nodePath, node, trustCounts, ignoreParseErr, remaining, readable, result, depth)
}

func (root *Root) collectChildrenMergeinfo(
	ctx context.Context,
	nodePath string,
	node NodeRevision,
	trustCounts, ignoreParseErr bool,
	remaining int64,
	readable func(context.Context, string) (bool, error),
	result map[string]mergeinfo.Mergeinfo,
	depth int,
) error {
	entries, err := root.directoryEntries(ctx, node)
	if err != nil {
		return err
	}
	var scratch [stackSortedDirKeySlots]string
	for _, name := range sortedDirectoryNames(entries, &scratch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		child, readErr := root.filesystem.readNode(ctx, entries[name].id)
		if readErr != nil {
			return readErr
		}
		skip, countErr := checkChildMergeinfoStep(child, trustCounts, remaining)
		if countErr != nil {
			return countErr
		}
		if skip {
			continue
		}
		if stepErr := root.collectMergeinfoDAG(ctx, path.Join(nodePath, name), child, true, trustCounts, ignoreParseErr, readable, result, depth+1); stepErr != nil {
			return stepErr
		}
		if trustCounts {
			remaining -= child.MergeinfoCount
			if remaining == 0 {
				break
			}
		}
	}
	if trustCounts && remaining != 0 {
		return svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return nil
}

func checkChildMergeinfoStep(child NodeRevision, trustCounts bool, remaining int64) (bool, error) {
	if !trustCounts {
		return false, nil
	}
	if !validNodeMergeinfoCounts(child) || child.MergeinfoCount > remaining {
		return false, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return child.MergeinfoCount == 0, nil
}

func (root *Root) collectNodeMergeinfo(ctx context.Context, nodePath string, node NodeRevision, ignoreParseErr bool, readable func(context.Context, string) (bool, error), result map[string]mergeinfo.Mergeinfo) error {
	relPath := strings.TrimPrefix(nodePath, "/")
	if readable != nil {
		ok, err := readable(ctx, relPath)
		if err != nil || !ok {
			return err
		}
	}
	props, err := root.rawNodeProps(ctx, node)
	if err != nil || len(props) == 0 {
		return err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found {
		return nil
	}
	parsed, err := mergeinfo.Parse(string(raw))
	if err != nil {
		if ignoreParseErr && errors.Is(err, svn.ErrMergeinfoParseError) {
			return nil
		}
		return err
	}
	result[relPath] = parsed
	return nil
}
