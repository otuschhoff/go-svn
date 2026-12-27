package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	return client.reintegrateMerge(ctx, target, right, plan, options)
}

func (client *Client) reintegrateMerge(ctx context.Context, target, right string, plan automaticMerge, options MergeOptions) error {
	db, err := wc.Open(ctx, target, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return withMergeLock(ctx, db, target, options, func() error { return client.reintegrateLocked(ctx, db, target, right, plan, options) })
}

// withMergeLock holds the write lock for a merge into target, none for a dry run.
func withMergeLock(ctx context.Context, db *wc.Database, target string, options MergeOptions, operation func() error) error {
	if options.DryRun {
		return operation()
	}
	return db.WithLock(ctx, target, false, func() error {
		if err := db.VerifyNoWork(ctx); err != nil {
			return err
		}
		return operation()
	})
}

func (client *Client) reintegrateLocked(ctx context.Context, db *wc.Database, target, right string, plan automaticMerge, options MergeOptions) error {
	if err := checkReintegrateTarget(ctx, db, target, plan, options); err != nil {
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

func checkReintegrateTarget(ctx context.Context, db *wc.Database, target string, plan automaticMerge, options MergeOptions) error {
	if err := requireSingleRevision(ctx, db, target); err != nil {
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
	switch {
	case switched:
		return svn.NewError(svn.ErrClientNotReadyToMerge, "Cannot merge into a working copy with a switched subtree")
	case modified:
		return svn.NewError(svn.ErrClientNotReadyToMerge, "Cannot merge into a working copy that has local modifications")
	case options.RecordOnly || options.Force || options.IgnoreAncestry || options.Depth > svn.DepthUnknown && options.Depth != svn.DepthInfinity:
		return svn.ErrIncorrectParams
	case len(plan.missing) > 0:
		return plan.notReady()
	default:
		return nil
	}
}

// notReady reports the target revisions that were not merged to the source.
func (plan *automaticMerge) notReady() error {
	var missing strings.Builder
	for _, name := range slices.Sorted(maps.Keys(plan.missing)) {
		var ranges mergeinfo.Rangelist
		for _, rev := range slices.Backward(plan.missing[name]) {
			if last := len(ranges) - 1; last >= 0 && ranges[last].End == rev-1 {
				ranges[last].End = rev
			} else {
				ranges = append(ranges, mergeinfo.Range{Start: rev - 1, End: rev, Inheritable: true})
			}
		}
		info := mergeinfo.String(mergeinfo.Mergeinfo{"/" + path.Join(plan.TargetPath, name): ranges})
		fmt.Fprintf(&missing, "  %s\n    Missing ranges: %s\n", path.Join(plan.SourcePath, name), info)
	}
	return svn.NewError(svn.ErrClientNotReadyToMerge, fmt.Sprintf("Reintegrate can only be used if revisions %d through %d were previously merged from %s to the reintegrate source, but this is not the case:\n%s", plan.Ancestor+1, max(plan.TargetRevision, plan.SourceRevision), plan.targetURL, missing.String()))
}

func errRecordTwoSources() error {
	return svn.NewError(svn.ErrIncorrectParams, "Use of two URLs is not compatible with mergeinfo modification")
}

// MergeTwoSources applies the differences between left and right to targetPath.
func (client *Client) MergeTwoSources(ctx context.Context, left, right DiffTarget, targetPath string, options MergeOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	if options.RecordOnly && options.IgnoreAncestry {
		return errRecordTwoSources()
	}
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	if !options.AllowMixedRevisions {
		if err := requireSingleRevision(ctx, database, targetPath); err != nil {
			return err
		}
	}
	return withMergeLock(ctx, database, targetPath, options, func() error {
		return client.mergeRange(ctx, database, left, right, targetPath, options, !options.IgnoreAncestry, false, 0, nil)
	})
}

func (client *Client) mergeRange(ctx context.Context, database *wc.Database, left, right DiffTarget, targetPath string, options MergeOptions, checkAncestry, moreRanges bool, gapEnd svn.Revnum, touched map[string]bool) error {
	// merge.c:normalize_merge_sources_internal trims ranges older than
	// the source's first location. Don't bridge gaps between copies.
	if !checkAncestry && left.Target == right.Target && left.Revision.Kind == svn.RevisionNumber && left.Revision.Number == 0 {
		origin, done, err := client.trimZeroStart(ctx, right, targetPath)
		if err != nil || done {
			return err
		}
		left.Revision = numericRevision(origin)
	}
	a, err := client.resolveMergeTarget(ctx, left, targetPath)
	if err != nil {
		return err
	}
	defer a.close()
	b, err := client.resolveMergeTarget(ctx, right, targetPath)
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
		single, err = m.checkMergeAncestry(ctx, a, b)
		if err != nil {
			return err
		}
		if options.RecordOnly && !single && m.cousin == nil {
			return errRecordTwoSources()
		}
	}
	return m.drive(ctx, client, a, b, single)
}

func (client *Client) resolveMergeTarget(ctx context.Context, t DiffTarget, targetPath string) (*resolvedTarget, error) {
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

func (client *Client) trimZeroStart(ctx context.Context, right DiffTarget, targetPath string) (svn.Revnum, bool, error) {
	tip, err := client.resolveMergeTarget(ctx, right, targetPath)
	if err != nil {
		return 0, true, err
	}
	defer tip.close()
	origin := tip.revision
	err = tip.session.GetLocationSegments(ctx, tip.path, tip.revision, tip.revision, 0, func(s ra.LocationSegment) error {
		if s.Path != "" || tip.url == tip.repositoryRoot {
			origin = min(origin, s.RangeStart)
		}
		return nil
	})
	return origin, origin == tip.revision, err
}

// merge.c:merge_locked2 compares unrelated sources without tracking.
func (m *mergeDriver) checkMergeAncestry(ctx context.Context, a, b *resolvedTarget) (bool, error) {
	source, err := branchHistory(ctx, b, 0)
	if err != nil {
		return false, err
	}
	target, err := branchHistory(ctx, a, 0)
	if err != nil {
		return false, err
	}
	common := commonRevision(source, target)
	single := common.IsValid() && (common == a.revision || common == b.revision)
	if common.IsValid() && !single {
		m.cousin = &automaticMerge{MergeSummary: MergeSummary{Ancestor: common}, sourceHistory: source, targetHistory: target}
		if rel, ok := svnpath.URISkipAncestor(a.repositoryRoot, a.url); ok {
			m.cousin.removedPath = "/" + rel
			m.cousin.removed = mergeinfo.IntersectRangelists(target["/"+rel], mergeinfo.Rangelist{{Start: common, End: a.revision, Inheritable: true}}, false)
		}
	}
	return single, nil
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
	if len(options.Ranges) == 0 && options.IgnoreAncestry {
		return svn.NewError(svn.ErrIncorrectParams, "Cannot merge automatically while ignoring mergeinfo")
	}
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
		if err := requireSingleRevision(ctx, database, targetPath); err != nil {
			return err
		}
	}
	return withMergeLock(ctx, database, targetPath, options, func() error {
		return client.mergeRangesLocked(ctx, database, source, targetPath, options)
	})
}

func (client *Client) mergeRangesLocked(ctx context.Context, database *wc.Database, source, targetPath string, options MergeOptions) error {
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
	segments, err := client.liveMergeSegments(ctx, source, lo, hi)
	if err != nil {
		return nil, err
	}
	return buildMergeSegments(segments, r, lo), nil
}

func (client *Client) liveMergeSegments(ctx context.Context, source string, lo, hi svn.Revnum) ([]ra.LocationSegment, error) {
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
	return segments, nil
}

func buildMergeSegments(segments []ra.LocationSegment, r svn.RevisionRange, lo svn.Revnum) []mergeSegment {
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
	return ranges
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

func requireSingleRevision(ctx context.Context, database *wc.Database, targetPath string) error {
	revision := svn.InvalidRevnum
	return database.Status(ctx, targetPath, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(status *wc.Status) error {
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
	implicit, err := m.selfReferentialHistory(ctx, &target, incoming)
	if err != nil {
		return false, err
	}
	filtered := mergeinfo.Remove(implicit, incoming, true)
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

func (m *mergeDriver) selfReferentialHistory(ctx context.Context, target *resolvedTarget, incoming mergeinfo.Mergeinfo) (mergeinfo.Mergeinfo, error) {
	implicit, err := branchHistory(ctx, target, 0)
	if err != nil {
		return nil, err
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
		locations, locErr := m.base.GetLocations(ctx, target.path, target.revision, []svn.Revnum{rev})
		if errors.Is(locErr, svn.ErrFSNotFound) || errors.Is(locErr, svn.ErrFSNoSuchRevision) || errors.Is(locErr, svn.ErrClientUnrelatedResources) {
			continue
		}
		if locErr != nil {
			return nil, locErr
		}
		if loc, ok := locations[rev]; ok && strings.TrimPrefix(loc, "/") == target.path {
			implicit[key] = append(implicit[key], r)
		}
	}
	return implicit, nil
}

// conflicts.c: recommend the old sibling only if the source moved (not
// copied) and the WC candidate shares its pre-move history.
func (m *mergeDriver) followMove(ctx context.Context, name, missing string) error {
	previous, moved, err := m.findMovedSource(ctx, path.Join(m.left.Path, name))
	if err != nil || previous == "" {
		return err
	}
	candidate, info, err := m.validateMoveCandidate(ctx, missing, path.Base(previous))
	if err != nil || info == nil {
		return err
	}
	related, err := m.isMoveCandidateRelated(ctx, previous, moved, info)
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

func (m *mergeDriver) findMovedSource(ctx context.Context, key string) (string, svn.Revnum, error) {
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
		return "", 0, err
	}
	if previous == "" || previous == key || path.Dir(previous) != path.Dir(key) || !svnpath.RelpathIsCanonical(previous) {
		return "", 0, nil
	}
	return previous, moved, nil
}

func (m *mergeDriver) validateMoveCandidate(ctx context.Context, missing, sibling string) (string, *wc.Info, error) {
	if !filepath.IsLocal(sibling) || filepath.Base(sibling) != sibling || strings.EqualFold(sibling, ".svn") {
		return "", nil, nil
	}
	candidate := filepath.Join(filepath.Dir(missing), sibling)
	stat, err := os.Lstat(candidate)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("stat move candidate %s: %w", candidate, err)
	}
	if !stat.IsDir() {
		return "", nil, nil
	}
	info, err := m.db.Info(ctx, candidate)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if info.Kind != svn.NodeDir || info.Schedule != wc.ScheduleNormal || info.Conflict != nil || info.Presence != wc.PresenceNormal {
		return "", nil, nil
	}
	return candidate, info, nil
}

func (m *mergeDriver) isMoveCandidateRelated(ctx context.Context, previous string, moved svn.Revnum, info *wc.Info) (bool, error) {
	kind, err := m.base.CheckPath(ctx, previous, moved)
	if err != nil || kind != svn.NodeNone {
		return false, err
	}
	var related bool
	err = m.base.GetLocationSegments(ctx, info.RepositoryPath, info.Revision, info.Revision, 0, func(s ra.LocationSegment) error {
		if strings.TrimPrefix(s.Path, "/") == previous && s.RangeStart < moved {
			related = true
		}
		return nil
	})
	return related, err
}

func (m *mergeDriver) node(ctx context.Context, name string, before, after diffNode) error {
	if !validMergeNodePath(name) {
		return svn.ErrRAIllegalURL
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
		m.notifyShadowed(name, before, after)
		return nil
	}
	if !m.sameRepository {
		delete(before.properties, props.Mergeinfo)
		delete(after.properties, props.Mergeinfo)
	}
	if m.skipShallowDirProps(name, before, after) {
		return nil
	}
	if before.kind == svn.NodeNone && after.kind == svn.NodeNone {
		return m.handleAbsentNode(ctx, name)
	}
	if m.options.RecordOnly {
		return m.recordOnlyNode(ctx, name, before, after)
	}
	return m.applyNode(ctx, name, before, after, replaceDeleted, replacing)
}

func validMergeNodePath(name string) bool {
	if !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(part, ".svn") {
			return false
		}
	}
	return true
}

func (m *mergeDriver) notifyShadowed(name string, before, after diffNode) {
	if m.options.RecordOnly || !m.shadowed(name) {
		return
	}
	state := byte('U')
	switch {
	case before.kind == svn.NodeNone && after.kind == svn.NodeDir:
		return // reported by closeShadowed, after its children
	case before.kind == svn.NodeNone:
		state = 'A'
	case after.kind == svn.NodeNone:
		state = 'D'
	case after.kind == svn.NodeDir && equalProps(before.properties, after.properties):
		return
	}
	m.notify(notify.Notify{Path: mergeLocalPath(m.root, name), Action: notify.ActionUpdateShadowed, ContentState: state})
}

// closeShadowed reports a directory added below a skipped one. It returns false for other directories.
func (m *mergeDriver) closeShadowed(name string) bool {
	if !m.shadowed(name) {
		return false
	}
	if !m.options.RecordOnly {
		m.notify(notify.Notify{Path: mergeLocalPath(m.root, name), Action: notify.ActionUpdateShadowed, ContentState: 'A'})
	}
	return true
}

// A shallow range covers the directory's own properties, not its children.
func (m *mergeDriver) skipShallowDirProps(name string, before, after diffNode) bool {
	p := m.paths[name]
	if p == nil || !p.nonInheritable || m.start >= m.end || before.kind != svn.NodeDir || after.kind != svn.NodeDir || m.options.RecordOnly {
		return false
	}
	for _, r := range p.current[path.Join(m.source, name)] {
		if !r.Inheritable && r.Start <= m.start && r.End >= m.end {
			return true
		}
	}
	return false
}

func (m *mergeDriver) handleAbsentNode(ctx context.Context, name string) error {
	// An absent editor entry is unreadable, not a deletion.
	// When both sides are inaccessible we cannot install an override on the child.
	if err := m.markExcludedParentNonInheritable(ctx, name); err != nil {
		return err
	}
	m.blocked[name] = "absent"
	m.notify(notify.Notify{Action: notify.ActionSkip, Path: mergeLocalPath(m.root, name), ContentState: '!'})
	return nil
}

func (m *mergeDriver) markExcludedParentNonInheritable(ctx context.Context, name string) error {
	parent := m.paths[path.Dir(name)]
	if parent == nil || !parent.excludedChild {
		return nil
	}
	info, err := m.db.Info(ctx, mergeLocalPath(m.root, name))
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if info != nil && (info.Presence == wc.PresenceServerExcluded || info.Presence == wc.PresenceExcluded) {
		parent.inheritable = false
		if m.touched != nil {
			m.touched["/"+path.Dir(name)] = true
		}
	}
	return nil
}

func (m *mergeDriver) recordOnlyNode(ctx context.Context, name string, before, after diffNode) error {
	local := mergeLocalPath(m.root, name)
	if missing, err := m.missingNode(ctx, name, local); err != nil || missing != "" {
		return m.skipMissing(missing, err)
	}
	if before.kind == svn.NodeNone || after.kind == svn.NodeNone || sameMergeinfo(before, after) {
		return nil
	}
	info, err := m.db.Info(ctx, local)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Kind != before.kind || info.Conflict != nil || info.Schedule == wc.ScheduleDelete {
		return m.skip(name, 'C')
	}
	if _, filterErr := m.filterIncoming(ctx, info, before.properties, after.properties); filterErr != nil {
		return filterErr
	}
	if sameMergeinfo(before, after) {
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

func sameMergeinfo(a, b diffNode) bool {
	old, was := a.properties[props.Mergeinfo]
	next, now := b.properties[props.Mergeinfo]
	return was == now && bytes.Equal(old, next)
}

func (m *mergeDriver) skipMissing(name string, err error) error {
	if err != nil {
		return err
	}
	return m.skip(name, '!')
}

// missingNode returns the topmost path at or above name that is versioned but not on disk.
func (m *mergeDriver) missingNode(ctx context.Context, name, local string) (string, error) {
	missing, err := m.checkMergeParents(name, local)
	if err != nil {
		return "", err
	}
	if missing == "" {
		if _, err = os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		missing = name
	}
	info, err := m.db.Info(ctx, mergeLocalPath(m.root, missing))
	switch {
	case errors.Is(err, svn.ErrWCPathNotFound):
		parent, parentErr := m.db.Info(ctx, filepath.Dir(mergeLocalPath(m.root, missing)))
		if parentErr != nil && !errors.Is(parentErr, svn.ErrWCPathNotFound) {
			return "", parentErr
		}
		if parent != nil && parent.Depth == svn.DepthEmpty {
			return missing, nil
		}
		return "", nil
	case err != nil:
		return "", err
	case info.Schedule == wc.ScheduleDelete || info.Presence == wc.PresenceNotPresent:
		return "", nil
	default:
		return missing, nil
	}
}

func (m *mergeDriver) applyNode(ctx context.Context, name string, before, after diffNode, replaceDeleted, replacing bool) error {
	local, err := m.resolveMergeLocalPath(ctx, name, before, after)
	if err != nil {
		return err
	}
	if missingParent, parentErr := m.checkMergeParents(name, local); parentErr != nil {
		return parentErr
	} else if missingParent != "" {
		return m.skip(missingParent, '!')
	}
	info, err := m.db.InfoIncludingConflicts(ctx, local)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if info != nil && info.Conflict != nil && !replaceDeleted && !m.added[name] {
		return m.skip(name, 'C')
	}
	stat, err := os.Lstat(local)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat merge target %s: %w", local, err)
	}
	if before.kind == svn.NodeNone {
		return m.mergeAddNode(ctx, name, local, info, stat, before, after, replacing)
	}
	return m.mergeExistingNode(ctx, name, local, info, stat, before, after)
}

func (m *mergeDriver) resolveMergeLocalPath(ctx context.Context, name string, before, after diffNode) (string, error) {
	local := mergeLocalPath(m.root, name)
	if err := m.maybeFollowMove(ctx, name, local, before, after); err != nil {
		return "", err
	}
	for parent := name; parent != "."; parent = path.Dir(parent) {
		if to := m.redirects[parent]; to != "" {
			return filepath.Join(to, filepath.FromSlash(strings.TrimPrefix(name, parent))), nil
		}
	}
	return local, nil
}

func (m *mergeDriver) maybeFollowMove(ctx context.Context, name, local string, before, after diffNode) error {
	if m.options.FollowMove == nil || !m.single || !m.sameRepository || m.start >= m.end || before.kind != svn.NodeDir || after.kind != svn.NodeDir || name == "." {
		return nil
	}
	if _, lstatErr := os.Lstat(local); !errors.Is(lstatErr, os.ErrNotExist) {
		return nil
	}
	if _, infoErr := m.db.InfoIncludingConflicts(ctx, local); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
		return nil
	}
	return m.followMove(ctx, name, local)
}

func (m *mergeDriver) checkMergeParents(name, local string) (string, error) {
	for parent, dir := path.Dir(name), filepath.Dir(local); parent != "."; parent, dir = path.Dir(parent), filepath.Dir(dir) {
		if m.options.DryRun && m.added[parent] {
			continue
		}
		stat, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return parent, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat merge parent %s: %w", dir, err)
		}
		if !stat.IsDir() {
			return parent, nil
		}
	}
	return "", nil
}

func (m *mergeDriver) recordTreeConflict(ctx context.Context, name, local, reason, action string, kind svn.NodeKind, before, after diffNode) error {
	m.blocked[name] = reason
	if !m.options.DryRun {
		if err := m.persistTreeConflict(ctx, name, local, reason, action, before, after); err != nil {
			return err
		}
	}
	m.notify(notify.Notify{Action: notify.ActionTreeConflict, Path: local, Kind: kind})
	return nil
}

func (m *mergeDriver) persistTreeConflict(ctx context.Context, name, local, reason, action string, before, after diffNode) error {
	reason, err := m.movedReason(ctx, local, reason)
	if err != nil {
		return err
	}
	left, right := m.left.child(name, before.kind), m.right.child(name, after.kind)
	// merge.c:record_tree_conflict names the range merged to this path, not that of the drive.
	if m.single && m.paths != nil {
		if _, start, end := m.mergedRange(name, action != "deleted"); start.IsValid() {
			left.Revision, right.Revision = start, end
		}
	}
	// A blocked delete hides the following add of a replacement.
	if action == "deleted" {
		incoming, err := m.base.CheckPath(ctx, right.Path, m.right.Revision)
		if err != nil {
			return err
		}
		if incoming == svn.NodeFile || incoming == svn.NodeDir {
			action, right.Kind = "replaced", incoming
		}
	}
	return m.db.RecordMergeTreeConflict(ctx, local, reason, action, left, right)
}

// movedReason tells moves from plain local deletions and additions.
func (m *mergeDriver) movedReason(ctx context.Context, local, reason string) (string, error) {
	if reason != "deleted" && reason != "added" {
		return reason, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		info, err := m.db.InfoIncludingConflicts(ctx, local)
		switch {
		case errors.Is(err, svn.ErrWCPathNotFound):
			return reason, nil
		case err != nil:
			return "", err
		case reason == "deleted" && info.MovedTo != "":
			return conflictLocalMovedAway, nil
		case reason == "added" && info.MovedFrom != "":
			return "moved-here", nil
		case info.Schedule == wc.ScheduleNormal && !info.Copied || info.Path == m.db.RootPath():
			return reason, nil
		}
		parent := filepath.Dir(local)
		if parent == local {
			return reason, nil
		}
		local = parent
	}
}

func (m *mergeDriver) mergeAddNode(ctx context.Context, name, local string, info *wc.Info, stat os.FileInfo, before, after diffNode, replacing bool) error {
	if m.options.DryRun && (replacing || m.added[path.Dir(name)]) {
		info, stat = nil, nil
	}
	existingDir := stat != nil && stat.IsDir() && after.kind == svn.NodeDir
	if done, err := m.checkAddObstruction(ctx, name, local, info, stat, existingDir, before, after); err != nil || done {
		return err
	}
	if !m.options.DryRun {
		var err error
		after, err = m.installAddedNode(ctx, name, local, info, after, existingDir)
		if err != nil {
			return err
		}
	}
	if err := m.recordAddedSubtreeHistory(ctx, name, after); err != nil {
		return err
	}
	m.added[name] = true
	m.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: local, Kind: after.kind})
	return nil
}

func (m *mergeDriver) checkAddObstruction(ctx context.Context, name, local string, info *wc.Info, stat os.FileInfo, existingDir bool, before, after diffNode) (bool, error) {
	if info != nil && info.Schedule != wc.ScheduleDelete && info.Presence != wc.PresenceNotPresent {
		if stat == nil {
			return true, m.skip(name, '!')
		}
		reason := "obstructed"
		if info.Schedule == wc.ScheduleAdd || info.Schedule == wc.ScheduleReplace {
			reason = "added"
		}
		return true, m.recordTreeConflict(ctx, name, local, reason, "added", info.Kind, before, after)
	}
	if stat != nil && !existingDir {
		return true, m.skip(name, '~')
	}
	return false, nil
}

func (m *mergeDriver) installAddedNode(ctx context.Context, name, local string, info *wc.Info, after diffNode, existingDir bool) (diffNode, error) {
	source := m.right.child(name, after.kind)
	copyNode, entry, propsOut, err := m.prepareAddedCopy(ctx, local, source, after, existingDir)
	if err != nil {
		return after, err
	}
	if propsOut != nil {
		after.properties = propsOut
	}
	if err = writeAddedNodeOnDisk(local, after, existingDir); err != nil {
		return after, err
	}
	if copyNode && entry != nil {
		return after, m.db.AddMergeCopy(ctx, local, source, *entry, after.properties, after.content)
	}
	if err = m.db.Add(ctx, local, wc.AddOptions{Depth: svn.DepthEmpty, NoIgnore: true, Force: info != nil && info.Schedule == wc.ScheduleDelete}); err != nil {
		return after, err
	}
	if len(after.properties) > 0 {
		if _, err = m.applyMergedProperties(ctx, name, local, nil, after.properties); err != nil {
			return after, err
		}
	}
	return after, nil
}

func (m *mergeDriver) prepareAddedCopy(ctx context.Context, local string, source wc.ConflictVersion, after diffNode, existingDir bool) (bool, *svn.Dirent, svn.Props, error) {
	// Never commit unseen children by copying a shallow or obstructed tree.
	copyNode := m.sameRepository && (after.kind == svn.NodeFile || m.options.Depth == svn.DepthInfinity || m.options.Depth == svn.DepthUnknown)
	if copyNode && existingDir {
		children, err := os.ReadDir(local)
		if err != nil {
			return false, nil, nil, fmt.Errorf("read merge target directory %s: %w", local, err)
		}
		copyNode = len(children) == 0
	}
	if !copyNode {
		return false, nil, nil, nil
	}
	entry, err := m.base.Stat(ctx, source.Path, source.Revision)
	if err != nil {
		return false, nil, nil, err
	}
	if entry == nil || entry.Kind != source.Kind {
		return false, nil, nil, svn.ErrFSNotFound
	}
	if source.Kind != svn.NodeDir {
		return true, entry, nil, nil
	}
	_, _, p, err := m.base.GetDir(ctx, source.Path, source.Revision, 0)
	if err != nil {
		return false, nil, nil, err
	}
	return true, entry, regularProps(p), nil
}

const (
	mergeDirMode  os.FileMode = 0o755
	mergeFileMode os.FileMode = 0o644
)

func writeAddedNodeOnDisk(local string, after diffNode, existingDir bool) error {
	if after.kind == svn.NodeDir {
		if existingDir {
			return nil
		}
		if err := os.Mkdir(local, mergeDirMode); err != nil {
			return fmt.Errorf("create merged directory %s: %w", local, err)
		}
		return nil
	}
	f, err := os.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mergeFileMode) //nolint:gosec // working-copy merged file respects umask
	if err != nil {
		return fmt.Errorf("create merged file %s: %w", local, err)
	}
	_, err = f.Write(after.content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write merged file %s: %w", local, err)
	}
	return nil
}

func (m *mergeDriver) recordAddedSubtreeHistory(ctx context.Context, name string, after diffNode) error {
	parent := m.paths[path.Dir(name)]
	_, explicit := after.properties[props.Mergeinfo]
	recordAdded := explicit || parent != nil && (parent.nonInheritable || m.cousin != nil && m.options.Depth == svn.DepthFiles)
	trackExcluded := parent != nil && parent.excludedChild
	if !recordAdded && !trackExcluded || m.paths == nil || m.options.DryRun || (m.start >= m.end && m.cousin == nil) {
		return nil
	}
	// Added subtrees can only record revisions in which that path existed.
	historyStart := m.start
	if m.cousin != nil {
		historyStart = m.cousin.Ancestor
	}
	history, err := nameHistory(ctx, m.base, m.right.child(name, after.kind).Path, historyStart, m.end)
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
	return nil
}

func (m *mergeDriver) mergeExistingNode(ctx context.Context, name, local string, info *wc.Info, stat os.FileInfo, before, after diffNode) error {
	action := "edited"
	if after.kind == svn.NodeNone {
		action = "deleted"
	}
	if m.added[name] && before.kind == svn.NodeDir && after.kind == svn.NodeDir {
		if m.options.DryRun || info != nil && info.Copied && equalProps(info.WorkingProperties, after.properties) {
			return nil
		}
		_, err := m.applyMergedProperties(ctx, name, local, before.properties, after.properties)
		return err
	}
	if m.options.DryRun && m.added[name] {
		return nil
	}
	special, done, err := m.checkExistingNodeReady(ctx, name, local, action, info, stat, before, after)
	if err != nil || done {
		return err
	}
	if after.kind == svn.NodeNone {
		return m.mergeDeleteNode(ctx, name, local, info, special, before, after)
	}
	return m.mergeUpdateNode(ctx, name, local, info, special, before, after)
}

func (m *mergeDriver) checkExistingNodeReady(ctx context.Context, name, local, action string, info *wc.Info, stat os.FileInfo, before, after diffNode) (bool, bool, error) {
	if info != nil && (info.Presence == wc.PresenceExcluded || info.Presence == wc.PresenceServerExcluded) {
		return false, true, m.skip(name, '!')
	}
	if info == nil || info.Schedule == wc.ScheduleDelete || info.Presence == wc.PresenceNotPresent {
		return false, true, m.handleMissingOrDeletedNode(ctx, name, local, action, info, stat, before, after)
	}
	if stat == nil {
		return false, true, m.skip(name, '!')
	}
	special := stat.Mode()&os.ModeSymlink != 0 && len(info.WorkingProperties[props.Special]) != 0
	if stat.IsDir() != (info.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() && !special {
		return false, true, m.skip(name, '~')
	}
	if info.Kind != before.kind {
		reason := "obstructed"
		if info.Schedule == wc.ScheduleAdd || info.Schedule == wc.ScheduleReplace {
			reason = "added"
		}
		return false, true, m.recordTreeConflict(ctx, name, local, reason, action, info.Kind, before, after)
	}
	return special, false, nil
}

func (m *mergeDriver) handleMissingOrDeletedNode(ctx context.Context, name, local, action string, info *wc.Info, stat os.FileInfo, before, after diffNode) error {
	reason := "missing"
	switch {
	case info != nil && info.Schedule == wc.ScheduleDelete:
		reason = "deleted"
	case stat != nil:
		return m.skip(name, '~')
	case name != ".":
		parent, err := m.db.Info(ctx, filepath.Dir(local))
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return err
		}
		if parent != nil && (parent.Depth == svn.DepthEmpty || parent.Depth == svn.DepthFiles && before.kind == svn.NodeDir) {
			return m.skip(name, '!')
		}
	}
	return m.recordTreeConflict(ctx, name, local, reason, action, before.kind, before, after)
}

func mergeKeywordContext(info *wc.Info, local string) props.KeywordContext {
	return props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(local), Date: info.ChangedDate,
		Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	}
}

