package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/diff"
	internaldiff3 "github.com/otuschhoff/go-svn/internal/diff3"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// MergeOptions controls the merge operations.
type MergeOptions struct {
	ExternalDiff3       string // Explicitly trusted executable, run without a shell.
	Ranges              []svn.RevisionRange
	Depth               svn.Depth
	RecordOnly          bool
	IgnoreAncestry      bool
	Force               bool
	DryRun              bool
	AllowMixedRevisions bool
	IgnoreAllSpace      bool
	IgnoreSpaceChange   bool
	IgnoreEOL           bool
	Accept              wc.ConflictChoice
	Notify              notify.Func
	Warn                func(error) // Non-fatal ambiguous foreign repository warning.
	// FollowMove may accept a verified former location of a missing directory.
	FollowMove func(missing, previous string) bool
}

// Reintegrate compares the last synchronized target state with the source tip.
func (client *Client) Reintegrate(ctx context.Context, source, target string, options MergeOptions) error {
	source, err := client.mergeSource(ctx, source, target)
	if err != nil {
		return err
	}
	options.Notify = client.combineNotify(options.Notify)
	return client.automaticMerge(ctx, source, target, options, true)
}

func (client *Client) automaticMerge(ctx context.Context, source, target string, options MergeOptions, explicit bool) error {
	plan, err := client.findAutomaticMerge(ctx, source, target)
	if plan.localAdd {
		operation := "perform automatic merge"
		if explicit {
			operation = "reintegrate"
		}
		return svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Can't %s into '%s' because it has been locally added", operation, target))
	}
	if err != nil {
		return err
	}
	right := plan.sourceURL + "@" + revisionString(plan.SourceRevision)
	if !explicit && !plan.Reintegrate {
		if plan.Ancestor == plan.SourceRevision {
			return nil
		}
		// Use the YCA, not Base: subtrees can still need older revisions.
		options.Ranges = []svn.RevisionRange{{Start: numericRevision(plan.Ancestor), End: numericRevision(plan.SourceRevision)}}
		return client.mergeRanges(ctx, right, target, options)
	}
	db, err := wc.Open(ctx, target, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := requireSingleRevision(ctx, db, target, svn.DepthInfinity); err != nil {
		return err
	}
	var switched, modified bool
	err = db.Status(ctx, target, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
		if s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored {
			return nil
		}
		switched = switched || s.Switched
		modified = modified || s.Conflicted || s.NodeStatus != wc.StatusNormal || s.PropertyStatus == wc.StatusModified
		return nil
	})
	if err != nil {
		return err
	}
	if switched {
		return svn.NewError(svn.ErrClientNotReadyToMerge, "Cannot merge into a working copy with a switched subtree")
	}
	if modified {
		return svn.NewError(svn.ErrClientNotReadyToMerge, "Cannot merge into a working copy that has local modifications")
	}
	if options.RecordOnly || options.Force || options.IgnoreAncestry || options.Depth > svn.DepthUnknown && options.Depth != svn.DepthInfinity {
		return svn.ErrIncorrectParams
	}
	if plan.targetGap {
		return svn.NewError(svn.ErrClientNotReadyToMerge, fmt.Sprintf("Reintegrate can only be used if revisions %d through %d were previously merged from %s to the reintegrate source, but this is not the case:\n  %s\n    Missing ranges: /%s:%d\n", plan.Ancestor+1, max(plan.TargetRevision, plan.SourceRevision), plan.targetURL, path.Join(plan.SourcePath, plan.missingPath), path.Join(plan.TargetPath, plan.missingPath), plan.missing))
	}
	if plan.SourceRevision == plan.Ancestor {
		return nil
	}
	options.Depth = svn.DepthInfinity
	left := plan.targetURL + "@" + revisionString(plan.TargetRevision)
	a, err := client.resolveTarget(ctx, left, InfoOptions{Revision: numericRevision(plan.targetBase)})
	if err != nil {
		return err
	}
	defer a.close()
	b, err := client.resolveTarget(ctx, right, InfoOptions{Revision: numericRevision(plan.SourceRevision)})
	if err != nil {
		return err
	}
	defer b.close()
	m := mergeDriver{db: db, root: target, options: options, start: a.revision, end: b.revision, blocked: map[string]string{}, cousin: &plan}
	return m.drive(ctx, client, a, b, false)
}

// MergeTwoSources applies the differences between left and right to targetPath.
func (client *Client) MergeTwoSources(ctx context.Context, left, right DiffTarget, targetPath string, options MergeOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	if !options.AllowMixedRevisions {
		if err := requireSingleRevision(ctx, database, targetPath, options.Depth); err != nil {
			return err
		}
	}
	return client.mergeRange(ctx, database, left, right, targetPath, options, !options.IgnoreAncestry, false, 0, nil)
}

func (client *Client) mergeRange(ctx context.Context, database *wc.Database, left, right DiffTarget, targetPath string, options MergeOptions, checkAncestry, moreRanges bool, gapEnd svn.Revnum, touched map[string]bool) error {
	resolve := func(t DiffTarget) (*resolvedTarget, error) {
		value, err := client.mergeSource(ctx, t.Target, targetPath)
		if err != nil {
			return nil, err
		}
		if t.Revision.Kind == svn.RevisionUnspecified {
			_, t.Revision, err = SplitPegTarget(value)
			if err != nil {
				return nil, err
			}
		}
		return client.resolveTarget(ctx, value, InfoOptions{Revision: t.Revision})
	}
	// merge.c:normalize_merge_sources_internal trims ranges older than
	// the source's first location. Don't bridge gaps between copies.
	if !checkAncestry && left.Target == right.Target && left.Revision.Kind == svn.RevisionNumber && left.Revision.Number == 0 {
		tip, err := resolve(right)
		if err != nil {
			return err
		}
		origin := tip.revision
		err = tip.session.GetLocationSegments(ctx, tip.path, tip.revision, tip.revision, 0, func(s ra.LocationSegment) error {
			if s.Path != "" || tip.url == tip.repositoryRoot {
				origin = min(origin, s.RangeStart)
			}
			return nil
		})
		tip.close()
		if err != nil || origin == tip.revision {
			return err
		}
		left.Revision = numericRevision(origin)
	}
	a, err := resolve(left)
	if err != nil {
		return err
	}
	defer a.close()
	b, err := resolve(right)
	if err != nil {
		return err
	}
	defer b.close()
	if a.url == b.url && a.revision == b.revision {
		return nil
	}
	m := mergeDriver{db: database, root: targetPath, options: options, start: a.revision, end: b.revision, blocked: map[string]string{}, moreRanges: moreRanges, gapEnd: gapEnd, touched: touched}
	single := left.Target == right.Target
	if checkAncestry {
		// merge.c:merge_locked2 compares unrelated sources without tracking.
		source, err := branchHistory(ctx, b, 0)
		if err != nil {
			return err
		}
		target, err := branchHistory(ctx, a, 0)
		if err != nil {
			return err
		}
		common := commonRevision(source, target)
		single = common.IsValid() && (common == a.revision || common == b.revision)
		if common.IsValid() && !single {
			m.cousin = &automaticMerge{MergeSummary: MergeSummary{Ancestor: common}, sourceHistory: source, targetHistory: target}
		}
	}
	return m.drive(ctx, client, a, b, single)
}

