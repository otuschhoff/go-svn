package client

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// MergeSummary describes the revisions that an automatic merge would use.
type MergeSummary struct {
	SourcePath, TargetPath, AncestorPath           string
	SourceRevision, TargetRevision, Ancestor, Base svn.Revnum
	Reintegrate                                    bool
}

// MergeSummary returns the revisions that an automatic merge of source into target would use.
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
	for name, ranges := range sourceHistory {
		if rangesCover(ranges, s.Ancestor, true) {
			s.AncestorPath = strings.TrimPrefix(name, "/")
		}
	}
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
		return 0, false, err
	}
	current, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return 0, false, svn.ErrRAIllegalURL
	}
	s := &mergeScan{catalog: catalog, history: history, current: current, plan: plan, youngest: yca, oldest: svn.InvalidRevnum, unsynced: svn.InvalidRevnum}
	s.findMerged()
	if len(s.merged) == 0 && !s.subtrees {
		return yca, false, nil
	}
	err = source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: yca + 1, DiscoverChangedPaths: s.subtrees}, func(entry *svn.LogEntry) error {
		s.add(entry)
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	if !s.oldest.IsValid() || s.oldest >= s.youngest {
		return s.youngest, plan != nil && plan.missing > 0, nil
	}
	gap := s.unsynced.IsValid() && s.unsynced < s.youngest
	if plan != nil && gap {
		plan.missing, plan.missingPath = s.unsynced, ""
	}
	return s.baseBeforeGap(yca), gap, nil
}

// mergeScan classifies the operative source revisions as merged or not.
type mergeScan struct {
	catalog  mergeinfo.Catalog   // of the target
	history  mergeinfo.Mergeinfo // of the source
	current  string              // the repository path of the source
	merged   mergeinfo.Rangelist // source history that the target root contains
	subtrees bool                // the target has subtree mergeinfo for the source
	plan     *automaticMerge     // receives the missing revision, if set

	youngest, oldest, unsynced svn.Revnum // youngest merged, oldest unmerged, oldest unmerged on the current path
}

func (s *mergeScan) findMerged() {
	for name, info := range s.catalog {
		if name != "" && len(info[path.Join("/", s.current, name)]) > 0 {
			s.subtrees = true
		}
		if strings.Trim(name, "/") != "" {
			continue
		}
		for key, ranges := range s.history {
			s.merged = append(s.merged, mergeinfo.IntersectRangelists(mergeinfo.Inheritable(info[key]), ranges, false)...)
		}
	}
}

func rangeContains(r mergeinfo.Range, rev svn.Revnum) bool { return r.Start < rev && rev <= r.End }

func (s *mergeScan) add(entry *svn.LogEntry) {
	rev := entry.Revision
	if slices.ContainsFunc(s.merged, func(r mergeinfo.Range) bool { return rangeContains(r, rev) }) {
		s.youngest = max(s.youngest, rev)
		if s.plan != nil && s.subtrees {
			s.findMissing(entry)
		}
		return
	}
	// A gap at the root may have been synchronized by subtree merges.
	if s.subtrees && subtreeRevisionMerged(s.catalog, "/"+s.current, entry) {
		s.youngest = max(s.youngest, rev)
		return
	}
	// The readiness check concerns missing changes on the current target path.
	for _, span := range s.history["/"+s.current] {
		if rangeContains(span, rev) && (!s.unsynced.IsValid() || s.unsynced > rev) {
			s.unsynced = rev
		}
	}
	if !s.oldest.IsValid() || s.oldest > rev {
		s.oldest = rev
	}
}

// findMissing applies explicit subtree mergeinfo, which overrides coverage inherited from the root.
func (s *mergeScan) findMissing(entry *svn.LogEntry) {
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor("/"+s.current, change.Path)
		if !ok {
			continue
		}
		p, info := nearestMergeinfo(s.catalog, rel)
		ranges := info[path.Join("/", s.current, p)]
		if len(ranges) > 0 && !rangesCover(ranges, entry.Revision, p == rel) {
			s.plan.missing, s.plan.missingPath = entry.Revision, p
		}
	}
}

// baseBeforeGap returns the last source revision before the oldest unmerged one.
func (s *mergeScan) baseBeforeGap(yca svn.Revnum) svn.Revnum {
	base := yca
	for _, ranges := range s.history {
		for _, span := range ranges {
			if span.Start < s.oldest-1 {
				base = max(base, min(s.oldest-1, span.End))
			}
		}
	}
	return base
}

// nearestMergeinfo returns the mergeinfo of rel or its nearest ancestor below the root, if any.
func nearestMergeinfo(catalog mergeinfo.Catalog, rel string) (string, mergeinfo.Mergeinfo) {
	for p := path.Clean(rel); p != "."; p = path.Dir(p) {
		if info, ok := catalog[p]; ok {
			return p, info
		}
	}
	return "", nil
}

// rangesCover reports whether ranges contain rev. Only inheritable ranges count for a descendant.
func rangesCover(ranges mergeinfo.Rangelist, rev svn.Revnum, own bool) bool {
	return slices.ContainsFunc(ranges, func(r mergeinfo.Range) bool { return (own || r.Inheritable) && rangeContains(r, rev) })
}