func contractMergeKeywords(mine []byte, info *wc.Info, kw props.KeywordContext, special bool) ([]byte, error) {
	spec := info.WorkingProperties[props.Keywords]
	if len(spec) == 0 || special {
		return mine, nil
	}
	var contracted bytes.Buffer
	err := props.Translate(bytes.NewReader(mine), &contracted, "", props.ParseKeywords(string(spec), kw), false, true)
	return contracted.Bytes(), err
}

func (m *mergeDriver) readMergeWorkingFile(name, local string, special bool) ([]byte, error) {
	if contents, ok := m.dryContents[name]; ok {
		return contents, nil
	}
	if special {
		target, err := os.Readlink(local)
		if err != nil {
			return nil, fmt.Errorf("read merge symlink %s: %w", local, err)
		}
		return props.EncodeSpecial(target), nil
	}
	data, err := os.ReadFile(local) //nolint:gosec // local is a validated working-copy path
	if err != nil {
		return nil, fmt.Errorf("read merge target %s: %w", local, err)
	}
	return data, nil
}

func (m *mergeDriver) mergeDeleteNode(ctx context.Context, name, local string, info *wc.Info, special bool, before, after diffNode) error {
	if name == "." && before.kind != svn.NodeFile {
		return svn.ErrClientNotReadyToMerge
	}
	if conflicted, err := m.checkDeleteModified(ctx, name, local, info, special, before); err != nil {
		return err
	} else if conflicted {
		return m.recordTreeConflict(ctx, name, local, "edited", "deleted", before.kind, before, after)
	}
	if !m.options.DryRun {
		// merge.c:merge_file_deleted compares with the left source, not BASE.
		// A matching file may be a local add from an earlier merge range.
		if err := m.db.Delete(ctx, local, wc.DeleteOptions{Force: m.options.Force || before.kind == svn.NodeFile}); err != nil {
			if errors.Is(err, svn.ErrClientModified) || errors.Is(err, svn.ErrUnversionedResource) || errors.Is(err, svn.ErrNodeUnexpectedKind) {
				return m.recordTreeConflict(ctx, name, local, "edited", "deleted", before.kind, before, after)
			}
			return err
		}
	}
	m.deleted[name] = true
	m.notify(notify.Notify{Action: notify.ActionUpdateDelete, Path: local, Kind: before.kind})
	return nil
}