func (client *Client) mergeSource(ctx context.Context, source, target string) (string, error) {
	if !strings.HasPrefix(source, "^/") {
		return source, nil
	}
	info, err := client.WorkingInfo(ctx, target)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(info.RepositoryRoot, "/") + source[1:], nil
}

// Merge applies changes of source to targetPath: the given ranges, or all that are missing.
func (client *Client) Merge(ctx context.Context, source, targetPath string, options MergeOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	source, err := client.mergeSource(ctx, source, targetPath)
	if err != nil {
		return err
	}
	if len(options.Ranges) == 0 {
		return client.automaticMerge(ctx, source, targetPath, options, false)
	}
	return client.mergeRanges(ctx, source, targetPath, options)
}

func (client *Client) mergeRanges(ctx context.Context, source, targetPath string, options MergeOptions) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	if !options.AllowMixedRevisions {
		if err := requireSingleRevision(ctx, database, targetPath, options.Depth); err != nil {
			return err
		}
	}
	touched := make(map[string]bool)
	for i, revisionRange := range options.Ranges {
		ranges, err := client.splitMergeRange(ctx, source, revisionRange)
		if err != nil {
			return err
		}
		for j, part := range ranges {
			left, right := DiffTarget{source, part.Start}, DiffTarget{source, part.End}
			more := i+1 < len(options.Ranges) || j+1 < len(ranges)
			if err := client.mergeRange(ctx, database, left, right, targetPath, options, false, more, part.gapEnd, touched); err != nil {
				return err
			}
		}
	}
	return nil
}

type mergeSegment struct {
	svn.RevisionRange
	gapEnd svn.Revnum
}

