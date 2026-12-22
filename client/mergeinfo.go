package client

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// MergeSummary describes the common history and direction of an automatic merge.
type MergeSummary struct {
	SourcePath, TargetPath                         string
	SourceRevision, TargetRevision, Ancestor, Base svn.Revnum
	Reintegrate                                    bool
}

// MergeSummary determines the merge base without changing the working copy.
func (client *Client) MergeSummary(ctx context.Context, source, target string) (MergeSummary, error) {
	plan, err := client.findAutomaticMerge(ctx, source, target)
	return plan.MergeSummary, err
}

type automaticMerge struct {
	MergeSummary
	sourceHistory, targetHistory mergeinfo.Mergeinfo
	sourceURL, targetURL         string
	targetBase                   svn.Revnum
	targetGap, localAdd          bool
	missing                      svn.Revnum
	missingPath                  string
}

func (client *Client) findAutomaticMerge(ctx context.Context, source, target string) (automaticMerge, error) {
	var s automaticMerge
	resolve := func(value string) (*resolvedTarget, error) {
		_, peg, err := SplitPegTarget(value)
		if err != nil {
			return nil, err
		}
		return client.resolveTarget(ctx, value, InfoOptions{Revision: peg})
	}
	a, err := resolve(source)
	if err != nil {
		return s, err
	}
	defer a.close()
	b, err := resolve(target)
	if err != nil {
		return s, err
	}
	defer b.close()
	if b.workingInfo != nil && b.workingInfo.Schedule == wc.ScheduleAdd && !b.workingInfo.Copied {
		s.localAdd = true
		return s, svn.ErrClientUnrelatedResources
	}
	if a.repositoryRoot != b.repositoryRoot {
		return s, svn.ErrClientUnrelatedResources
	}
	sourceHistory, err := branchHistory(ctx, a, 0)
	if err != nil {
		return s, err
	}
	s.targetHistory, err = branchHistory(ctx, b, 0)
	if err != nil {
		return s, err
	}
	s.sourceHistory = sourceHistory
	s.Ancestor = commonRevision(sourceHistory, s.targetHistory)
	if !s.Ancestor.IsValid() {
		return s, svn.ErrClientUnrelatedResources
	}
	s.sourceURL, s.targetURL = a.url, b.url
	s.SourcePath, _ = svnpath.URISkipAncestor(a.repositoryRoot, a.url)
	s.TargetPath, _ = svnpath.URISkipAncestor(b.repositoryRoot, b.url)
	s.SourceRevision, s.TargetRevision = a.revision, b.revision
	s.Base, _, err = lastMergedLocation(ctx, a, b, sourceHistory, s.Ancestor, nil)
	if err != nil {
		return s, err
	}
	s.targetBase, s.targetGap, err = lastMergedLocation(ctx, b, a, s.targetHistory, s.Ancestor, &s)
	if s.targetBase > s.Base {
		s.Base = s.targetBase
		s.Reintegrate = true
	}
	return s, err
}

// merge.c:12414-12657. Only operative revisions count; a cherry-pick
// beyond a hole cannot advance the base past that hole.
func lastMergedLocation(ctx context.Context, source, target *resolvedTarget, history mergeinfo.Mergeinfo, yca svn.Revnum, plan *automaticMerge) (svn.Revnum, bool, error) {
	if source.revision <= yca {
		return yca, false, nil
	}
	catalog, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, true)
	if err != nil {
		return 0, false, errctx.Wrap("read target mergeinfo", err)
	}
	current, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return 0, false, svn.ErrRAIllegalURL
	}
	merged, subtrees := mergedHistory(catalog, history, current)
	if len(merged) == 0 && !subtrees {
		return yca, false, nil
	}
	sourcePath := "/" + current
	scan := mergeHistoryScan{
		source: sourcePath, merged: merged, history: history[sourcePath],
		catalog: catalog, subtrees: subtrees, plan: plan,
		youngestMerged: yca, oldestUnmerged: svn.InvalidRevnum, unsynced: svn.InvalidRevnum,
	}
	opts := ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: yca + 1, DiscoverChangedPaths: subtrees}
	if err := source.session.Log(ctx, opts, scan.visit); err != nil {
		return 0, false, errctx.Wrap("read source merge history", err)
	}
	if scan.oldestUnmerged.IsValid() && scan.oldestUnmerged < scan.youngestMerged {
		gap := scan.unsynced.IsValid() && scan.unsynced < scan.youngestMerged
		if plan != nil && gap {
			plan.missing, plan.missingPath = scan.unsynced, ""
		}
		return baseBeforeGap(history, yca, scan.oldestUnmerged), gap, nil
	}
	return scan.youngestMerged, plan != nil && plan.missing > 0, nil
}