func subtreeRevisionMerged(catalog mergeinfo.Catalog, source string, entry *svn.LogEntry) bool {
	found := false
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(source, change.Path)
		if !ok {
			continue
		}
		p, info := nearestMergeinfo(catalog, rel)
		if !rangesCover(info[path.Join(source, p)], entry.Revision, p == rel) {
			return false
		}
		found = true
	}
	return found
}

// WCMergeinfo is the mergeinfo of a working copy path and the path that supplies it.
type WCMergeinfo struct {
	Mergeinfo mergeinfo.Mergeinfo
	Path      string
	Inherited bool
}

// WorkingCopyMergeinfo returns the explicit or inherited mergeinfo of a working copy path.
func (client *Client) WorkingCopyMergeinfo(ctx context.Context, targetPath string, inheritance mergeinfo.Inheritance) (*WCMergeinfo, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = database.Close() }()
	root := database.RootPath()
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, fmt.Errorf("resolve mergeinfo target: %w", err)
	}
	none := &WCMergeinfo{Mergeinfo: make(mergeinfo.Mergeinfo), Path: target}
	search := mergeinfoSearch{target: target, inheritance: inheritance, base: svn.InvalidRevnum}
	for current := target; ; current = filepath.Dir(current) {
		info, infoErr := database.Info(ctx, current)
		if infoErr == nil {
			found, done, err := search.visit(info, current)
			if found != nil || err != nil {
				return found, err
			}
			if done {
				return none, nil
			}
		}
		if inheritance == mergeinfo.InheritanceExplicit || current == root {
			return none, nil
		}
	}
}

// mergeinfoSearch looks for mergeinfo from a target up to the working copy root.
type mergeinfoSearch struct {
	target      string
	inheritance mergeinfo.Inheritance
	base        svn.Revnum // of the target
	child       *wc.Info   // the node visited before
}

// visit returns the mergeinfo that the node supplies, if any. It reports true if the search must stop.
func (s *mergeinfoSearch) visit(info *wc.Info, current string) (*WCMergeinfo, bool, error) {
	if current == s.target {
		s.base = baseRevision(info)
	} else if s.child != nil && inheritanceEnds(info, s.child, s.base) {
		return nil, true, nil
	}
	s.child = info
	value, ok := info.WorkingProperties[props.Mergeinfo]
	if !ok || current == s.target && s.inheritance == mergeinfo.InheritanceNearestAncestor {
		return nil, false, nil
	}
	found, err := parseWorkingMergeinfo(value, current, s.target, s.inheritance)
	return found, false, err
}

func baseRevision(info *wc.Info) svn.Revnum {
	if info.OperationDepth == 0 {
		return info.Revision
	}
	return svn.InvalidRevnum
}

// inheritanceEnds reports whether child cannot inherit mergeinfo from its parent info.
func inheritanceEnds(info, child *wc.Info, base svn.Revnum) bool {
	// mergeinfo.c:get_wc_mergeinfo: don't inherit across a revision gap.
	if base.IsValid() && (base < info.ChangedRevision || base > info.Revision) {
		return true
	}
	// A switched subtree has a different repository parent.
	return child.OperationDepth == 0 && child.RepositoryPath != path.Join(info.RepositoryPath, filepath.Base(child.Path))
}

func parseWorkingMergeinfo(value []byte, current, target string, inheritance mergeinfo.Inheritance) (*WCMergeinfo, error) {
	parsed, err := mergeinfo.Parse(string(value))
	if err != nil {
		return nil, err
	}
	if current == target {
		return &WCMergeinfo{Mergeinfo: parsed, Path: current}, nil
	}
	relative, err := filepath.Rel(current, target)
	if err != nil {
		return nil, fmt.Errorf("make mergeinfo path relative: %w", err)
	}
	parsed = adjustInheritedMergeinfo(parsed, filepath.ToSlash(relative), inheritance == mergeinfo.InheritanceInherited)
	return &WCMergeinfo{Mergeinfo: parsed, Path: current, Inherited: true}, nil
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

// SetWorkingCopyMergeinfo sets the mergeinfo of targetPath. With elide it drops redundant values.
func (client *Client) SetWorkingCopyMergeinfo(ctx context.Context, targetPath string, value mergeinfo.Mergeinfo, elide bool) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	if elide {
		ancestor, err := client.WorkingCopyMergeinfo(ctx, targetPath, mergeinfo.InheritanceNearestAncestor)
		if err != nil {
			return err
		}
		if ancestor.Inherited && mergeinfo.String(mergeinfo.InheritableMergeinfo(ancestor.Mergeinfo)) == mergeinfo.String(value) {
			return database.SetProperty(ctx, targetPath, props.Mergeinfo, nil, false)
		}
	}
	text := mergeinfo.String(value)
	if text == "" {
		return database.SetProperty(ctx, targetPath, props.Mergeinfo, nil, false)
	}
	return database.SetProperty(ctx, targetPath, props.Mergeinfo, []byte(text), false)
}