// merge.c:combine_range_with_segments. The copy revision belongs to the
// new name; its left endpoint is the last revision of the copy source.
func (client *Client) splitMergeRange(ctx context.Context, source string, r svn.RevisionRange) ([]mergeSegment, error) {
	if r.Start.Kind != svn.RevisionNumber || r.End.Kind != svn.RevisionNumber {
		return []mergeSegment{{RevisionRange: r}}, nil
	}
	lo, hi := min(r.Start.Number, r.End.Number), max(r.Start.Number, r.End.Number)
	tip, err := client.resolveTarget(ctx, source, InfoOptions{Revision: numericRevision(hi)})
	if err != nil {
		return nil, err
	}
	defer tip.close()
	var segments []ra.LocationSegment
	err = tip.session.GetLocationSegments(ctx, tip.path, hi, hi, lo, func(s ra.LocationSegment) error {
		if s.Path != "" || tip.url == tip.repositoryRoot {
			segments = append(segments, s)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// If the older endpoint falls in a copy gap, obtain the last live
	// source, not an unrelated node at the requested revision.
	if len(segments) > 0 && segments[len(segments)-1].RangeStart > lo && lo > 0 {
		var previous *ra.LocationSegment
		err = tip.session.GetLocationSegments(ctx, tip.path, hi, lo, 0, func(s ra.LocationSegment) error {
			if previous == nil && s.Path != "" {
				previous = &s
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if previous != nil {
			segments = append(segments, *previous)
		}
	}
	var ranges []mergeSegment
	for i, s := range segments {
		if s.RangeEnd <= lo {
			break
		}
		start := s.RangeStart
		if i+1 < len(segments) {
			start = segments[i+1].RangeEnd
		}
		if start >= s.RangeEnd {
			continue
		}
		part := svn.RevisionRange{Start: numericRevision(start), End: numericRevision(s.RangeEnd)}
		if r.Start.Number > r.End.Number {
			part.Start, part.End = part.End, part.Start
		}
		ranges = append(ranges, mergeSegment{part, max(0, s.RangeStart-1)})
	}
	if r.Start.Number < r.End.Number {
		slices.Reverse(ranges)
	}
	return ranges, nil
}

func branchHistory(ctx context.Context, value *resolvedTarget, start svn.Revnum) (mergeinfo.Mergeinfo, error) {
	result := make(mergeinfo.Mergeinfo)
	err := value.session.GetLocationSegments(ctx, value.path, value.revision, value.revision, start, func(s ra.LocationSegment) error {
		// An empty segment starting at r0 is the repository root, not a copy gap.
		if s.Path == "" && s.RangeStart != 0 && value.url != value.repositoryRoot {
			return nil
		}
		key := "/" + strings.Trim(s.Path, "/")
		result[key] = append(result[key], mergeinfo.Range{Start: max(0, s.RangeStart-1), End: s.RangeEnd, Inheritable: true})
		return nil
	})
	return result, err
}

func youngestCommonLocation(ctx context.Context, source, target *resolvedTarget) (svn.Revnum, error) {
	a, err := branchHistory(ctx, source, 0)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	b, err := branchHistory(ctx, target, 0)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	return commonRevision(a, b), nil
}

func commonRevision(a, b mergeinfo.Mergeinfo) svn.Revnum {
	common := svn.InvalidRevnum
	for _, ranges := range mergeinfo.Intersect(a, b, false) {
		for _, r := range ranges {
			common = max(common, r.End)
		}
	}
	if common < 0 && a["/"] != nil && b["/"] != nil {
		return 0
	}
	return common
}

func requireSingleRevision(ctx context.Context, database *wc.Database, targetPath string, depth svn.Depth) error {
	revision := svn.InvalidRevnum
	return database.Status(ctx, targetPath, wc.StatusOptions{Depth: depth, Verbose: true}, func(status *wc.Status) error {
		if status.FileExternal || status.NodeStatus == wc.StatusExternal || status.NodeStatus == wc.StatusUnversioned || status.NodeStatus == wc.StatusIgnored || status.NodeStatus == wc.StatusAdded || status.Copied || !status.Revision.IsValid() {
			return nil
		}
		if !revision.IsValid() {
			revision = status.Revision
		} else if revision != status.Revision {
			return svn.NewError(svn.ErrClientMergeUpdateRequired, "Cannot merge into mixed-revision working copy; try updating first")
		}
		return nil
	})
}

// merge.c:filter_self_referential_mergeinfo. Do not import a target's
// own natural history back into it through a forward merge.
func (m *mergeDriver) filterIncoming(ctx context.Context, info *wc.Info, before, after svn.Props) (bool, error) {
	raw := after[props.Mergeinfo]
	if m.paths == nil || m.cousin == nil && m.start >= m.end || info.Copied || !info.Revision.IsValid() || len(raw) == 0 || bytes.Equal(raw, before[props.Mergeinfo]) {
		return false, nil
	}
	incoming, err := mergeinfo.Parse(string(raw))
	if err != nil {
		return false, err
	}
	target := resolvedTarget{session: m.base, path: info.RepositoryPath, revision: info.Revision, url: info.URL, repositoryRoot: info.RepositoryRoot}
	implicit, err := branchHistory(ctx, &target, 0)
	if err != nil {
		return false, err
	}
	// For revisions younger than BASE, check the first revision of each
	// range rather than assuming that the path survived a replacement.
	key := "/" + target.path
	for _, r := range incoming[key] {
		if r.End <= target.revision {
			continue
		}
		r.Start = max(r.Start, target.revision)
		rev := r.Start + 1
		locations, err := m.base.GetLocations(ctx, target.path, target.revision, []svn.Revnum{rev})
		if errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNoSuchRevision) || errors.Is(err, svn.ErrClientUnrelatedResources) {
			continue
		}
		if err != nil {
			return false, err
		}
		if loc, ok := locations[rev]; ok && strings.TrimPrefix(loc, "/") == target.path {
			implicit[key] = append(implicit[key], r)
		}
	}
	filtered := mergeinfo.Remove(implicit, incoming, false)
	if len(filtered) > 0 {
		after[props.Mergeinfo] = []byte(mergeinfo.String(filtered))
		return true, nil
	} else if old, ok := before[props.Mergeinfo]; ok {
		after[props.Mergeinfo] = old
	} else {
		delete(after, props.Mergeinfo)
	}
	return false, nil
}

// conflicts.c: recommend the old sibling only if the source moved (not
// copied) and the WC candidate shares its pre-move history.
func (m *mergeDriver) followMove(ctx context.Context, name, missing string) error {
	previous, moved, err := m.previousSibling(ctx, path.Join(m.left.Path, name))
	if err != nil || previous == "" {
		return err
	}
	candidate := filepath.Join(filepath.Dir(missing), path.Base(previous))
	info, err := m.unchangedDirectory(ctx, candidate)
	if err != nil || info == nil {
		return err
	}
	kind, err := m.base.CheckPath(ctx, previous, moved)
	if err != nil || kind != svn.NodeNone {
		return err
	}
	var related bool
	err = m.base.GetLocationSegments(ctx, info.RepositoryPath, info.Revision, info.Revision, 0, func(s ra.LocationSegment) error {
		if strings.TrimPrefix(s.Path, "/") == previous && s.RangeStart < moved {
			related = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if related && m.options.FollowMove(missing, candidate) {
		if m.redirects == nil {
			m.redirects = map[string]string{}
		}
		m.redirects[name] = candidate
	}
	return nil
}

// previousSibling returns the name that key had in the same directory before
// its latest copy or move, or an empty string, and the revision of that change.
func (m *mergeDriver) previousSibling(ctx context.Context, key string) (string, svn.Revnum, error) {
	var previous string
	var moved svn.Revnum
	err := m.base.GetLocationSegments(ctx, key, m.start, m.start, 0, func(s ra.LocationSegment) error {
		switch s.RangeEnd { //nolint:exhaustive // compares against dynamic revision bounds
		case m.start:
			moved = s.RangeStart
		case moved - 1:
			previous = strings.TrimPrefix(s.Path, "/")
		}
		return nil
	})
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	if previous == "" || previous == key || path.Dir(previous) != path.Dir(key) || !svnpath.RelpathIsCanonical(previous) {
		return "", svn.InvalidRevnum, nil
	}
	sibling := path.Base(previous)
	if !filepath.IsLocal(sibling) || filepath.Base(sibling) != sibling || strings.EqualFold(sibling, ".svn") {
		return "", svn.InvalidRevnum, nil
	}
	return previous, moved, nil
}

// unchangedDirectory returns the metadata of a normal versioned directory, or
// nil if local is anything else.
func (m *mergeDriver) unchangedDirectory(ctx context.Context, local string) (*wc.Info, error) {
	stat, err := lstatIfExists(local)
	if err != nil || stat == nil || !stat.IsDir() {
		return nil, err
	}
	info, err := m.db.Info(ctx, local)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Kind != svn.NodeDir || info.Schedule != wc.ScheduleNormal || info.Conflict != nil || info.Presence != wc.PresenceNormal {
		return nil, nil
	}
	return info, nil
}

func validMergeName(name string) bool {
	if !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
		return false
	}
	return !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return strings.EqualFold(part, ".svn") })
}

// mergeNode is one change of the source and its place in the working copy.
type mergeNode struct {
	*mergeDriver
	name, local   string
	before, after diffNode
	info          *wc.Info    // nil without metadata
	stat          os.FileInfo // nil if missing on disk
	special       bool        // versioned symlink
	replacing     bool        // second half of a replacement
	reviving      bool        // incoming add over a local delete
}

func (m *mergeDriver) node(ctx context.Context, name string, before, after diffNode) error {
	if !validMergeName(name) {
		return svn.ErrRAIllegalURL
	}
	n := &mergeNode{mergeDriver: m, name: name, local: mergeLocalPath(m.root, name), before: before, after: after}
	n.startReplacement()
	if !m.eligible(name) {
		n.notifyShadowed()
		return nil
	}
	if !m.sameRepository {
		delete(before.properties, props.Mergeinfo)
		delete(after.properties, props.Mergeinfo)
	}
	if n.alreadyMerged() {
		return nil
	}
	if before.kind == svn.NodeNone && after.kind == svn.NodeNone {
		return n.absent(ctx)
	}
	if m.options.RecordOnly {
		return n.recordOnly(ctx)
	}
	return n.apply(ctx)
}

// startReplacement forgets the first half of a replacement before its second half.
func (n *mergeNode) startReplacement() {
	if n.before.kind != svn.NodeNone {
		return
	}
	// A local delete conflicts with the delete half of a replacement;
	// the incoming add can still be installed over that deletion.
	if n.blocked[n.name] == "deleted" && n.cousin != nil {
		n.reviving = true
		delete(n.blocked, n.name)
	}
	n.replacing = n.deleted[n.name]
	delete(n.deleted, n.name)
}

func (n *mergeNode) apply(ctx context.Context) error {
	if proceed, err := n.locate(ctx); err != nil || !proceed {
		return err
	}
	if n.before.kind == svn.NodeNone {
		return n.add(ctx)
	}
	if proceed, err := n.checkTarget(ctx); err != nil || !proceed {
		return err
	}
	if n.after.kind == svn.NodeNone {
		return n.delete(ctx)
	}
	return n.edit(ctx)
}

func (n *mergeNode) notifyShadowed() {
	if !n.shadowed(n.name) {
		return
	}
	state := byte('U')
	switch {
	case n.before.kind == svn.NodeNone:
		state = 'A'
	case n.after.kind == svn.NodeNone:
		state = 'D'
	case n.after.kind == svn.NodeDir && equalProps(n.before.properties, n.after.properties):
		return
	}
	n.notify(notify.Notify{Path: n.local, Action: notify.ActionUpdateShadowed, ContentState: state})
}

// alreadyMerged reports whether a shallow range covers the change. Such a
// range covers the directory's own properties, not its children.
func (n *mergeNode) alreadyMerged() bool {
	p := n.paths[n.name]
	if p == nil || !p.nonInheritable || n.start >= n.end || n.before.kind != svn.NodeDir || n.after.kind != svn.NodeDir || n.options.RecordOnly {
		return false
	}
	return slices.ContainsFunc(p.current[path.Join(n.source, n.name)], func(r mergeinfo.Range) bool {
		return !r.Inheritable && r.Start <= n.start && r.End >= n.end
	})
}

// absent handles a node that neither side may read. An absent editor entry is
// unreadable, not a deletion.
func (n *mergeNode) absent(ctx context.Context) error {
	// When both sides are inaccessible we cannot install an override on the child.
	parent := n.paths[path.Dir(n.name)]
	if parent != nil && parent.excludedChild {
		info, err := n.db.Info(ctx, n.local)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return err
		}
		excluded := info != nil && (info.Presence == wc.PresenceServerExcluded || info.Presence == wc.PresenceExcluded)
		parent.inheritable = parent.inheritable && !excluded
		if excluded && n.touched != nil {
			n.touched["/"+path.Dir(n.name)] = true
		}
	}
	n.blocked[n.name] = "absent"
	n.notify(notify.Notify{Action: notify.ActionSkip, Path: n.local, ContentState: '!'})
	return nil
}

func (n *mergeNode) mergeinfoChanged() bool {
	old, was := n.before.properties[props.Mergeinfo]
	next, now := n.after.properties[props.Mergeinfo]
	return was != now || !bytes.Equal(old, next)
}

func (n *mergeNode) recordOnly(ctx context.Context) error {
	if n.before.kind == svn.NodeNone || n.after.kind == svn.NodeNone || !n.mergeinfoChanged() {
		return nil
	}
	info, err := n.db.Info(ctx, n.local)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Kind != n.before.kind || info.Conflict != nil || info.Schedule == wc.ScheduleDelete {
		return n.skip(n.name, 'C')
	}
	if _, err = n.filterIncoming(ctx, info, n.before.properties, n.after.properties); err != nil {
		return err
	}
	if equalProps(n.before.properties, n.after.properties) {
		return nil
	}
	state, err := n.applyMergedProperties(ctx, n.name, n.local, n.before.properties, n.after.properties)
	if err != nil {
		return err
	}
	n.trackMergeinfo(n.name, n.before.properties, n.after.properties, state)
	n.notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: n.local, PropertyState: state})
	return nil
}

// locate finds the working node. It returns false if the change was skipped.
func (n *mergeNode) locate(ctx context.Context) (bool, error) {
	if err := n.followMissing(ctx); err != nil {
		return false, err
	}
	for parent := n.name; parent != "."; parent = path.Dir(parent) {
		if to := n.redirects[parent]; to != "" {
			n.local = filepath.Join(to, filepath.FromSlash(strings.TrimPrefix(n.name, parent)))
			break
		}
	}
	missing, err := n.missingParent()
	if err != nil {
		return false, err
	}
	if missing != "" {
		return false, n.skip(missing, '!')
	}
	info, err := n.db.InfoIncludingConflicts(ctx, n.local)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return false, err
	}
	n.info = info
	if info != nil && info.Conflict != nil && !n.reviving && !n.added[n.name] {
		return false, n.skip(n.name, 'C')
	}
	n.stat, err = lstatIfExists(n.local)
	return err == nil, err
}

// missingParent returns the nearest parent that is not a directory on disk, or
// an empty string.
func (n *mergeNode) missingParent() (string, error) {
	for parent, dir := path.Dir(n.name), filepath.Dir(n.local); parent != "."; parent, dir = path.Dir(parent), filepath.Dir(dir) {
		if n.options.DryRun && n.added[parent] {
			continue
		}
		stat, err := lstatIfExists(dir)
		if err != nil {
			return "", err
		}
		if stat == nil || !stat.IsDir() {
			return parent, nil
		}
	}
	return "", nil
}

// followMissing offers the former location of a missing directory.
func (n *mergeNode) followMissing(ctx context.Context) error {
	if n.options.FollowMove == nil || !n.single || !n.sameRepository || n.start >= n.end || n.before.kind != svn.NodeDir || n.after.kind != svn.NodeDir || n.name == "." {
		return nil
	}
	if _, err := os.Lstat(n.local); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, err := n.db.InfoIncludingConflicts(ctx, n.local); !errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	return n.followMove(ctx, n.name, n.local)
}

func (n *mergeNode) conflict(ctx context.Context, reason, action string, kind svn.NodeKind) error {
	n.blocked[n.name] = reason
	if !n.options.DryRun {
		if err := n.recordConflict(ctx, reason, action); err != nil {
			return err
		}
	}
	n.notify(notify.Notify{Action: notify.ActionTreeConflict, Path: n.local, Kind: kind})
	return nil
}

func (n *mergeNode) recordConflict(ctx context.Context, reason, action string) error {
	right := n.right.child(n.name, n.after.kind)
	// A blocked delete hides the following add of a replacement.
	if action == "deleted" {
		incoming, err := n.base.CheckPath(ctx, right.Path, right.Revision)
		if err != nil {
			return err
		}
		if incoming == svn.NodeFile || incoming == svn.NodeDir {
			action, right.Kind = "replaced", incoming
		}
	}
	return n.db.RecordMergeTreeConflict(ctx, n.local, reason, action, n.left.child(n.name, n.before.kind), right)
}

// obstruction returns the tree conflict reason for a versioned node in the way.
func (n *mergeNode) obstruction() string {
	if n.info.Schedule == wc.ScheduleAdd || n.info.Schedule == wc.ScheduleReplace {
		return "added"
	}
	return "obstructed"
}

func (n *mergeNode) add(ctx context.Context) error {
	if n.options.DryRun && (n.replacing || n.added[path.Dir(n.name)]) {
		n.info, n.stat = nil, nil
	}
	existingDir := n.stat != nil && n.stat.IsDir() && n.after.kind == svn.NodeDir
	if n.info != nil && n.info.Schedule != wc.ScheduleDelete && n.info.Presence != wc.PresenceNotPresent {
		if n.stat == nil {
			return n.skip(n.name, '!')
		}
		return n.conflict(ctx, n.obstruction(), "added", n.info.Kind)
	}
	if n.stat != nil && !existingDir {
		return n.skip(n.name, '~')
	}
	if !n.options.DryRun {
		if err := n.install(ctx, existingDir); err != nil {
			return err
		}
		if err := n.recordAdded(ctx); err != nil {
			return err
		}
	}
	n.added[n.name] = true
	n.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: n.local, Kind: n.after.kind})
	return nil
}

