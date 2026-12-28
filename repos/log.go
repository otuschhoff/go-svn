package repos

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Log reports revisions affecting the requested paths in start-to-end order.
// A handler error stops traversal and is returned unchanged.
//
// Ported from subversion/libsvn_repos/log.c (1.15.0): svn_repos_get_logs5, do_logs.
func (repository *Repository) Log(ctx context.Context, options ra.LogOptions, handler func(*svn.LogEntry) error) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if slices.ContainsFunc(options.Paths, invalidEditPath) {
		return svn.ErrFSPathSyntax
	}
	ctx = nonNilContext(ctx)
	head, err := repository.Youngest(ctx)
	if err != nil {
		return err
	}
	start, end := resolve(options.Start, head), resolve(options.End, head)
	high, low := max(start, end), min(start, end)
	if high > head {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", high))
	}
	rootLog := len(options.Paths) == 1 && clean(options.Paths[0]) == "" || len(options.Paths) == 0 && !options.IncludeMerged
	if rootLog {
		if err = repository.requireReadable(ctx, "/"); err != nil {
			return err
		}
	}
	walk := logWalk{
		Repository: repository, options: options, handler: handler,
		seen: make(map[svn.Revnum]bool), active: make(map[svn.Revnum]bool),
	}
	if options.IncludeMerged {
		if err = walk.collectNaturalHistory(ctx, low, high); err != nil {
			return err
		}
	}
	if start >= end {
		walk.processed = make(mergeinfo.Mergeinfo)
	}
	if rootLog {
		return walk.logRoot(ctx, start, end)
	}
	if start < end {
		return walk.logAscending(ctx, low, high)
	}
	return walk.logHistory(ctx, options.Paths, low, high, options.Limit, false, func(rev svn.Revnum, paths []string) error {
		return walk.sendLog(ctx, rev, paths, false, false)
	})
}

