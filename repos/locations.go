package repos

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// GetDeletedRev finds the first revision that deleted or replaced nodePath in the range.
// It returns svn.InvalidRevnum if no such change is found.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_deleted_rev.
func (repository *Repository) GetDeletedRev(ctx context.Context, nodePath string, peg, end svn.Revnum) (svn.Revnum, error) {
	if repository == nil || repository.fs == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return svn.InvalidRevnum, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	if !peg.IsValid() || !end.IsValid() {
		return svn.InvalidRevnum, svn.ErrFSNoSuchRevision
	}
	if peg > end {
		peg, end = end, peg
	}
	root, err := repository.fs.RevisionRoot(ctx, peg)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil || kind == svn.NodeNone {
		return svn.InvalidRevnum, err
	}

	// At the same path, a new origin or a later copy (even of itself)
	// means the original node has been replaced.
	deleted := func(rev svn.Revnum) (bool, error) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		revRoot, revErr := repository.fs.RevisionRoot(ctx, rev)
		if revErr != nil {
			return false, revErr
		}
		revKind, revErr := revRoot.CheckPath(ctx, nodePath)
		if revErr != nil || revKind == svn.NodeNone {
			return true, revErr
		}
		_, copied, revErr := revRoot.ClosestCopy(ctx, nodePath)
		if revErr != nil || copied > peg {
			return true, revErr
		}
		origin, revErr := revRoot.NodeOrigin(ctx, nodePath)
		return origin > peg, revErr
	}
	return firstDeletedRev(peg, end, deleted)
}

func firstDeletedRev(peg, end svn.Revnum, deleted func(svn.Revnum) (bool, error)) (svn.Revnum, error) {
	if gone, err := deleted(end); err != nil || !gone {
		return svn.InvalidRevnum, err
	}
	for lo := peg; end-lo > 1; {
		mid := lo + (end-lo)/2
		gone, err := deleted(mid)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if gone {
			end = mid
		} else {
			lo = mid
		}
	}
	return end, nil
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos__prev_location
func (repository *Repository) previousLocation(ctx context.Context, root fs.Root, name string) (svn.Revnum, fs.HistoryEntry, error) {
	copyPath, appeared, err := root.ClosestCopy(ctx, name)
	if err != nil || !appeared.IsValid() {
		return svn.InvalidRevnum, fs.HistoryEntry{}, err
	}
	// ClosestCopy can report a parent directory copied before this child was added.
	origin, err := root.NodeOrigin(ctx, name)
	if err != nil || origin >= appeared {
		return svn.InvalidRevnum, fs.HistoryEntry{}, err
	}
	return repository.copyLocation(ctx, name, copyPath, appeared)
}

func (repository *Repository) copyLocation(ctx context.Context, name, copyPath string, appeared svn.Revnum) (svn.Revnum, fs.HistoryEntry, error) {
	dst, err := repository.fs.RevisionRoot(ctx, appeared)
	if err != nil {
		return svn.InvalidRevnum, fs.HistoryEntry{}, err
	}
	changes, err := dst.PathsChanged(ctx)
	if err != nil {
		return svn.InvalidRevnum, fs.HistoryEntry{}, err
	}
	change, ok := changes[copyPath]
	if !ok {
		change = changes[clean(copyPath)]
	}
	if change.CopyFromPath == "" || !change.CopyFromRev.IsValid() || change.CopyFromRev >= appeared {
		return svn.InvalidRevnum, fs.HistoryEntry{}, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid copy source for %s@%d", copyPath, appeared))
	}
	source := path.Join("/", change.CopyFromPath, strings.TrimPrefix(name, copyPath))
	return appeared, fs.HistoryEntry{Path: source, Revision: change.CopyFromRev}, nil
}

// GetLocations traces nodePath at peg through copies to the requested revisions.
// Revisions outside its visible history are omitted.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_trace_node_locations
func (repository *Repository) GetLocations(ctx context.Context, nodePath string, peg svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	root, peg, err := repository.Root(ctx, peg)
	if err != nil {
		return nil, err
	}
	name := "/" + clean(nodePath)
	if err = repository.requireReadable(ctx, name); err != nil {
		return nil, err
	}
	pending := slices.Clone(revisions)
	slices.Sort(pending)
	slices.Reverse(pending)
	root, pending, err = repository.youngestDescendant(ctx, root, name, peg, pending)
	if err != nil {
		return nil, err
	}
	if err = repository.requireReadable(ctx, name); err != nil {
		return nil, err
	}
	return repository.traceLocations(ctx, root, name, pending)
}

// Start at the youngest requested descendant of the peg, if any.
func (repository *Repository) youngestDescendant(ctx context.Context, root fs.Root, name string, peg svn.Revnum, pending []svn.Revnum) (fs.Root, []svn.Revnum, error) {
	for len(pending) > 0 && pending[0] > peg {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		future, err := repository.fs.RevisionRoot(ctx, pending[0])
		if err != nil {
			return nil, nil, err
		}
		history, err := future.NodeHistory(ctx, name, true)
		if err != nil {
			return nil, nil, err
		}
		i := slices.IndexFunc(history, func(entry fs.HistoryEntry) bool { return entry.Revision <= peg })
		if i >= 0 && history[i].Path == name {
			root = future
		}
		if root.Revision() > peg {
			break
		}
		pending = pending[1:]
	}
	return root, pending, nil
}

func (repository *Repository) traceLocations(ctx context.Context, root fs.Root, name string, pending []svn.Revnum) (map[svn.Revnum]string, error) {
	result := make(map[svn.Revnum]string)
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		appeared, prev, err := repository.previousLocation(ctx, root, name)
		if err != nil {
			return nil, err
		}
		if !appeared.IsValid() {
			break
		}
		pending = recordCopyLocations(result, pending, name, appeared, prev.Revision)
		name = prev.Path
		ok, err := repository.readable(ctx, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return result, nil
		}
		root, err = repository.fs.RevisionRoot(ctx, prev.Revision)
		if err != nil {
			return nil, err
		}
	}
	return repository.traceNodeID(ctx, root, name, pending, result)
}