func (m *mergeDriver) checkDeleteModified(ctx context.Context, name, local string, info *wc.Info, special bool, before diffNode) (bool, error) {
	if m.options.Force {
		return false, nil
	}
	if before.kind == svn.NodeDir {
		err := m.checkDirDelete(ctx, name, info.Path)
		if errors.Is(err, svn.ErrClientModified) {
			return true, nil
		}
		return false, err
	}
	if before.kind != svn.NodeFile {
		return false, nil
	}
	mine, err := m.readMergeWorkingFile(name, local, special)
	if err != nil {
		return false, err
	}
	mine, err = contractMergeKeywords(mine, info, mergeKeywordContext(info, local), special)
	if err != nil {
		return false, err
	}
	return !bytes.Equal(mine, before.content) || !sameDeleteProps(info.WorkingProperties, before.properties), nil
}

func (m *mergeDriver) mergeUpdateNode(ctx context.Context, name, local string, info *wc.Info, special bool, before, after diffNode) error {
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, Kind: before.kind}
	if before.kind == svn.NodeFile && !bytes.Equal(before.content, after.content) {
		state, err := m.mergeFileContents(ctx, name, local, info, special, before, after)
		if err != nil {
			return err
		}
		event.ContentState = state
	}
	if err := m.mergeUpdateProperties(ctx, name, local, info, before, after, &event); err != nil {
		return err
	}
	m.trackMergeinfo(name, before.properties, after.properties, event.PropertyState)
	if event.ContentState != 0 || event.PropertyState != 0 {
		m.notify(event)
	}
	return nil
}