// install creates the added node on disk and schedules it as a copy of the
// source or, if that is not possible, as a plain addition.
func (n *mergeNode) install(ctx context.Context, existingDir bool) error {
	source := n.right.child(n.name, n.after.kind)
	copyNode, err := n.canCopy(existingDir)
	if err != nil {
		return err
	}
	var entry *svn.Dirent
	if copyNode {
		entry, err = n.readCopySource(ctx, source)
		if err != nil {
			return err
		}
	}
	if err = n.create(existingDir); err != nil {
		return err
	}
	if copyNode {
		return n.db.AddMergeCopy(ctx, n.local, source, *entry, n.after.properties, n.after.content)
	}
	if err = n.db.Add(ctx, n.local, wc.AddOptions{Depth: svn.DepthEmpty, NoIgnore: true, Force: n.info != nil && n.info.Schedule == wc.ScheduleDelete}); err != nil {
		return err
	}
	if len(n.after.properties) == 0 {
		return nil
	}
	_, err = n.applyMergedProperties(ctx, n.name, n.local, nil, n.after.properties)
	return err
}

// canCopy reports whether the addition can record its source. Never commit
// unseen children by copying a shallow or obstructed tree.
func (n *mergeNode) canCopy(existingDir bool) (bool, error) {
	if !n.sameRepository || n.after.kind != svn.NodeFile && n.options.Depth != svn.DepthInfinity && n.options.Depth != svn.DepthUnknown {
		return false, nil
	}
	if !existingDir {
		return true, nil
	}
	children, err := os.ReadDir(n.local)
	if err != nil {
		return false, fmt.Errorf("read merge target: %w", err)
	}
	return len(children) == 0, nil
}

