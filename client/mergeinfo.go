package client

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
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
	removedPath                  string // left source of two URLs, and its ranges since the common ancestor
	removed                      mergeinfo.Rangelist
	localAdd                     bool
	missing                      map[string][]svn.Revnum // target revisions that the source lacks, by subtree, youngest first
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
	for _, name := range slices.Sorted(maps.Keys(sourceHistory)) {
		if rangesCover(sourceHistory[name], s.Ancestor, true) {
			s.AncestorPath = strings.TrimPrefix(name, "/")
			break
		}
	}
	s.SourcePath, _ = svnpath.URISkipAncestor(a.repositoryRoot, a.url)
	s.TargetPath, _ = svnpath.URISkipAncestor(b.repositoryRoot, b.url)
	s.SourceRevision, s.TargetRevision = a.revision, b.revision
	s.Base, err = lastMergedLocation(ctx, a, b, sourceHistory, s.Ancestor, nil)
	if err != nil {
		return s, err
	}
	s.missing = make(map[string][]svn.Revnum)
	s.targetBase, err = lastMergedLocation(ctx, b, a, s.targetHistory, s.Ancestor, &s)
	if s.targetBase > s.Base {
		s.Base = s.targetBase
		s.Reintegrate = true
	}
	return s, err
}

// merge.c:12414-12657. Only operative revisions count; a cherry-pick
// beyond a hole cannot advance the base past that hole.
func lastMergedLocation(ctx context.Context, source, target *resolvedTarget, history mergeinfo.Mergeinfo, yca svn.Revnum, plan *automaticMerge) (svn.Revnum, error) {
	if source.revision <= yca {
		return yca, nil
	}
	catalog, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, true)
	if err != nil {
		return 0, err
	}
	current, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return 0, svn.ErrRAIllegalURL
	}
	s := &mergeScan{catalog: catalog, history: history, plan: plan}
	if plan != nil {
		s.recorded = s.youngestRecorded()
	}
	coverage := &mergeinfoCoverage{catalog: make(mergeinfo.Catalog, len(catalog)), sourceIsRoot: current == "", recursive: true}
	for name, info := range catalog {
		coverage.catalog[path.Clean(name)] = info
	}
	youngest, oldest := yca, svn.InvalidRevnum
	err = coverage.walk(ctx, source, yca+1, func(entry *svn.LogEntry, merged, eligible bool) error {
		if s.plan != nil && entry.Revision <= s.recorded {
			s.findMissing(entry)
		}
		if merged {
			youngest = max(youngest, entry.Revision)
		}
		if eligible {
			oldest = entry.Revision // youngest first
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !oldest.IsValid() || oldest > youngest {
		return youngest, nil
	}
	return s.baseBefore(oldest, yca), nil
}

// mergeScan finds the source revisions that the target lacks.
type mergeScan struct {
	catalog  mergeinfo.Catalog   // of the target
	history  mergeinfo.Mergeinfo // of the source
	plan     *automaticMerge     // receives the missing revisions, if set
	recorded svn.Revnum          // youngest revision in the mergeinfo of the target or a subtree
}

func rangeContains(r mergeinfo.Range, rev svn.Revnum) bool { return r.Start < rev && rev <= r.End }

// youngestRecorded returns the youngest revision of the source that the target or
// a subtree has mergeinfo for. As in svn, it need not have changed the source.
func (s *mergeScan) youngestRecorded() svn.Revnum {
	youngest := svn.Revnum(0)
	for name, info := range s.catalog {
		for key, ranges := range s.history {
			for _, r := range mergeinfo.IntersectRangelists(info[path.Join(key, name)], ranges, false) {
				youngest = max(youngest, r.End)
			}
		}
	}
	return youngest
}

// findMissing records the changes that the nearest mergeinfo in the target does not cover.
func (s *mergeScan) findMissing(entry *svn.LogEntry) {
	for key, ranges := range s.history {
		if !rangesCover(ranges, entry.Revision, true) {
			continue
		}
		for _, change := range entry.ChangedPaths {
			s.recordMissingChange(key, change.Path, entry.Revision)
		}
	}
}

func (s *mergeScan) recordMissingChange(key, changePath string, revision svn.Revnum) {
	rel, ok := svnpath.FspathSkipAncestor(key, changePath)
	if !ok {
		return
	}
	p, info := nearestMergeinfo(s.catalog, rel)
	if p == "" {
		info = s.catalog[""]
	}
	if rangesCover(info[path.Join(key, p)], revision, p == rel) {
		return
	}
	// Log streams youngest-first, so duplicates within an entry only match the tail.
	if revs := s.plan.missing[p]; len(revs) == 0 || revs[len(revs)-1] != revision {
		s.plan.missing[p] = append(revs, revision)
	}
}

// baseBefore returns the last source revision before the oldest unmerged one.
func (s *mergeScan) baseBefore(oldest, yca svn.Revnum) svn.Revnum {
	base := yca
	for _, ranges := range s.history {
		for _, span := range ranges {
			if span.Start < oldest-1 {
				base = max(base, min(oldest-1, span.End))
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
	return client.withLock(ctx, targetPath, false, func(database *wc.Database) error {
		return client.setWorkingCopyMergeinfo(ctx, database, targetPath, value, elide)
	})
}

func (client *Client) setWorkingCopyMergeinfo(ctx context.Context, database *wc.Database, targetPath string, value mergeinfo.Mergeinfo, elide bool) error {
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