func (m *mergeDriver) mergeUpdateProperties(ctx context.Context, name, local string, info *wc.Info, before, after diffNode, event *notify.Notify) error {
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
	if parent := m.paths[path.Dir(name)]; m.options.Depth != svn.DepthFiles && name != "." && parent != nil && parent.nonInheritable && event.PropertyState == 'U' && !bytes.Equal(before.properties[props.Mergeinfo], after.properties[props.Mergeinfo]) {
		event.PropertyState = 'G'
	}
	return nil
}

func (m *mergeDriver) mergeFileContents(ctx context.Context, name, local string, info *wc.Info, special bool, before, after diffNode) (byte, error) {
	working, err := m.readMergeWorkingFile(name, local, special)
	if err != nil {
		return 0, err
	}
	kw := mergeKeywordContext(info, local)
	mine, err := contractMergeKeywords(working, info, kw, special)
	if err != nil {
		return 0, err
	}
	style, changed, binary := mergeEOLStyle(info, before, after)
	modified, err := textModified(info, mine)
	if err != nil {
		return 0, err
	}
	mineStyle, leftStyle := "", ""
	if !special && !binary {
		mineStyle = style
	}
	// libsvn_wc/merge.c:maybe_update_target_eols. The left text has the old line ends.
	if changed {
		leftStyle = style
	}
	if err = errors.Join(internaldiff3.TranslateEOL(mineStyle, &mine), internaldiff3.TranslateEOL(leftStyle, &before.content)); err != nil {
		return 0, err
	}
	// libsvn_wc/merge.c:merge_file_trivial.
	if bytes.Equal(mine, after.content) || bytes.Equal(before.content, after.content) && bytes.Equal(mine, before.content) {
		return 0, nil
	}
	merged := internaldiff3.Result{Contents: after.content}
	if !bytes.Equal(mine, before.content) {
		if merged, err = m.runThreeWayMerge(ctx, local, binary, mine, before.content, after.content); err != nil {
			return 0, err
		}
	}
	// Like svn, compare with the working file, in which the keywords are expanded.
	if !merged.Conflicted && bytes.Equal(merged.Contents, working) {
		return 0, nil
	}
	state, err := m.resolveFileConflict(ctx, name, local, modified, mine, before, after, &merged)
	if err != nil {
		return 0, err
	}
	if special {
		style = ""
	}
	if err = internaldiff3.TranslateEOL(style, &merged.Contents); err != nil {
		return 0, err
	}
	merged.Contents, err = expandMergedKeywords(merged.Contents, info, before, after, kw, special)
	if err != nil {
		return 0, err
	}
	if err = m.writeMergedContent(name, local, working, merged, special); err != nil {
		return 0, err
	}
	return state, nil
}