func (n *mergeNode) readCopySource(ctx context.Context, source wc.ConflictVersion) (*svn.Dirent, error) {
	entry, err := n.base.Stat(ctx, source.Path, source.Revision)
	if err != nil {
		return nil, err
	}
	if entry == nil || entry.Kind != source.Kind {
		return nil, svn.ErrFSNotFound
	}
	if source.Kind == svn.NodeDir {
		_, _, p, err := n.base.GetDir(ctx, source.Path, source.Revision, 0)
		if err != nil {
			return nil, err
		}
		n.after.properties = regularProps(p)
	}
	return entry, nil
}

func (n *mergeNode) create(existingDir bool) error {
	if n.after.kind == svn.NodeDir {
		if existingDir {
			return nil
		}
		if err := os.Mkdir(n.local, 0o755); err != nil { //nolint:gosec // working-copy directory respects user umask
			return fmt.Errorf("create merged directory: %w", err)
		}
		return nil
	}
	f, err := os.OpenFile(n.local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // working-copy merged file respects umask
	if err != nil {
		return fmt.Errorf("create merged file: %w", err)
	}
	_, err = f.Write(n.after.content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write merged file: %w", err)
	}
	return nil
}

// recordAdded remembers in which revisions an added subtree existed, if it
// needs mergeinfo of its own.
func (n *mergeNode) recordAdded(ctx context.Context) error {
	if n.paths == nil || n.start >= n.end && n.cousin == nil {
		return nil
	}
	parent := n.paths[path.Dir(n.name)]
	_, explicit := n.after.properties[props.Mergeinfo]
	record := explicit || parent != nil && (parent.nonInheritable || n.cousin != nil && n.options.Depth == svn.DepthFiles)
	if !record && (parent == nil || !parent.excludedChild) {
		return nil
	}
	start := n.start
	if n.cousin != nil {
		start = n.cousin.Ancestor
	}
	history, err := n.nameHistory(ctx, n.right.child(n.name, n.after.kind).Path, start)
	if err != nil {
		return err
	}
	if n.addedHistory == nil {
		n.addedHistory = make(map[string]mergeinfo.Rangelist)
	}
	n.addedHistory[n.name] = history
	if record {
		n.newMergeinfo = append(n.newMergeinfo, n.name)
	}
	return nil
}

func (n *mergeNode) action() string {
	if n.after.kind == svn.NodeNone {
		return "deleted"
	}
	return "edited"
}

// checkTarget reports whether an edit or deletion can go ahead. Otherwise it
// has handled the change.
func (n *mergeNode) checkTarget(ctx context.Context) (bool, error) {
	info, stat := n.info, n.stat
	if n.added[n.name] && n.before.kind == svn.NodeDir && n.after.kind == svn.NodeDir {
		return false, n.editAddedDir(ctx)
	}
	if n.options.DryRun && n.added[n.name] {
		return false, nil
	}
	if info != nil && (info.Presence == wc.PresenceExcluded || info.Presence == wc.PresenceServerExcluded) {
		return false, n.skip(n.name, '!')
	}
	if info == nil || info.Schedule == wc.ScheduleDelete || info.Presence == wc.PresenceNotPresent {
		return false, n.missing(ctx)
	}
	if stat == nil {
		return false, n.skip(n.name, '!')
	}
	n.special = stat.Mode()&os.ModeSymlink != 0 && len(info.WorkingProperties[props.Special]) != 0
	if stat.IsDir() != (info.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() && !n.special {
		return false, n.skip(n.name, '~')
	}
	if info.Kind != n.before.kind {
		return false, n.conflict(ctx, n.obstruction(), n.action(), info.Kind)
	}
	return true, nil
}

func (n *mergeNode) editAddedDir(ctx context.Context) error {
	if n.options.DryRun || n.info != nil && n.info.Copied && equalProps(n.info.WorkingProperties, n.after.properties) {
		return nil
	}
	_, err := n.applyMergedProperties(ctx, n.name, n.local, n.before.properties, n.after.properties)
	return err
}

func (n *mergeNode) missing(ctx context.Context) error {
	reason := "missing"
	switch {
	case n.info != nil && n.info.Schedule == wc.ScheduleDelete:
		reason = "deleted"
		if n.info.MovedTo != "" && n.info.OperationDepth > 1 && n.info.CopyFromPath != "" {
			reason = "moved-away"
		}
	case n.stat != nil:
		return n.skip(n.name, '~')
	case n.name != ".":
		parent, err := n.db.Info(ctx, filepath.Dir(n.local))
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return err
		}
		if parent != nil && (parent.Depth == svn.DepthEmpty || parent.Depth == svn.DepthFiles && n.before.kind == svn.NodeDir) {
			return n.skip(n.name, '!')
		}
	}
	return n.conflict(ctx, reason, n.action(), n.before.kind)
}

func (n *mergeNode) keywords(spec []byte) props.KeywordValues {
	info := n.info
	return props.ParseKeywords(string(spec), props.KeywordContext{Author: info.ChangedAuthor, Basename: filepath.Base(n.local), Date: info.ChangedDate, Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL})
}

// contract returns the working text with unexpanded keywords.
func (n *mergeNode) contract(mine []byte) ([]byte, error) {
	spec := n.info.WorkingProperties[props.Keywords]
	if len(spec) == 0 || n.special {
		return mine, nil
	}
	var contracted bytes.Buffer
	err := props.Translate(bytes.NewReader(mine), &contracted, "", n.keywords(spec), false, true)
	return contracted.Bytes(), err
}

func (n *mergeNode) readMine() ([]byte, error) {
	if contents, ok := n.dryContents[n.name]; ok {
		return contents, nil
	}
	if n.special {
		target, err := os.Readlink(n.local)
		if err != nil {
			return nil, fmt.Errorf("read merge target: %w", err)
		}
		return props.EncodeSpecial(target), nil
	}
	return readMergeTarget(n.local)
}

func readMergeTarget(local string) ([]byte, error) {
	contents, err := os.ReadFile(local) //nolint:gosec // versioned path inside the working copy
	if err != nil {
		return nil, fmt.Errorf("read merge target: %w", err)
	}
	return contents, nil
}

func (n *mergeNode) delete(ctx context.Context) error {
	if n.name == "." && n.before.kind != svn.NodeFile {
		return svn.ErrClientNotReadyToMerge
	}
	err := n.checkDelete(ctx)
	if err == nil && !n.options.DryRun {
		// merge.c:merge_file_deleted compares with the left source, not BASE.
		// A matching file may be a local add from an earlier merge range.
		err = n.db.Delete(ctx, n.local, wc.DeleteOptions{Force: n.options.Force || n.before.kind == svn.NodeFile})
	}
	if errors.Is(err, svn.ErrClientModified) {
		return n.conflict(ctx, "edited", "deleted", n.before.kind)
	}
	if err != nil {
		return err
	}
	n.deleted[n.name] = true
	n.notify(notify.Notify{Action: notify.ActionUpdateDelete, Path: n.local, Kind: n.before.kind})
	return nil
}

// checkDelete returns ErrClientModified if the target differs from the left source.
func (n *mergeNode) checkDelete(ctx context.Context) error {
	if n.options.Force {
		return nil
	}
	if n.before.kind == svn.NodeDir {
		return n.checkDirDelete(ctx, n.name, n.info.Path)
	}
	if n.before.kind != svn.NodeFile {
		return nil
	}
	mine, err := n.readMine()
	if err != nil {
		return err
	}
	mine, err = n.contract(mine)
	if err != nil {
		return err
	}
	if !bytes.Equal(mine, n.before.content) || !sameDeleteProps(n.info.WorkingProperties, n.before.properties) {
		return svn.ErrClientModified
	}
	return nil
}

func (n *mergeNode) edit(ctx context.Context) error {
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: n.local, Kind: n.before.kind}
	var err error
	if n.before.kind == svn.NodeFile && !bytes.Equal(n.before.content, n.after.content) {
		event.ContentState, err = n.mergeText(ctx)
		if err != nil {
			return err
		}
	}
	event.PropertyState, err = n.mergeProperties(ctx)
	if err != nil {
		return err
	}
	if n.before.kind == svn.NodeFile && event.PropertyState == 'U' && event.ContentState == 0 {
		event.ContentState, err = n.changeEOL()
		if err != nil {
			return err
		}
	}
	parent := n.paths[path.Dir(n.name)]
	if parent != nil && parent.nonInheritable && n.options.Depth != svn.DepthFiles && n.name != "." && event.PropertyState == 'U' && !bytes.Equal(n.before.properties[props.Mergeinfo], n.after.properties[props.Mergeinfo]) {
		event.PropertyState = 'G'
	}
	n.trackMergeinfo(n.name, n.before.properties, n.after.properties, event.PropertyState)
	if event.ContentState == 0 && event.PropertyState == 0 || n.rolledBack(event) {
		return nil
	}
	n.notify(event)
	return nil
}