// Record revisions on the copy and skip the gap back to its source.
func recordCopyLocations(result map[svn.Revnum]string, pending []svn.Revnum, name string, appeared, source svn.Revnum) []svn.Revnum {
	for len(pending) > 0 && pending[0] >= appeared {
		result[pending[0]] = name
		pending = pending[1:]
	}
	for len(pending) > 0 && pending[0] > source {
		pending = pending[1:]
	}
	return pending
}

func (repository *Repository) traceNodeID(ctx context.Context, root fs.Root, name string, pending []svn.Revnum, result map[svn.Revnum]string) (map[svn.Revnum]string, error) {
	id, err := root.NodeID(ctx, name)
	if err != nil {
		return nil, err
	}
	for _, rev := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidate, err := repository.fs.RevisionRoot(ctx, rev)
		if err != nil {
			return nil, err
		}
		kind, err := candidate.CheckPath(ctx, name)
		if err != nil {
			return nil, err
		}
		if kind == svn.NodeNone {
			break
		}
		other, err := candidate.NodeID(ctx, name)
		if err != nil {
			return nil, err
		}
		if other != id {
			break
		}
		result[rev] = name
	}
	return result, nil
}

// GetLocationSegments reports contiguous path ranges from start back to end.
// Gaps between a copy and its source are reported with an empty path.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_node_location_segments
func (repository *Repository) GetLocationSegments(ctx context.Context, nodePath string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	root, peg, err := repository.Root(ctx, peg)
	if err != nil {
		return err
	}
	start, end = resolve(start, peg), resolve(end, 0)
	if start > peg || end > start {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("range %d:%d at peg %d", start, end, peg))
	}
	name := "/" + clean(nodePath)
	if err := repository.requireReadable(ctx, name); err != nil {
		return err
	}
	for root.Revision() >= end {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := repository.readable(ctx, name)
		if err != nil || !ok {
			return err
		}
		prev, err := repository.sendLocationSegment(ctx, root, name, start, end, handler)
		if err != nil || !prev.Revision.IsValid() {
			return err
		}
		name = prev.Path
		root, err = repository.fs.RevisionRoot(ctx, prev.Revision)
		if err != nil {
			return err
		}
	}
	return nil
}