type mergeHistoryScan struct {
	source                                   string
	merged, history                          mergeinfo.Rangelist
	catalog                                  mergeinfo.Catalog
	subtrees                                 bool
	plan                                     *automaticMerge
	youngestMerged, oldestUnmerged, unsynced svn.Revnum
}

func (s *mergeHistoryScan) visit(entry *svn.LogEntry) error {
	rev := entry.Revision
	if containsRevision(s.merged, rev) {
		s.youngestMerged = max(s.youngestMerged, rev)
		if s.plan != nil && s.subtrees {
			s.plan.checkSubtreeGaps(s.catalog, s.source, entry)
		}
		return nil
	}
	// A gap at the root may have been synchronized by subtree merges.
	if s.subtrees && subtreeRevisionMerged(s.catalog, s.source, entry) {
		s.youngestMerged = max(s.youngestMerged, rev)
		return nil
	}
	// The readiness check concerns missing changes on the current target path.
	if (!s.unsynced.IsValid() || s.unsynced > rev) && containsRevision(s.history, rev) {
		s.unsynced = rev
	}
	if !s.oldestUnmerged.IsValid() || s.oldestUnmerged > rev {
		s.oldestUnmerged = rev
	}
	return nil
}

func mergedHistory(catalog mergeinfo.Catalog, history mergeinfo.Mergeinfo, current string) (mergeinfo.Rangelist, bool) {
	var merged mergeinfo.Rangelist
	for name, info := range catalog {
		if strings.Trim(name, "/") != "" {
			continue
		}
		for key, ranges := range history {
			merged = append(merged, mergeinfo.IntersectRangelists(mergeinfo.Inheritable(info[key]), ranges, false)...)
		}
	}
	for name, info := range catalog {
		if name != "" && len(info[path.Join("/", current, name)]) > 0 {
			return merged, true
		}
	}
	return merged, false
}

func containsRevision(ranges mergeinfo.Rangelist, rev svn.Revnum) bool {
	return slices.ContainsFunc(ranges, func(r mergeinfo.Range) bool { return r.Start < rev && rev <= r.End })
}

func baseBeforeGap(history mergeinfo.Mergeinfo, base, oldest svn.Revnum) svn.Revnum {
	for _, ranges := range history {
		for _, span := range ranges {
			if span.Start < oldest-1 {
				base = max(base, min(oldest-1, span.End))
			}
		}
	}
	return base
}

// Explicit subtree mergeinfo overrides coverage inherited from the root.
func (plan *automaticMerge) checkSubtreeGaps(catalog mergeinfo.Catalog, source string, entry *svn.LogEntry) {
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(source, change.Path)
		if !ok {
			continue
		}
		if p, covered := subtreeCoverage(catalog, source, rel, entry.Revision); p != "" && !covered {
			plan.missing, plan.missingPath = entry.Revision, p
		}
	}
}

func subtreeRevisionMerged(catalog mergeinfo.Catalog, source string, entry *svn.LogEntry) bool {
	found := false
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(source, change.Path)
		if !ok {
			continue
		}
		if _, covered := subtreeCoverage(catalog, source, rel, entry.Revision); !covered {
			return false
		}
		found = true
	}
	return found
}

// Only the nearest explicit entry applies, even when it omits the source.
func subtreeCoverage(catalog mergeinfo.Catalog, source, rel string, rev svn.Revnum) (string, bool) {
	for p := path.Clean(rel); p != "."; p = path.Dir(p) {
		info, ok := catalog[p]
		if !ok {
			continue
		}
		ranges := info[path.Join(source, p)]
		if len(ranges) == 0 {
			break
		}
		return p, slices.ContainsFunc(ranges, func(r mergeinfo.Range) bool {
			return r.Start < rev && rev <= r.End && (p == rel || r.Inheritable)
		})
	}
	return "", false
}