// rolledBack reports whether the edit precedes a deletion. One rollback drive
// reports a deletion, not intermediate pristine edits.
func (n *mergeNode) rolledBack(event notify.Notify) bool {
	p := n.paths[n.name]
	return p != nil && p.created > n.driveEnd && n.start > n.end && event.ContentState == 'U' && event.PropertyState == 0 && n.end >= p.created
}

func (n *mergeNode) mergeProperties(ctx context.Context) (byte, error) {
	kept, err := n.filterIncoming(ctx, n.info, n.before.properties, n.after.properties)
	if err != nil {
		return 0, err
	}
	if !equalProps(n.before.properties, n.after.properties) {
		return n.applyMergedProperties(ctx, n.name, n.local, n.before.properties, n.after.properties)
	}
	// A filtered property update is still operative when the result matches BASE.
	if kept && n.cousin != nil {
		return 'U', nil
	}
	return 0, nil
}

// changeEOL rewrites an otherwise unchanged text for a new svn:eol-style and
// returns its state.
func (n *mergeNode) changeEOL() (byte, error) {
	if n.special || bytes.Equal(n.before.properties[props.EOLStyle], n.after.properties[props.EOLStyle]) {
		return 0, nil
	}
	mine, err := readMergeTarget(n.local)
	if err != nil {
		return 0, err
	}
	state := byte(0)
	if n.info.Checksum != nil && !n.info.Checksum.Equal(svn.Sum(n.info.Checksum.Kind, mine)) {
		state = 'G'
	}
	eol := string(n.after.properties[props.EOLStyle])
	if eol == "" || n.options.DryRun {
		return state, nil
	}
	translated := mine
	if err := internaldiff3.TranslateEOL(eol, &translated); err != nil {
		return 0, err
	}
	if bytes.Equal(mine, translated) {
		return state, nil
	}
	return state, writeMergeTarget(n.local, translated)
}