func emitLocationSegment(handler func(ra.LocationSegment) error, start, end svn.Revnum, name string, lo, hi svn.Revnum) error {
	lo, hi = max(lo, end), min(hi, start)
	if lo > hi || handler == nil {
		return nil
	}
	return handler(ra.LocationSegment{Path: clean(name), RangeStart: lo, RangeEnd: hi})
}

func (repository *Repository) sendLocationSegment(ctx context.Context, root fs.Root, name string, start, end svn.Revnum, handler func(ra.LocationSegment) error) (fs.HistoryEntry, error) {
	appeared, prev, err := repository.previousLocation(ctx, root, name)
	if err != nil {
		return fs.HistoryEntry{}, err
	}
	if !appeared.IsValid() {
		origin, originErr := root.NodeOrigin(ctx, name)
		if originErr != nil {
			return fs.HistoryEntry{}, originErr
		}
		return fs.HistoryEntry{Revision: svn.InvalidRevnum}, emitLocationSegment(handler, start, end, name, origin, root.Revision())
	}
	if err = emitLocationSegment(handler, start, end, name, appeared, root.Revision()); err != nil {
		return fs.HistoryEntry{}, err
	}
	return prev, emitLocationSegment(handler, start, end, "", prev.Revision+1, appeared-1)
}

// GetInheritedProps lists nonempty regular properties of readable ancestors
// from the repository root down, excluding nodePath itself.
//
// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_get_inherited_props.
func (repository *Repository) GetInheritedProps(ctx context.Context, nodePath string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	cleaned := clean(nodePath)
	if err := repository.requireReadable(ctx, cleaned); err != nil {
		return nil, err
	}
	root, _, err := repository.Root(ctx, revision)
	if err != nil {
		return nil, err
	}
	kind, err := root.CheckPath(ctx, "/"+cleaned)
	if err != nil {
		return nil, err
	}
	if kind == svn.NodeNone {
		return nil, svn.NewError(svn.ErrFSNotFound, "/"+cleaned)
	}
	// libsvn_repos/fs-wrap.c:726 stops before taking the dirname of root.
	if cleaned == "" {
		return []ra.InheritedProps{}, nil
	}
	result := make([]ra.InheritedProps, 0, strings.Count(cleaned, "/")+1)
	return repository.collectAncestorInheritedProps(ctx, root, cleaned, result)
}

func (repository *Repository) collectAncestorInheritedProps(ctx context.Context, root fs.Root, cleaned string, result []ra.InheritedProps) ([]ra.InheritedProps, error) {
	full := "/" + cleaned
	for offset := -1; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ancestor := ""
		ancestorFS := "/"
		if offset >= 0 {
			ancestor = cleaned[:offset]
			ancestorFS = full[:offset+1]
		}
		ok, err := repository.readable(ctx, ancestor)
		if err != nil {
			return nil, err
		}
		if ok {
			props, propErr := regularNodeProps(ctx, root, ancestorFS)
			if propErr != nil {
				return nil, propErr
			}
			if len(props) != 0 {
				result = append(result, ra.InheritedProps{Path: ancestor, Props: props})
			}
		}
		next := strings.IndexByte(cleaned[offset+1:], '/')
		if next < 0 {
			return result, nil
		}
		offset += 1 + next
	}
}

func regularNodeProps(ctx context.Context, root fs.Root, ancestor string) (svn.Props, error) {
	props, err := root.NodeProps(ctx, ancestor)
	if err != nil {
		return nil, err
	}
	for key := range props {
		if !svn.IsRegularProp(key) {
			delete(props, key)
		}
	}
	return props, nil
}