// textModified compares the text without expanded keywords, in the line ends of the
// working properties, with the pristine text.
func textModified(info *wc.Info, mine []byte) (bool, error) {
	if info.Schedule == wc.ScheduleAdd && !info.Copied {
		return true, nil
	}
	if info.Checksum == nil {
		return false, nil
	}
	if eolStyle := string(info.WorkingProperties[props.EOLStyle]); eolStyle != "" {
		mine = bytes.Clone(mine)
		if err := internaldiff3.TranslateEOL(eolStyle, &mine); err != nil {
			return false, err
		}
	}
	return !info.Checksum.Equal(svn.Sum(info.Checksum.Kind, mine)), nil
}

// libsvn_wc/merge.c:detranslate_wc_file. A style or MIME type set or deleted
// by the merge overrides that of the working file.
func mergeEOLStyle(info *wc.Info, before, after diffNode) (string, bool, bool) {
	incoming := func(name string) (string, bool) {
		afterVal, afterOK := after.properties[name]
		beforeVal, beforeOK := before.properties[name]
		if afterOK != beforeOK || !bytes.Equal(afterVal, beforeVal) {
			return string(afterVal), true
		}
		return "", false
	}
	mime := string(info.WorkingProperties[props.MIMEType])
	if incMime, changed := incoming(props.MIMEType); changed {
		mime = incMime
	}
	binary := props.IsBinaryMIMEType(mime)
	if style, changed := incoming(props.EOLStyle); changed {
		return style, style != "", binary
	}
	return string(info.WorkingProperties[props.EOLStyle]), false, binary
}