func writeMergeTarget(local string, contents []byte) error {
	if err := os.WriteFile(local, contents, 0o644); err != nil { //nolint:gosec // working-copy merged file respects user umask
		return fmt.Errorf("write merge target: %w", err)
	}
	return nil
}

// mergeText merges the text change into the working file and returns its state.
func (n *mergeNode) mergeText(ctx context.Context) (byte, error) {
	working, err := n.readMine()
	if err != nil {
		return 0, err
	}
	mine, err := n.contract(working)
	if err != nil {
		return 0, err
	}
	binary := props.IsBinaryMIMEType(string(n.info.WorkingProperties[props.MIMEType]))
	eol, err := n.normalizeEOL(&mine, binary)
	if err != nil {
		return 0, err
	}
	merged, err := n.mergeContents(ctx, mine, binary)
	if err != nil {
		return 0, err
	}
	if merged.Conflicted {
		if err := internaldiff3.TranslateEOL(eol, &merged.Contents); err != nil {
			return 0, err
		}
	}
	state := n.textState(mine, merged)
	if merged.Conflicted {
		if err := n.resolveText(ctx, mine, &merged); err != nil {
			return 0, err
		}
	}
	if err := n.expand(&merged); err != nil {
		return 0, err
	}
	return state, n.store(working, merged)
}

// normalizeEOL gives all three texts the line endings of the working file, or
// those of an incoming svn:eol-style change, and returns that style.
func (n *mergeNode) normalizeEOL(mine *[]byte, binary bool) (string, error) {
	eol := string(n.info.WorkingProperties[props.EOLStyle])
	if binary {
		eol = ""
	}
	if style := string(n.after.properties[props.EOLStyle]); !binary && style != "" && eol != style && eol == string(n.before.properties[props.EOLStyle]) {
		eol = style
		if err := internaldiff3.TranslateEOL(eol, mine); err != nil {
			return "", err
		}
	}
	return eol, internaldiff3.TranslateEOL(eol, &n.before.content, &n.after.content)
}

func (n *mergeNode) mergeContents(ctx context.Context, mine []byte, binary bool) (internaldiff3.Result, error) {
	before, after, options := n.before.content, n.after.content, n.options
	modified := !bytes.Equal(mine, before)
	if binary && modified {
		return internaldiff3.Result{Contents: mine, Conflicted: !bytes.Equal(mine, after)}, nil
	}
	ext := n.db.ConflictExtension(n.local)
	favor := internaldiff3.Markers
	switch options.Accept { //nolint:exhaustive // only these choices apply to single hunks
	case wc.ConflictMineConflict:
		favor = internaldiff3.Mine
	case wc.ConflictTheirsConflict:
		favor = internaldiff3.Theirs
	}
	mineLabel, leftLabel, rightLabel := ".working"+ext, ".merge-left.r"+revisionString(n.start)+ext, ".merge-right.r"+revisionString(n.end)+ext
	if options.ExternalDiff3 != "" && !binary && modified {
		merged, err := internaldiff3.External(ctx, options.ExternalDiff3, mine, before, after, mineLabel, leftLabel, rightLabel)
		if err != nil || !merged.Conflicted || favor == internaldiff3.Markers {
			return merged, err
		}
	}
	merged, err := internaldiff3.MergeWithFavorContext(ctx, before, mine, after, mineLabel, leftLabel, rightLabel, diff.Options{IgnoreAllSpace: options.IgnoreAllSpace, IgnoreEOL: options.IgnoreEOL, IgnoreSpaceChange: options.IgnoreSpaceChange}, favor)
	if err != nil {
		return merged, fmt.Errorf("merge file contents: %w", err)
	}
	return merged, nil
}

func (n *mergeNode) textState(mine []byte, merged internaldiff3.Result) byte {
	if merged.Conflicted {
		return 'C'
	}
	if bytes.Equal(mine, merged.Contents) {
		return 0
	}
	// merge.c:2205-2233 checks WC modifications, not just the left source.
	info := n.info
	if info.Schedule == wc.ScheduleAdd && !info.Copied || info.Checksum != nil && !info.Checksum.Equal(svn.Sum(info.Checksum.Kind, mine)) {
		return 'G'
	}
	return 'U'
}

// resolveText applies the chosen resolution to a text conflict or records it.
func (n *mergeNode) resolveText(ctx context.Context, mine []byte, merged *internaldiff3.Result) error {
	switch n.options.Accept {
	case wc.ConflictWorking, wc.ConflictMine:
		merged.Contents = mine
	case wc.ConflictBase:
		merged.Contents = n.before.content
	case wc.ConflictTheirs:
		merged.Contents = n.after.content
	case wc.ConflictPostpone:
		if !n.options.DryRun {
			return n.db.RecordTextConflictWithSources(ctx, n.local, n.before.content, mine, n.after.content, n.left.child(n.name, n.before.kind), n.right.child(n.name, n.after.kind))
		}
	case wc.ConflictMineConflict, wc.ConflictTheirsConflict:
	}
	return nil
}

