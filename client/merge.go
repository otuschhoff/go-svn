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
	if err = checkReintegrate(ctx, db, target, &plan, options); err != nil {
		return err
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

// checkReintegrate reports why a reintegrate merge into target is not possible.
func checkReintegrate(ctx context.Context, db *wc.Database, target string, plan *automaticMerge, options MergeOptions) error {
	if err := requireSingleRevision(ctx, db, target, svn.DepthInfinity); err != nil {
		return err
	}
	var switched, modified bool
	err := db.Status(ctx, target, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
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
	return nil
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
	// merge.c:normalize_merge_sources_internal trims ranges older than
	// the source's first location. Don't bridge gaps between copies.
	if !checkAncestry && left.Target == right.Target && left.Revision.Kind == svn.RevisionNumber && left.Revision.Number == 0 {
		origin, err := client.mergeOrigin(ctx, right, targetPath)
		if err != nil || !origin.IsValid() {
			return err
		}
		left.Revision = numericRevision(origin)
	}
	a, err := client.resolveMergeSource(ctx, left, targetPath)
	if err != nil {
		return err
	}
	defer a.close()
	b, err := client.resolveMergeSource(ctx, right, targetPath)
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
		single, err = m.compareAncestry(ctx, a, b)
		if err != nil {
			return err
		}
	}
	return m.drive(ctx, client, a, b, single)
}

func (client *Client) resolveMergeSource(ctx context.Context, t DiffTarget, targetPath string) (*resolvedTarget, error) {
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

// mergeOrigin returns the first revision of the source, or InvalidRevnum if
// that is its tip and there is nothing to merge.
func (client *Client) mergeOrigin(ctx context.Context, source DiffTarget, targetPath string) (svn.Revnum, error) {
	tip, err := client.resolveMergeSource(ctx, source, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer tip.close()
	origin := tip.revision
	err = tip.session.GetLocationSegments(ctx, tip.path, tip.revision, tip.revision, 0, func(s ra.LocationSegment) error {
		if s.Path != "" || tip.url == tip.repositoryRoot {
			origin = min(origin, s.RangeStart)
		}
		return nil
	})
	if err != nil || origin == tip.revision {
		return svn.InvalidRevnum, err
	}
	return origin, nil
}

// compareAncestry reports whether one source is an ancestor of the other.
// merge.c:merge_locked2 compares unrelated sources without tracking.
func (m *mergeDriver) compareAncestry(ctx context.Context, a, b *resolvedTarget) (bool, error) {
	source, err := branchHistory(ctx, b, 0)
	if err != nil {
		return false, err
	}
	target, err := branchHistory(ctx, a, 0)
	if err != nil {
		return false, err
	}
	common := commonRevision(source, target)
	if !common.IsValid() {
		return false, nil
	}
	if common == a.revision || common == b.revision {
		return true, nil
	}
	m.cousin = &automaticMerge{MergeSummary: MergeSummary{Ancestor: common}, sourceHistory: source, targetHistory: target}
	return false, nil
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
	segments, err := mergeSourceSegments(ctx, tip, lo, hi)
	if err != nil {
		return nil, err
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

// mergeSourceSegments returns the locations of tip from hi down to lo.
func mergeSourceSegments(ctx context.Context, tip *resolvedTarget, lo, hi svn.Revnum) ([]ra.LocationSegment, error) {
	var segments []ra.LocationSegment
	err := tip.session.GetLocationSegments(ctx, tip.path, hi, hi, lo, func(s ra.LocationSegment) error {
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
	if len(segments) == 0 || segments[len(segments)-1].RangeStart <= lo || lo <= 0 {
		return segments, nil
	}
	found := false
	err = tip.session.GetLocationSegments(ctx, tip.path, hi, lo, 0, func(s ra.LocationSegment) error {
		if !found && s.Path != "" {
			found = true
			segments = append(segments, s)
		}
		return nil
	})
	return segments, err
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

// survivingRanges returns the ranges younger than the target's base in which
// the target still exists. It checks the first revision of each range rather
// than assuming that the path survived a replacement.
func (m *mergeDriver) survivingRanges(ctx context.Context, target *resolvedTarget, incoming mergeinfo.Rangelist) (mergeinfo.Rangelist, error) {
	var ranges mergeinfo.Rangelist
	for _, r := range incoming {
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
			return nil, err
		}
		if loc, ok := locations[rev]; ok && strings.TrimPrefix(loc, "/") == target.path {
			ranges = append(ranges, r)
		}
	}
	return ranges, nil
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
	key := "/" + target.path
	younger, err := m.survivingRanges(ctx, &target, incoming[key])
	if err != nil {
		return false, err
	}
	if len(younger) > 0 {
		implicit[key] = append(implicit[key], younger...)
	}
	filtered := mergeinfo.Remove(implicit, incoming, false)
	if len(filtered) > 0 {
		after[props.Mergeinfo] = []byte(mergeinfo.String(filtered))
		return true, nil
	}
	if old, ok := before[props.Mergeinfo]; ok {
		after[props.Mergeinfo] = old
	} else {
		delete(after, props.Mergeinfo)
	}
	return false, nil
}

// conflicts.c: recommend the old sibling only if the source moved (not
// copied) and the WC candidate shares its pre-move history.
func (m *mergeDriver) followMove(ctx context.Context, name, missing string) error {
	key := path.Join(m.left.Path, name)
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
		return err
	}
	if previous == "" || previous == key || path.Dir(previous) != path.Dir(key) || !svnpath.RelpathIsCanonical(previous) {
		return nil
	}
	sibling := path.Base(previous)
	if !filepath.IsLocal(sibling) || filepath.Base(sibling) != sibling || strings.EqualFold(sibling, ".svn") {
		return nil
	}
	candidate := filepath.Join(filepath.Dir(missing), sibling)
	stat, err := os.Lstat(candidate)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !stat.IsDir() {
		return nil
	}
	info, err := m.db.Info(ctx, candidate)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Kind != svn.NodeDir || info.Schedule != wc.ScheduleNormal || info.Conflict != nil || info.Presence != wc.PresenceNormal {
		return nil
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

func (m *mergeDriver) node(ctx context.Context, name string, before, after diffNode) error {
	if !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
		return svn.ErrRAIllegalURL
	}
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".svn") {
			return svn.ErrRAIllegalURL
		}
	}
	// A local delete conflicts with the delete half of a replacement;
	// the incoming add can still be installed over that deletion.
	replaceDeleted := before.kind == svn.NodeNone && m.blocked[name] == "deleted" && m.cousin != nil
	if replaceDeleted {
		delete(m.blocked, name)
	}
	replacing := before.kind == svn.NodeNone && m.deleted[name]
	if replacing {
		delete(m.deleted, name)
	}
	if !m.eligible(name) {
		if m.shadowed(name) {
			state := byte('U')
			switch {
			case before.kind == svn.NodeNone:
				state = 'A'
			case after.kind == svn.NodeNone:
				state = 'D'
			case after.kind == svn.NodeDir && equalProps(before.properties, after.properties):
				return nil
			}
			m.notify(notify.Notify{Path: mergeLocalPath(m.root, name), Action: notify.ActionUpdateShadowed, ContentState: state})
		}
		return nil
	}
	database, options := m.db, m.options
	if !m.sameRepository {
		delete(before.properties, props.Mergeinfo)
		delete(after.properties, props.Mergeinfo)
	}
	// A shallow range covers the directory's own properties, not its children.
	if p := m.paths[name]; p != nil && p.nonInheritable && m.start < m.end && before.kind == svn.NodeDir && after.kind == svn.NodeDir && !options.RecordOnly {
		for _, r := range p.current[path.Join(m.source, name)] {
			if !r.Inheritable && r.Start <= m.start && r.End >= m.end {
				return nil
			}
		}
	}
	if before.kind == svn.NodeNone && after.kind == svn.NodeNone {
		// An absent editor entry is unreadable, not a deletion.
		// When both sides are inaccessible we cannot install an override on the child.
		if parent := m.paths[path.Dir(name)]; parent != nil && parent.excludedChild {
			info, err := database.Info(ctx, mergeLocalPath(m.root, name))
			if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
				return err
			}
			if info != nil && (info.Presence == wc.PresenceServerExcluded || info.Presence == wc.PresenceExcluded) {
				parent.inheritable = false
				if m.touched != nil {
					m.touched["/"+path.Dir(name)] = true
				}
			}
		}
		m.blocked[name] = "absent"
		m.notify(notify.Notify{Action: notify.ActionSkip, Path: mergeLocalPath(m.root, name), ContentState: '!'})
		return nil
	}
	if options.RecordOnly {
		if before.kind == svn.NodeNone || after.kind == svn.NodeNone {
			return nil
		}
		old, was := before.properties[props.Mergeinfo]
		next, now := after.properties[props.Mergeinfo]
		if was == now && bytes.Equal(old, next) {
			return nil
		}
		local := mergeLocalPath(m.root, name)
		info, err := database.Info(ctx, local)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Kind != before.kind || info.Conflict != nil || info.Schedule == wc.ScheduleDelete {
			return m.skip(name, 'C')
		}
		if _, err := m.filterIncoming(ctx, info, before.properties, after.properties); err != nil {
			return err
		}
		if equalProps(before.properties, after.properties) {
			return nil
		}
		state, err := m.applyMergedProperties(ctx, name, local, before.properties, after.properties)
		if err != nil {
			return err
		}
		m.trackMergeinfo(name, before.properties, after.properties, state)
		m.notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: state})
		return nil
	}
	leftRevision, rightRevision := m.start, m.end
	local := mergeLocalPath(m.root, name)
	if options.FollowMove != nil && m.single && m.sameRepository && m.start < m.end && before.kind == svn.NodeDir && after.kind == svn.NodeDir && name != "." {
		if _, err := os.Lstat(local); errors.Is(err, os.ErrNotExist) {
			if _, err := database.InfoIncludingConflicts(ctx, local); errors.Is(err, svn.ErrWCPathNotFound) {
				if err := m.followMove(ctx, name, local); err != nil {
					return err
				}
			}
		}
	}
	for parent := name; parent != "."; parent = path.Dir(parent) {
		if to := m.redirects[parent]; to != "" {
			local = filepath.Join(to, filepath.FromSlash(strings.TrimPrefix(name, parent)))
			break
		}
	}
	for parent, dir := path.Dir(name), filepath.Dir(local); parent != "."; parent, dir = path.Dir(parent), filepath.Dir(dir) {
		if options.DryRun && m.added[parent] {
			continue
		}
		stat, err := os.Lstat(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err != nil || !stat.IsDir() {
			return m.skip(parent, '!')
		}
	}
	info, err := database.InfoIncludingConflicts(ctx, local)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if info != nil && info.Conflict != nil && !replaceDeleted && !m.added[name] {
		return m.skip(name, 'C')
	}
	stat, err := os.Lstat(local)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	conflict := func(reason, action string, kind svn.NodeKind) error {
		m.blocked[name] = reason
		if !options.DryRun {
			right := m.right.child(name, after.kind)
			// A blocked delete hides the following add of a replacement.
			if action == "deleted" {
				incoming, err := m.base.CheckPath(ctx, right.Path, right.Revision)
				if err != nil {
					return err
				}
				if incoming == svn.NodeFile || incoming == svn.NodeDir {
					action, right.Kind = "replaced", incoming
				}
			}
			if err := database.RecordMergeTreeConflict(ctx, local, reason, action, m.left.child(name, before.kind), right); err != nil {
				return err
			}
		}
		m.notify(notify.Notify{Action: notify.ActionTreeConflict, Path: local, Kind: kind})
		return nil
	}
	if before.kind == svn.NodeNone {
		if options.DryRun && (replacing || m.added[path.Dir(name)]) {
			info, stat = nil, nil
		}
		existingDir := stat != nil && stat.IsDir() && after.kind == svn.NodeDir
		if info != nil && info.Schedule != wc.ScheduleDelete && info.Presence != wc.PresenceNotPresent {
			if stat == nil {
				return m.skip(name, '!')
			}
			reason := "obstructed"
			if info.Schedule == wc.ScheduleAdd || info.Schedule == wc.ScheduleReplace {
				reason = "added"
			}
			return conflict(reason, "added", info.Kind)
		}
		if stat != nil && !existingDir {
			return m.skip(name, '~')
		}
		if !options.DryRun {
			source := m.right.child(name, after.kind)
			var entry *svn.Dirent
			// Never commit unseen children by copying a shallow or obstructed tree.
			copyNode := m.sameRepository && (after.kind == svn.NodeFile || options.Depth == svn.DepthInfinity || options.Depth == svn.DepthUnknown)
			if copyNode && existingDir {
				children, err := os.ReadDir(local)
				if err != nil {
					return err
				}
				copyNode = len(children) == 0
			}
			if copyNode {
				entry, err = m.base.Stat(ctx, source.Path, source.Revision)
				if err != nil {
					return err
				}
				if entry == nil || entry.Kind != source.Kind {
					return svn.ErrFSNotFound
				}
				if source.Kind == svn.NodeDir {
					_, _, p, err := m.base.GetDir(ctx, source.Path, source.Revision, 0)
					if err != nil {
						return err
					}
					after.properties = regularProps(p)
				}
			}
			if after.kind == svn.NodeDir {
				if !existingDir {
					err = os.Mkdir(local, 0o755) //nolint:gosec // working-copy directory respects user umask
				}
			} else {
				var f *os.File
				f, err = os.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // working-copy merged file respects umask
				if err == nil {
					_, err = f.Write(after.content)
					if closeErr := f.Close(); err == nil {
						err = closeErr
					}
				}
			}
			if err != nil {
				return err
			}
			if copyNode {
				if err := database.AddMergeCopy(ctx, local, source, *entry, after.properties, after.content); err != nil {
					return err
				}
			} else if err := database.Add(ctx, local, wc.AddOptions{Depth: svn.DepthEmpty, NoIgnore: true, Force: info != nil && info.Schedule == wc.ScheduleDelete}); err != nil {
				return err
			}
			if !copyNode && len(after.properties) > 0 {
				if _, err := m.applyMergedProperties(ctx, name, local, nil, after.properties); err != nil {
					return err
				}
			}
		}
		parent := m.paths[path.Dir(name)]
		_, explicit := after.properties[props.Mergeinfo]
		recordAdded := explicit || parent != nil && (parent.nonInheritable || m.cousin != nil && options.Depth == svn.DepthFiles)
		if (recordAdded || parent != nil && parent.excludedChild) && m.paths != nil && (m.start < m.end || m.cousin != nil) && !options.DryRun {
			// Added subtrees can only record revisions in which that path existed.
			key := m.right.child(name, after.kind).Path
			var history mergeinfo.Rangelist
			historyStart := m.start
			if m.cousin != nil {
				historyStart = m.cousin.Ancestor
			}
			err := m.base.GetLocationSegments(ctx, key, m.end, m.end, historyStart, func(s ra.LocationSegment) error {
				if strings.TrimPrefix(s.Path, "/") == key {
					history = append(history, mergeinfo.Range{Start: s.RangeStart - 1, End: s.RangeEnd, Inheritable: true})
				}
				return nil
			})
			if err != nil {
				return err
			}
			if m.addedHistory == nil {
				m.addedHistory = make(map[string]mergeinfo.Rangelist)
			}
			m.addedHistory[name] = history
			if recordAdded {
				m.newMergeinfo = append(m.newMergeinfo, name)
			}
		}
		m.added[name] = true
		m.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: local, Kind: after.kind})
		return nil
	}
	action := "edited"
	if after.kind == svn.NodeNone {
		action = "deleted"
	}
	if m.added[name] && before.kind == svn.NodeDir && after.kind == svn.NodeDir {
		if options.DryRun || info != nil && info.Copied && equalProps(info.WorkingProperties, after.properties) {
			return nil
		}
		_, err := m.applyMergedProperties(ctx, name, local, before.properties, after.properties)
		return err
	}
	if options.DryRun && m.added[name] {
		return nil
	}
	if info != nil && (info.Presence == wc.PresenceExcluded || info.Presence == wc.PresenceServerExcluded) {
		return m.skip(name, '!')
	}
	if info == nil || info.Schedule == wc.ScheduleDelete || info.Presence == wc.PresenceNotPresent {
		reason := "missing"
		switch {
		case info != nil && info.Schedule == wc.ScheduleDelete:
			reason = "deleted"
			if info.MovedTo != "" && info.OperationDepth > 1 && info.CopyFromPath != "" {
				reason = "moved-away"
			}
		case stat != nil:
			return m.skip(name, '~')
		case name != ".":
			parent, err := database.Info(ctx, filepath.Dir(local))
			if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
				return err
			}
			if parent != nil && (parent.Depth == svn.DepthEmpty || parent.Depth == svn.DepthFiles && before.kind == svn.NodeDir) {
				return m.skip(name, '!')
			}
		}
		return conflict(reason, action, before.kind)
	}
	if stat == nil {
		return m.skip(name, '!')
	}
	special := stat.Mode()&os.ModeSymlink != 0 && len(info.WorkingProperties[props.Special]) != 0
	if stat.IsDir() != (info.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() && !special {
		return m.skip(name, '~')
	}
	if info.Kind != before.kind {
		reason := "obstructed"
		if info.Schedule == wc.ScheduleAdd || info.Schedule == wc.ScheduleReplace {
			reason = "added"
		}
		return conflict(reason, action, info.Kind)
	}
	kw := props.KeywordContext{Author: info.ChangedAuthor, Basename: filepath.Base(local), Date: info.ChangedDate, Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL}
	contract := func(mine []byte) ([]byte, error) {
		spec := info.WorkingProperties[props.Keywords]
		if len(spec) == 0 || special {
			return mine, nil
		}
		var contracted bytes.Buffer
		err := props.Translate(bytes.NewReader(mine), &contracted, "", props.ParseKeywords(string(spec), kw), false, true)
		return contracted.Bytes(), err
	}
	readMine := func() ([]byte, error) {
		if contents, ok := m.dryContents[name]; ok {
			return contents, nil
		}
		if special {
			target, err := os.Readlink(local)
			return props.EncodeSpecial(target), err
		}
		return os.ReadFile(local)
	}
	if after.kind == svn.NodeNone {
		if name == "." && before.kind != svn.NodeFile {
			return svn.ErrClientNotReadyToMerge
		}
		if !options.Force && before.kind == svn.NodeDir {
			if err := m.checkDirDelete(ctx, name, info.Path); err != nil {
				if errors.Is(err, svn.ErrClientModified) {
					return conflict("edited", "deleted", before.kind)
				}
				return err
			}
		}
		if !options.Force && before.kind == svn.NodeFile {
			mine, err := readMine()
			if err != nil {
				return err
			}
			mine, err = contract(mine)
			if err != nil {
				return err
			}
			if !bytes.Equal(mine, before.content) || !sameDeleteProps(info.WorkingProperties, before.properties) {
				return conflict("edited", "deleted", before.kind)
			}
		}
		if !options.DryRun {
			// merge.c:merge_file_deleted compares with the left source, not BASE.
			// A matching file may be a local add from an earlier merge range.
			if err := database.Delete(ctx, local, wc.DeleteOptions{Force: options.Force || before.kind == svn.NodeFile}); err != nil {
				if errors.Is(err, svn.ErrClientModified) {
					return conflict("edited", "deleted", before.kind)
				}
				return err
			}
		}
		m.deleted[name] = true
		m.notify(notify.Notify{Action: notify.ActionUpdateDelete, Path: local, Kind: before.kind})
		return nil
	}
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, Kind: before.kind}
	if before.kind == svn.NodeFile && !bytes.Equal(before.content, after.content) {
		mine, err := readMine()
		if err != nil {
			return err
		}
		eol := string(info.WorkingProperties[props.EOLStyle])
		binary := props.IsBinaryMIMEType(string(info.WorkingProperties[props.MIMEType]))
		if binary {
			eol = ""
		}
		working := mine
		mine, err = contract(mine)
		if err != nil {
			return err
		}
		if style := string(after.properties[props.EOLStyle]); !binary && style != "" && eol != style && eol == string(before.properties[props.EOLStyle]) {
			eol = style
			if err := internaldiff3.TranslateEOL(eol, &mine); err != nil {
				return err
			}
		}
		if err := internaldiff3.TranslateEOL(eol, &before.content, &after.content); err != nil {
			return err
		}
		var merged internaldiff3.Result
		if binary && !bytes.Equal(mine, before.content) {
			merged = internaldiff3.Result{Contents: mine, Conflicted: !bytes.Equal(mine, after.content)}
		} else {
			ext := database.ConflictExtension(local)
			favor := internaldiff3.Markers
			switch options.Accept {
			case wc.ConflictMineConflict:
				favor = internaldiff3.Mine
			case wc.ConflictTheirsConflict:
				favor = internaldiff3.Theirs
			}
			mineLabel, leftLabel, rightLabel := ".working"+ext, ".merge-left.r"+revisionString(leftRevision)+ext, ".merge-right.r"+revisionString(rightRevision)+ext
			external := options.ExternalDiff3 != "" && !binary && !bytes.Equal(mine, before.content)
			if external {
				merged, err = internaldiff3.External(ctx, options.ExternalDiff3, mine, before.content, after.content, mineLabel, leftLabel, rightLabel)
				if err != nil {
					return err
				}
			}
			if !external || merged.Conflicted && favor != internaldiff3.Markers {
				var mergeErr error
				merged, mergeErr = internaldiff3.MergeWithFavorContext(ctx, before.content, mine, after.content, mineLabel, leftLabel, rightLabel, diff.Options{IgnoreAllSpace: options.IgnoreAllSpace, IgnoreEOL: options.IgnoreEOL, IgnoreSpaceChange: options.IgnoreSpaceChange}, favor)
				if mergeErr != nil {
					return fmt.Errorf("merge file contents: %w", mergeErr)
				}
			}
		}
		if merged.Conflicted {
			if err := internaldiff3.TranslateEOL(eol, &merged.Contents); err != nil {
				return err
			}
		}
		event.ContentState = 'U'
		// merge.c:2205-2233 checks WC modifications, not just the left source.
		if bytes.Equal(mine, merged.Contents) && !merged.Conflicted {
			event.ContentState = 0
		} else if info.Schedule == wc.ScheduleAdd && !info.Copied || info.Checksum != nil && !info.Checksum.Equal(svn.Sum(info.Checksum.Kind, mine)) {
			event.ContentState = 'G'
		}
		if merged.Conflicted {
			event.ContentState = 'C'
			switch options.Accept {
			case wc.ConflictWorking:
				merged.Contents = mine
			case wc.ConflictBase:
				merged.Contents = before.content
			case wc.ConflictMine:
				merged.Contents = mine
			case wc.ConflictTheirs:
				merged.Contents = after.content
			case wc.ConflictPostpone:
				if options.DryRun {
					break
				}
				if err := database.RecordTextConflictWithSources(ctx, local, before.content, mine, after.content, m.left.child(name, before.kind), m.right.child(name, after.kind)); err != nil {
					return err
				}
			}
		}
		spec := info.WorkingProperties[props.Keywords]
		if bytes.Equal(spec, before.properties[props.Keywords]) {
			spec = after.properties[props.Keywords]
		}
		if len(spec) > 0 && !special {
			var expanded bytes.Buffer
			if err := props.Translate(bytes.NewReader(merged.Contents), &expanded, "", props.ParseKeywords(string(spec), kw), true, true); err != nil {
				return err
			}
			merged.Contents = expanded.Bytes()
		}
		if options.DryRun {
			if m.dryContents == nil {
				m.dryContents = make(map[string][]byte)
			}
			m.dryContents[name] = merged.Contents
		} else if !bytes.Equal(working, merged.Contents) {
			if special {
				if !merged.Conflicted || options.Accept == wc.ConflictTheirs || options.Accept == wc.ConflictBase {
					target, err := props.DecodeSpecial(merged.Contents)
					if err != nil {
						return err
					}
					dir, err := os.MkdirTemp(filepath.Join(database.RootPath(), ".svn", "tmp"), "link-")
					if err != nil {
						return err
					}
					defer func() { _ = os.RemoveAll(dir) }()
					link := filepath.Join(dir, "link")
					if err := os.Symlink(target, link); err != nil {
						return err
					}
					if err := os.Rename(link, local); err != nil {
						return err
					}
				}
			} else if err := os.WriteFile(local, merged.Contents, 0o644); err != nil { //nolint:gosec // working-copy merged file respects user umask
				return err
			}
		}
	}
	kept, err := m.filterIncoming(ctx, info, before.properties, after.properties)
	if err != nil {
		return err
	}
	// A filtered property update is still operative when the result matches BASE.
	if kept && m.cousin != nil {
		event.PropertyState = 'U'
	}
	if !equalProps(before.properties, after.properties) {
		event.PropertyState, err = m.applyMergedProperties(ctx, name, local, before.properties, after.properties)
		if err != nil {
			return err
		}
	}
	if !special && before.kind == svn.NodeFile && event.PropertyState == 'U' && event.ContentState == 0 && !bytes.Equal(before.properties[props.EOLStyle], after.properties[props.EOLStyle]) {
		mine, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		if info.Checksum != nil && !info.Checksum.Equal(svn.Sum(info.Checksum.Kind, mine)) {
			event.ContentState = 'G'
		}
		if eol := string(after.properties[props.EOLStyle]); eol != "" && !options.DryRun {
			translated := mine
			if err := internaldiff3.TranslateEOL(eol, &translated); err != nil {
				return err
			}
			if !bytes.Equal(mine, translated) {
				if err := os.WriteFile(local, translated, 0o644); err != nil { //nolint:gosec // working-copy merged file respects user umask
					return err
				}
			}
		}
	}
	if parent := m.paths[path.Dir(name)]; options.Depth != svn.DepthFiles && name != "." && parent != nil && parent.nonInheritable && event.PropertyState == 'U' && !bytes.Equal(before.properties[props.Mergeinfo], after.properties[props.Mergeinfo]) {
		event.PropertyState = 'G'
	}
	m.trackMergeinfo(name, before.properties, after.properties, event.PropertyState)
	// One rollback drive reports a deletion, not intermediate pristine edits.
	if p := m.paths[name]; p != nil && p.created > m.driveEnd && m.start > m.end && event.ContentState == 'U' && event.PropertyState == 0 && m.end >= p.created {
		return nil
	}
	if event.ContentState != 0 || event.PropertyState != 0 {
		m.notify(event)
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
			return err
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
		src := path.Join(m.left.Path, name, rel)
		var left svn.Props
		switch s.Kind {
		case svn.NodeDir:
			entries, _, p, err := m.base.GetDir(ctx, src, m.start, svn.DirentKind)
			if err != nil {
				return err
			}
			left = p
			for _, entry := range entries {
				expected[path.Join(rel, entry.Path)] = entry.Kind
			}
		case svn.NodeFile:
			var buf bytes.Buffer
			_, p, err := m.base.GetFile(ctx, src, m.start, &buf, true)
			if err != nil {
				return err
			}
			left = p
			mine, err := os.ReadFile(s.Path)
			if err != nil {
				return err
			}
			if !bytes.Equal(mine, buf.Bytes()) {
				return svn.ErrClientModified
			}
		default:
			return svn.ErrClientModified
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