func (m *mergeDriver) runThreeWayMerge(ctx context.Context, local string, binary bool, mine, left, right []byte) (internaldiff3.Result, error) {
	if binary && !bytes.Equal(mine, left) {
		if mergeFavor(m.options.Accept) != internaldiff3.Markers && !bytes.Equal(mine, right) {
			if m.wholeFile == nil {
				m.wholeFile = map[string]bool{}
			}
			m.wholeFile[local] = true
		}
		return internaldiff3.Result{Contents: mine, Conflicted: !bytes.Equal(mine, right)}, nil
	}
	ext := m.db.ConflictExtension(local)
	favor := mergeFavor(m.options.Accept)
	mineLabel := ".working" + ext
	leftLabel := ".merge-left.r" + revisionString(m.start) + ext
	rightLabel := ".merge-right.r" + revisionString(m.end) + ext
	external := m.options.ExternalDiff3 != "" && !binary && !bytes.Equal(mine, left)
	var merged internaldiff3.Result
	if external {
		var err error
		merged, err = internaldiff3.External(ctx, m.options.ExternalDiff3, mine, left, right, mineLabel, leftLabel, rightLabel)
		if err != nil {
			return merged, err
		}
	}
	if !external || merged.Conflicted && favor != internaldiff3.Markers {
		var mergeErr error
		opts := diff.Options{IgnoreAllSpace: m.options.IgnoreAllSpace, IgnoreEOL: m.options.IgnoreEOL, IgnoreSpaceChange: m.options.IgnoreSpaceChange}
		merged, mergeErr = internaldiff3.MergeWithFavorContext(ctx, left, mine, right, mineLabel, leftLabel, rightLabel, opts, favor)
		if mergeErr != nil {
			return merged, fmt.Errorf("merge file contents: %w", mergeErr)
		}
	}
	return merged, nil
}