func (walk *logWalk) collectNaturalHistory(ctx context.Context, low, high svn.Revnum) error {
	for _, name := range walk.options.Paths {
		err := walk.GetLocationSegments(ctx, name, high, high, low, func(segment ra.LocationSegment) error {
			if segment.Path != "" || clean(name) == "" {
				walk.natural = append(walk.natural, segment)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (walk *logWalk) logRoot(ctx context.Context, start, end svn.Revnum) error {
	step := svn.Revnum(1)
	if start > end {
		step = -1
	}
	rootTargets := []string{"/"}
	for rev, count := start, 1; ; rev, count = rev+step, count+1 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := walk.sendLog(ctx, rev, rootTargets, false, false); err != nil {
			return err
		}
		if rev == end || count == walk.options.Limit {
			return nil
		}
	}
}

func (walk *logWalk) logAscending(ctx context.Context, low, high svn.Revnum) error {
	// do_logs walks youngest first. Only ascending requests need buffering.
	// When Limit > 0, retain only the oldest Limit entries in a fixed-size ring
	// buffer so peak memory stays O(Limit) instead of O(total matching revisions).
	type result struct {
		rev   svn.Revnum
		paths []string
	}
	limit := walk.options.Limit
	var pending []result
	if limit > 0 {
		pending = make([]result, 0, limit)
	}
	next := 0 // the oldest entry of a full ring
	err := walk.logHistory(ctx, walk.options.Paths, low, high, 0, false, func(rev svn.Revnum, paths []string) error {
		cloned := slices.Clone(paths)
		if limit > 0 && len(pending) == limit {
			pending[next] = result{rev, cloned}
			next = (next + 1) % limit
			return nil
		}
		pending = append(pending, result{rev, cloned})
		return nil
	})
	if err != nil {
		return err
	}
	for step := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := pending[(next-1-step+len(pending))%len(pending)]
		if err := walk.sendLog(ctx, item.rev, item.paths, false, false); err != nil {
			return err
		}
	}
	return nil
}

// Ported from libsvn_repos/log.c: get_history, check_history. Jump to the
// last change or intervening directory copy, not every revision in between.
type logCursor struct {
	rev    svn.Revnum
	next   fs.HistoryEntry
	nodeID string
}

func (walk *logWalk) advance(ctx context.Context, c *logCursor, low svn.Revnum, merged bool) error {
	c.rev = svn.InvalidRevnum
	name, rev := c.next.Path, c.next.Revision
	if rev < low {
		return nil
	}
	root, err := walk.fs.RevisionRoot(ctx, rev)
	if err != nil {
		return err
	}
	id, err := root.NodeID(ctx, name)
	if errors.Is(err, svn.ErrFSNotFound) && (merged || c.nodeID != "") {
		return nil
	}
	if err != nil {
		return err
	}
	if c.nodeID != "" && id != c.nodeID {
		return nil
	}
	c.nodeID = id
	return walk.advanceNode(ctx, c, root, low)
}

func (walk *logWalk) advanceNode(ctx context.Context, c *logCursor, root fs.Root, low svn.Revnum) error {
	name, rev := c.next.Path, c.next.Revision
	created, err := root.NodeCreatedRevision(ctx, name)
	if err != nil {
		return err
	}
	copyPath, copied, err := root.ClosestCopy(ctx, name)
	if err != nil {
		return err
	}
	current := max(created, copied)
	if current > rev {
		return svn.ErrFSCorrupt
	}
	if current < low {
		return nil
	}
	ok, err := walk.readable(ctx, name)
	if err != nil || !ok {
		return err
	}
	c.rev = current
	c.next.Revision = current - 1
	if current == copied {
		if walk.options.StrictNodeHistory {
			c.next.Revision = svn.InvalidRevnum
			return nil
		}
		_, c.next, err = walk.copyLocation(ctx, name, copyPath, copied)
		c.nodeID = ""
	}
	return err
}

// Ported from libsvn_repos/log.c: get_path_histories, do_logs.
func (walk *logWalk) logHistory(ctx context.Context, paths []string, low, high svn.Revnum, limit int, merged bool, send func(svn.Revnum, []string) error) error {
	cursors := make([]logCursor, len(paths))
	for i, name := range paths {
		if err := walk.requireReadable(ctx, name); err != nil {
			return err
		}
		cursors[i].next = fs.HistoryEntry{Path: "/" + clean(name), Revision: high}
		cursors[i].rev = high
	}
	targetScratch := make([]string, 0, len(cursors))
	for current, count := high, 1; ; count++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var latest svn.Revnum
		var err error
		latest, targetScratch, err = walk.advanceCursors(ctx, cursors, current, low, merged, targetScratch[:0])
		if err != nil || !latest.IsValid() {
			return err
		}
		if err := send(latest, targetScratch); err != nil {
			return err
		}
		if count == limit || latest == low {
			return nil
		}
		current = latest
	}
}

func (walk *logWalk) advanceCursors(ctx context.Context, cursors []logCursor, current, low svn.Revnum, merged bool, targets []string) (svn.Revnum, []string, error) {
	latest := svn.InvalidRevnum
	for i := range cursors {
		c := &cursors[i]
		if c.rev == current {
			if err := walk.advance(ctx, c, low, merged); err != nil {
				return svn.InvalidRevnum, targets, err
			}
		}
		latest = max(latest, c.rev)
	}
	if !latest.IsValid() {
		return latest, targets, nil
	}
	for _, c := range cursors {
		if c.rev == latest {
			targets = append(targets, c.next.Path)
		}
	}
	return latest, targets, nil
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): interesting_merge.
func interestingMerge(rev svn.Revnum, changes map[string]fs.PathChange, natural []ra.LocationSegment) bool {
	if len(changes) == 0 {
		return false
	}
	first, others, found := coveringPaths(rev, natural)
	if !found {
		return true
	}
	for name := range changes {
		if !svnpath.FspathIsAncestor(first, name) && !slices.ContainsFunc(others, func(base string) bool {
			return svnpath.FspathIsAncestor(base, name)
		}) {
			return true
		}
	}
	return false
}

// coveringPaths returns the paths of the natural-history segments that cover rev. The first one
// is separate, so that the common single-segment case needs no slice.
func coveringPaths(rev svn.Revnum, natural []ra.LocationSegment) (string, []string, bool) {
	var first string
	var others []string
	found := false
	for _, seg := range natural {
		switch {
		case seg.RangeStart > rev || rev > seg.RangeEnd:
		case !found:
			first, found = seg.Path, true
		default:
			others = append(others, seg.Path)
		}
	}
	return first, others, found
}

type logWalk struct {
	*Repository
	options   ra.LogOptions
	natural   []ra.LocationSegment
	seen      map[svn.Revnum]bool
	active    map[svn.Revnum]bool
	processed mergeinfo.Mergeinfo
	pending   []svn.ChangedPath
	handler   func(*svn.LogEntry) error
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): send_log, handle_merged_revisions.
func (walk *logWalk) sendLog(ctx context.Context, rev svn.Revnum, targets []string, nested, subtractive bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Mergeinfo is user supplied and may refer back to this revision.
	if walk.active[rev] {
		return nil
	}
	changes, merged, err := walk.logChanges(ctx, rev, targets)
	if err != nil {
		return err
	}
	access, err := walk.detectChanged(ctx, changes)
	if err != nil {
		return err
	}
	// svnserve/serve.c:path_change_receiver streams changes before send_log
	// can suppress a revision. The next revision_receiver closes the list.
	if walk.options.DiscoverChangedPaths {
		walk.pending = append(walk.pending, svnChanges(changes)...)
	}
	send := !nested || !walk.seen[rev] && interestingMerge(rev, changes, walk.natural)
	if send {
		if nested {
			walk.seen[rev] = true
		}
		if err = walk.sendEntry(ctx, rev, access, subtractive, len(merged) > 0); err != nil {
			return err
		}
	}
	if len(merged) == 0 {
		return nil
	}
	walk.active[rev] = true
	err = walk.sendChildren(ctx, merged)
	delete(walk.active, rev)
	if err != nil || !send {
		return err
	}
	marker := &svn.LogEntry{Revision: svn.InvalidRevnum, RevProps: svn.Props{}, ChangedPaths: walk.pending}
	walk.pending = nil
	if walk.handler == nil {
		return nil
	}
	return walk.handler(marker)
}

func (walk *logWalk) sendEntry(ctx context.Context, rev svn.Revnum, access revisionAccess, subtractive, hasChildren bool) error {
	revProps, err := walk.visibleProps(ctx, rev, access)
	if err != nil {
		return err
	}
	revProps = filterProps(revProps, walk.options.RevProps)
	entry := &svn.LogEntry{
		Revision: rev, RevProps: revProps, Author: string(revProps[props.Author]), Message: string(revProps[props.Log]),
		SubtractiveMerge: subtractive, HasChildren: hasChildren, ChangedPaths: walk.pending,
	}
	walk.pending = nil
	entry.Date, _ = revisionDate(revProps)
	if walk.handler == nil {
		return nil
	}
	return walk.handler(entry)
}

func (walk *logWalk) logChanges(ctx context.Context, rev svn.Revnum, targets []string) (map[string]fs.PathChange, map[string]mergeinfoChange, error) {
	options := walk.options
	needChanges := options.DiscoverChangedPaths || options.IncludeMerged || walk.readHistory != nil && rev > 0
	if !needChanges {
		return nil, nil, nil
	}
	root, _, err := walk.Root(ctx, rev)
	if err != nil {
		return nil, nil, err
	}
	changes, err := root.PathsChanged(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !options.IncludeMerged || rev <= 0 {
		return changes, nil, nil
	}
	merged, err := walk.mergeinfoChanges(ctx, root, changes, targets)
	return changes, merged, err
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): reduce_search, store_search.
func (walk *logWalk) reduceSearch(source string, span mergeinfo.Range) (svn.Revnum, svn.Revnum) {
	// Keep the common endpoint of partially overlapping searches.
	low, high := span.Start+1, span.End
	for _, prev := range walk.processed[source] {
		if prev.Start <= low && prev.End > high {
			return high, low - 1
		}
		if prev.Start <= low && prev.End > low {
			low = prev.End - 1
			break
		}
		if prev.Start <= high && prev.End > high {
			high = prev.Start
			break
		}
	}
	if walk.processed != nil {
		visited := mergeinfo.Rangelist{{Start: low, End: high + 1, Inheritable: true}}
		walk.processed[source] = mergeinfo.MergeRangelists(walk.processed[source], visited)
	}
	return low, high
}

type mergeEvent struct {
	source             string
	subtractive, enter bool
}

func (e mergeEvent) apply(active map[string]struct{}) {
	if e.enter {
		active[e.source] = struct{}{}
	} else {
		delete(active, e.source)
	}
}

// mergeEvents lists, per range boundary, the sources whose merged range starts or ends there.
type mergeEvents map[svn.Revnum][]mergeEvent

func (events mergeEvents) add(source string, ranges mergeinfo.Rangelist, subtractive bool) {
	for _, span := range ranges {
		events[span.End] = append(events[span.End], mergeEvent{source, subtractive, true})
		events[span.Start] = append(events[span.Start], mergeEvent{source, subtractive, false})
	}
}

// libsvn_repos/log.c: combine_mergeinfo_path_lists, handle_merged_revisions.
// Search one band at a time: a newer revision may recursively merge a
// lower band before we reach it. Do not mark that band processed yet.
func (walk *logWalk) sendChildren(ctx context.Context, merged map[string]mergeinfoChange) error {
	events := make(mergeEvents)
	for source, delta := range merged {
		events.add(source, delta.added, false)
		events.add(source, delta.deleted, true)
	}
	bounds := slices.Sorted(maps.Keys(events))
	addedActive := make(map[string]struct{})
	deletedActive := make(map[string]struct{})
	for i := len(bounds) - 1; i > 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		span := mergeinfo.Range{Start: bounds[i-1], End: bounds[i]}
		for _, e := range events[span.End] {
			active := addedActive
			if e.subtractive {
				active = deletedActive
			}
			e.apply(active)
		}
		if err := walk.sendBand(ctx, span, addedActive, false); err != nil {
			return err
		}
		if err := walk.sendBand(ctx, span, deletedActive, true); err != nil {
			return err
		}
	}
	return nil
}

func (walk *logWalk) sendBand(ctx context.Context, span mergeinfo.Range, sources map[string]struct{}, subtractive bool) error {
	children := make(map[svn.Revnum][]string)
	for _, source := range slices.Sorted(maps.Keys(sources)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		low, high := walk.reduceSearch(source, span)
		if low > high {
			continue
		}
		err := walk.logHistory(ctx, []string{source}, low, high, 0, true, func(r svn.Revnum, paths []string) error {
			children[r] = append(children[r], paths...)
			return nil
		})
		if err != nil {
			return err
		}
	}
	revisions := slices.Sorted(maps.Keys(children))
	for _, r := range slices.Backward(revisions) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := walk.sendLog(ctx, r, children[r], true, subtractive); err != nil {
			return err
		}
	}
	return nil
}

func svnChanges(changes map[string]fs.PathChange) []svn.ChangedPath {
	result := make([]svn.ChangedPath, 0, len(changes))
	for _, change := range changes {
		action := svn.LogModified
		switch change.Kind {
		case fs.ChangeAdd:
			action = svn.LogAdded
		case fs.ChangeDelete:
			action = svn.LogDeleted
		case fs.ChangeReplace:
			action = svn.LogReplaced
		case fs.ChangeModify, fs.ChangeReset:
			// Both use the default modification action.
		}
		result = append(result, svn.ChangedPath{
			Path:          change.Path,
			Action:        action,
			CopyfromPath:  change.CopyFromPath,
			CopyfromRev:   change.CopyFromRev,
			NodeKind:      change.NodeKind,
			TextModified:  tristate(change.TextModified),
			PropsModified: tristate(change.PropsModified),
		})
	}
	slices.SortFunc(result, func(left, right svn.ChangedPath) int { return cmp.Compare(left.Path, right.Path) })
	return result
}

func tristate(value bool) svn.Tristate {
	if value {
		return svn.TristateTrue
	}
	return svn.TristateFalse
}