// WCMergeinfo identifies the working-copy property supplying a target's mergeinfo.
type WCMergeinfo struct {
	Mergeinfo mergeinfo.Mergeinfo
	Path      string
	Inherited bool
}

// WorkingCopyMergeinfo reads explicit or inherited mergeinfo for targetPath.
func (client *Client) WorkingCopyMergeinfo(ctx context.Context, targetPath string, inheritance mergeinfo.Inheritance) (*WCMergeinfo, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, errctx.Wrap("open working copy for mergeinfo", err)
	}
	defer func() { _ = database.Close() }()
	root := database.RootPath()
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, errctx.Wrap("resolve mergeinfo target", err)
	}
	var child *wc.Info
	base := svn.InvalidRevnum
	for current, done := target, false; !done; current = filepath.Dir(current) {
		done = current == root || inheritance == mergeinfo.InheritanceExplicit
		info, infoErr := database.Info(ctx, current)
		if infoErr != nil {
			continue
		}
		if !canInheritMergeinfo(info, child, base) {
			break
		}
		if current == target && info.OperationDepth == 0 {
			base = info.Revision
		}
		child = info
		if value, ok := info.WorkingProperties[props.Mergeinfo]; ok && (current != target || inheritance != mergeinfo.InheritanceNearestAncestor) {
			return parseWorkingCopyMergeinfo(value, current, target, inheritance)
		}
	}
	return &WCMergeinfo{Mergeinfo: make(mergeinfo.Mergeinfo), Path: target}, nil
}

// mergeinfo.c:get_wc_mergeinfo: don't inherit across a revision gap or switch.
func canInheritMergeinfo(parent, child *wc.Info, base svn.Revnum) bool {
	if base.IsValid() && (base < parent.ChangedRevision || base > parent.Revision) {
		return false
	}
	return child == nil || child.OperationDepth != 0 || child.RepositoryPath == path.Join(parent.RepositoryPath, filepath.Base(child.Path))
}

func parseWorkingCopyMergeinfo(value []byte, current, target string, inheritance mergeinfo.Inheritance) (*WCMergeinfo, error) {
	parsed, err := mergeinfo.Parse(string(value))
	if err != nil {
		return nil, errctx.Wrap("parse working copy mergeinfo", err)
	}
	inherited := current != target
	if inherited {
		relative, err := filepath.Rel(current, target)
		if err != nil {
			return nil, errctx.Wrap("locate mergeinfo ancestor", err)
		}
		parsed = adjustInheritedMergeinfo(parsed, filepath.ToSlash(relative), inheritance == mergeinfo.InheritanceInherited)
	}
	return &WCMergeinfo{Mergeinfo: parsed, Path: current, Inherited: inherited}, nil
}

func adjustInheritedMergeinfo(info mergeinfo.Mergeinfo, suffix string, inheritableOnly bool) mergeinfo.Mergeinfo {
	result := make(mergeinfo.Mergeinfo)
	for source, ranges := range info {
		if inheritableOnly {
			ranges = mergeinfo.Inheritable(ranges)
		}
		if len(ranges) != 0 {
			result[path.Join(source, suffix)] = append(mergeinfo.Rangelist(nil), ranges...)
		}
	}
	return result
}

// SetWorkingCopyMergeinfo writes mergeinfo, optionally eliding values inherited from the parent.
func (client *Client) SetWorkingCopyMergeinfo(ctx context.Context, targetPath string, value mergeinfo.Mergeinfo, elide bool) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true})
	if err != nil {
		return errctx.Wrap("open working copy to set mergeinfo", err)
	}
	defer func() { _ = database.Close() }()
	var ancestor *WCMergeinfo
	if elide {
		ancestor, err = client.WorkingCopyMergeinfo(ctx, targetPath, mergeinfo.InheritanceNearestAncestor)
		if err != nil {
			return err
		}
	}
	text := mergeinfo.String(value)
	if ancestor != nil && ancestor.Inherited && mergeinfo.String(mergeinfo.InheritableMergeinfo(ancestor.Mergeinfo)) == text {
		text = ""
	}
	var data []byte
	if text != "" {
		data = []byte(text)
	}
	return errctx.Wrap("set working copy mergeinfo", database.SetProperty(ctx, targetPath, props.Mergeinfo, data, false))
}