func mergeFavor(accept wc.ConflictChoice) internaldiff3.Favor {
	switch accept { //nolint:exhaustive // other choices select a whole file or postpone
	case wc.ConflictMineConflict:
		return internaldiff3.Mine
	case wc.ConflictTheirsConflict:
		return internaldiff3.Theirs
	default:
		return internaldiff3.Markers
	}
}

func (m *mergeDriver) resolveFileConflict(ctx context.Context, name, local string, modified bool, mine []byte, before, after diffNode, merged *internaldiff3.Result) (byte, error) {
	state := byte('U')
	if modified {
		state = 'G'
	}
	if !merged.Conflicted {
		return state, nil
	}
	accept := m.options.Accept
	if m.wholeFile[local] {
		accept = wc.ConflictPostpone
	}
	switch accept { //nolint:exhaustive // hunk-level favor choices are handled in runThreeWayMerge
	case wc.ConflictWorking:
		// Like svn, keep the merged file with its conflict markers.
	case wc.ConflictMine:
		merged.Contents = mine
	case wc.ConflictBase:
		merged.Contents = before.content
	case wc.ConflictTheirs:
		merged.Contents = after.content
	case wc.ConflictPostpone:
		if !m.options.DryRun {
			if err := m.db.RecordTextConflictWithSources(ctx, local, before.content, mine, after.content, m.left.child(name, before.kind), m.right.child(name, after.kind)); err != nil {
				return 0, err
			}
		}
	}
	return 'C', nil
}

func expandMergedKeywords(contents []byte, info *wc.Info, before, after diffNode, kw props.KeywordContext, special bool) ([]byte, error) {
	spec := info.WorkingProperties[props.Keywords]
	if bytes.Equal(spec, before.properties[props.Keywords]) {
		spec = after.properties[props.Keywords]
	}
	if len(spec) == 0 || special {
		return contents, nil
	}
	var expanded bytes.Buffer
	if err := props.Translate(bytes.NewReader(contents), &expanded, "", props.ParseKeywords(string(spec), kw), true, true); err != nil {
		return nil, err
	}
	return expanded.Bytes(), nil
}

func (m *mergeDriver) writeMergedContent(name, local string, working []byte, merged internaldiff3.Result, special bool) error {
	if m.options.DryRun {
		if m.dryContents == nil {
			m.dryContents = make(map[string][]byte)
		}
		m.dryContents[name] = merged.Contents
		return nil
	}
	if bytes.Equal(working, merged.Contents) {
		return nil
	}
	if special {
		return m.replaceMergedSymlink(local, merged)
	}
	if err := os.WriteFile(local, merged.Contents, mergeFileMode); err != nil {
		return fmt.Errorf("write merged file %s: %w", local, err)
	}
	return nil
}