// expand inserts keyword values, using an incoming svn:keywords unless it was
// changed locally.
func (n *mergeNode) expand(merged *internaldiff3.Result) error {
	spec := n.info.WorkingProperties[props.Keywords]
	if bytes.Equal(spec, n.before.properties[props.Keywords]) {
		spec = n.after.properties[props.Keywords]
	}
	if len(spec) == 0 || n.special {
		return nil
	}
	var expanded bytes.Buffer
	if err := props.Translate(bytes.NewReader(merged.Contents), &expanded, "", n.keywords(spec), true, true); err != nil {
		return err
	}
	merged.Contents = expanded.Bytes()
	return nil
}

func (n *mergeNode) store(working []byte, merged internaldiff3.Result) error {
	if n.options.DryRun {
		if n.dryContents == nil {
			n.dryContents = make(map[string][]byte)
		}
		n.dryContents[n.name] = merged.Contents
		return nil
	}
	if bytes.Equal(working, merged.Contents) {
		return nil
	}
	if !n.special {
		return writeMergeTarget(n.local, merged.Contents)
	}
	if merged.Conflicted && n.options.Accept != wc.ConflictTheirs && n.options.Accept != wc.ConflictBase {
		return nil
	}
	return replaceSymlink(filepath.Join(n.db.RootPath(), ".svn", "tmp"), n.local, merged.Contents)
}

func replaceSymlink(tempDir, local string, contents []byte) error {
	target, err := props.DecodeSpecial(contents)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(tempDir, "link-")
	if err != nil {
		return fmt.Errorf("create symlink directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("create merged symlink: %w", err)
	}
	if err := os.Rename(link, local); err != nil {
		return fmt.Errorf("install merged symlink: %w", err)
	}
	return nil
}

func sameDeleteProps(working, left svn.Props) bool {
	delete(working, props.Mergeinfo)
	delete(left, props.Mergeinfo)
	return equalProps(working, left)
}

// merge.c:merge_dir_deleted. A clean WC may still differ from the left
// source. Compare before removing anything, including on a dry run.
func (m *mergeDriver) checkDirDelete(ctx context.Context, name, local string) error {
	expected := map[string]svn.NodeKind{".": svn.NodeDir}
	err := m.db.Status(ctx, local, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true, NoIgnore: true}, func(s *wc.Status) error {
		rel, err := filepath.Rel(local, s.Path)
		if err != nil {
			return fmt.Errorf("deleted path: %w", err)
		}
		rel = filepath.ToSlash(rel)
		if s.NodeStatus != wc.StatusNormal || s.Conflicted || s.Switched || expected[rel] != s.Kind {
			return svn.ErrClientModified
		}
		delete(expected, rel)
		info, err := m.db.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		left, err := m.compareLeft(ctx, path.Join(m.left.Path, name, rel), rel, s, expected)
		if err != nil {
			return err
		}
		if !sameDeleteProps(info.WorkingProperties, regularProps(left)) {
			return svn.ErrClientModified
		}
		return nil
	})
	if err == nil && len(expected) != 0 {
		return svn.ErrClientModified
	}
	return err
}

// compareLeft returns the properties of src in the left source. It adds the
// children of a directory to expected and compares the text of a file.
func (m *mergeDriver) compareLeft(ctx context.Context, src, rel string, s *wc.Status, expected map[string]svn.NodeKind) (svn.Props, error) {
	if s.Kind == svn.NodeDir {
		entries, _, p, err := m.base.GetDir(ctx, src, m.start, svn.DirentKind)
		for _, entry := range entries {
			expected[path.Join(rel, entry.Path)] = entry.Kind
		}
		return p, err
	}
	if s.Kind != svn.NodeFile {
		return nil, svn.ErrClientModified
	}
	var buf bytes.Buffer
	_, p, err := m.base.GetFile(ctx, src, m.start, &buf, true)
	if err != nil {
		return nil, err
	}
	mine, err := readMergeTarget(s.Path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(mine, buf.Bytes()) {
		return nil, svn.ErrClientModified
	}
	return p, nil
}

func (m *mergeDriver) applyMergedProperties(ctx context.Context, rel, targetPath string, before, after svn.Props) (byte, error) {
	database, options := m.db, m.options
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return 0, err
	}
	names := make(map[string]bool)
	for name := range before {
		names[name] = true
	}
	for name := range after {
		names[name] = true
	}
	var conflicted []string
	state := byte('U')
	for name := range names {
		if options.RecordOnly && name != props.Mergeinfo {
			continue
		}
		_, was := before[name]
		value, now := after[name]
		if was == now && bytes.Equal(before[name], value) {
			continue
		}
		mine, present := info.WorkingProperties[name]
		modified := was != present || !bytes.Equal(mine, before[name])
		_, base := info.BaseProperties[name]
		// libsvn_wc/props.c:1060: without a local property, take only additions.
		if name == props.Mergeinfo && was && now && !base && !present {
			if added, ok := mergeinfo.CombineForked(before[name], nil, value); ok {
				value, modified = added, false
			}
		}
		if state != 'C' && (modified || !now && !base) {
			state = 'G'
		}
		conflict := modified && (now != present || !bytes.Equal(mine, value))
		if was && !now && base && !present && !bytes.Equal(before[name], info.BaseProperties[name]) {
			conflict = true
		}
		if base && !present && !was && now && name != props.Mergeinfo {
			conflict = true
		}
		if conflict && name == props.Mergeinfo && present && (now || options.RecordOnly) {
			if combined, ok := mergeinfo.CombineForked(before[name], mine, value); ok {
				value = combined
				conflict = false
			}
		}
		if conflict {
			state = 'C'
			switch options.Accept {
			case wc.ConflictBase:
				value = before[name]
			case wc.ConflictMine, wc.ConflictMineConflict, wc.ConflictWorking:
				value = mine
			case wc.ConflictTheirs, wc.ConflictTheirsConflict:
				value = after[name]
			default:
				conflicted = append(conflicted, name)
				continue
			}
		}
		if !options.DryRun {
			if err := database.SetProperty(ctx, targetPath, name, value, options.Force); err != nil {
				return 0, err
			}
		}
	}
	if len(conflicted) != 0 {
		if options.DryRun {
			return 'C', nil
		}
		return 'C', database.RecordPropertyConflictWithSources(ctx, targetPath, conflicted, before, info.WorkingProperties, after, m.left.child(rel, info.Kind), m.right.child(rel, info.Kind))
	}
	return state, nil
}

func mergeLocalPath(root, name string) string {
	if name == "." {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(name))
}