func (m *mergeDriver) replaceMergedSymlink(local string, merged internaldiff3.Result) error {
	if merged.Conflicted && m.options.Accept != wc.ConflictTheirs && m.options.Accept != wc.ConflictBase {
		return nil
	}
	target, err := props.DecodeSpecial(merged.Contents)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Join(m.db.RootPath(), ".svn", "tmp"), "link-")
	if err != nil {
		return fmt.Errorf("create merge symlink temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("create merge symlink: %w", err)
	}
	if err := os.Rename(link, local); err != nil {
		return fmt.Errorf("replace merge symlink %s: %w", local, err)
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
		return m.checkDirDeleteEntry(ctx, name, local, s, expected)
	})
	if err == nil && len(expected) != 0 {
		return svn.ErrClientModified
	}
	return err
}

func (m *mergeDriver) checkDirDeleteEntry(ctx context.Context, name, local string, s *wc.Status, expected map[string]svn.NodeKind) error {
	rel, err := filepath.Rel(local, s.Path)
	if err != nil {
		return fmt.Errorf("relative delete path %s: %w", s.Path, err)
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
	left, err := m.compareDeletedEntry(ctx, path.Join(m.left.Path, name, rel), rel, s, expected)
	if err != nil {
		return err
	}
	if !sameDeleteProps(info.WorkingProperties, regularProps(left)) {
		return svn.ErrClientModified
	}
	return nil
}

func (m *mergeDriver) compareDeletedEntry(ctx context.Context, src, rel string, s *wc.Status, expected map[string]svn.NodeKind) (svn.Props, error) {
	switch s.Kind { //nolint:exhaustive // only files and directories are expected
	case svn.NodeDir:
		entries, _, p, err := m.base.GetDir(ctx, src, m.start, svn.DirentKind)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			expected[path.Join(rel, entry.Path)] = entry.Kind
		}
		return p, nil
	case svn.NodeFile:
		var buf bytes.Buffer
		_, p, err := m.base.GetFile(ctx, src, m.start, &buf, true)
		if err != nil {
			return nil, err
		}
		mine, err := os.ReadFile(s.Path)
		if err != nil {
			return nil, fmt.Errorf("read deleted file %s: %w", s.Path, err)
		}
		if !bytes.Equal(mine, buf.Bytes()) {
			return nil, svn.ErrClientModified
		}
		return p, nil
	default:
		return nil, svn.ErrClientModified
	}
}

func (m *mergeDriver) applyMergedProperties(ctx context.Context, rel, targetPath string, before, after svn.Props) (byte, error) {
	info, err := m.db.Info(ctx, targetPath)
	if err != nil {
		return 0, err
	}
	names := make(map[string]bool, len(before)+len(after))
	for name := range before {
		names[name] = true
	}
	for name := range after {
		names[name] = true
	}
	var conflicted []string
	state := byte('U')
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if m.options.RecordOnly && name != props.Mergeinfo {
			continue
		}
		if err := m.applyOneMergedProperty(ctx, targetPath, name, info, before, after, &state, &conflicted); err != nil {
			return 0, err
		}
	}
	if len(conflicted) != 0 {
		if m.options.DryRun {
			return 'C', nil
		}
		return 'C', m.db.RecordPropertyConflictWithSources(ctx, targetPath, conflicted, before, info.WorkingProperties, after, m.left.child(rel, info.Kind), m.right.child(rel, info.Kind))
	}
	return state, nil
}

func (m *mergeDriver) applyOneMergedProperty(ctx context.Context, targetPath, name string, info *wc.Info, before, after svn.Props, state *byte, conflicted *[]string) error {
	_, was := before[name]
	value, now := after[name]
	if was == now && bytes.Equal(before[name], value) {
		return nil
	}
	value, propState, unresolved := resolveMergedPropertyValue(name, info, before, after, m.options)
	if propState == 'C' || (*state != 'C' && propState == 'G') {
		*state = propState
	}
	if unresolved {
		*conflicted = append(*conflicted, name)
		return nil
	}
	if m.options.DryRun {
		return nil
	}
	// The combination was valid in the source; svn does not check it either.
	return m.db.SetProperty(ctx, targetPath, name, value, true)
}

func resolveMergedPropertyValue(name string, info *wc.Info, before, after svn.Props, options MergeOptions) ([]byte, byte, bool) {
	_, was := before[name]
	value, now := after[name]
	mine, present := info.WorkingProperties[name]
	modified := was != present || !bytes.Equal(mine, before[name])
	_, base := info.BaseProperties[name]
	// libsvn_wc/props.c:1060: without a local property, take only additions.
	if name == props.Mergeinfo && was && now && !base && !present {
		if added, ok := mergeinfo.CombineForked(before[name], nil, value); ok {
			value, modified = added, false
		}
	}
	state := byte('U')
	if modified || !now && !base {
		state = 'G'
	}
	conflict := isPropertyConflict(name, was, now, base, present, modified, mine, value, before[name], info.BaseProperties[name])
	if conflict && name == props.Mergeinfo && present && (now || options.RecordOnly) {
		if combined, ok := mergeinfo.CombineForked(before[name], mine, value); ok {
			return combined, state, false
		}
	}
	if !conflict {
		return value, state, false
	}
	switch options.Accept { //nolint:exhaustive // ConflictPostpone falls through to default
	case wc.ConflictBase:
		return before[name], 'C', false
	case wc.ConflictMine, wc.ConflictMineConflict, wc.ConflictWorking:
		return mine, 'C', false
	case wc.ConflictTheirs, wc.ConflictTheirsConflict:
		return after[name], 'C', false
	default:
		return nil, 'C', true
	}
}

func isPropertyConflict(name string, was, now, base, present, modified bool, mine, value, oldVal, baseVal []byte) bool {
	if modified && (now != present || !bytes.Equal(mine, value)) {
		return true
	}
	if was && !now && base && !present && !bytes.Equal(oldVal, baseVal) {
		return true
	}
	return base && !present && !was && now && name != props.Mergeinfo
}

func mergeLocalPath(root, name string) string {
	if name == "." {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(name))
}
