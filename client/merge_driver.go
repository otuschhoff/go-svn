package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

type mergeDriver struct {
	conflicted, moreRanges        bool
	cousin                        *automaticMerge
	base                          ra.Session
	left, right                   mergeSourceVersion
	db                            *wc.Database
	options                       MergeOptions
	root, source                  string
	start, end, gapEnd            svn.Revnum
	driveStart, driveEnd          svn.Revnum
	pendingDeletes, resolved      []notify.Notify
	pendingDeleteIdx              map[string]int
	newMergeinfo                  []string
	addedHistory                  map[string]mergeinfo.Rangelist
	paths                         map[string]*mergePath
	blocked                       map[string]string
	added, deleted                map[string]bool
	dryContents                   map[string][]byte
	redirects                     map[string]string
	touched                       map[string]bool
	began, single, sameRepository bool
}

type mergeSourceVersion wc.ConflictVersion

func (v mergeSourceVersion) child(name string, kind svn.NodeKind) wc.ConflictVersion {
	if name != "." {
		v.Path = path.Join(v.Path, name)
	}
	v.Kind = kind
	return wc.ConflictVersion(v)
}

type mergePath struct {
	current                                                     mergeinfo.Mergeinfo
	remaining, recordable                                       mergeinfo.Rangelist
	children, operative, removed, nonInheritable, excludedChild bool
	created                                                     svn.Revnum
	inheritable, switched, touched, explicit, inherited         bool
}

func (m *mergeDriver) header(action notify.Action, local string) {
	start, end := m.start, m.end
	if action != notify.ActionMergeRecordBegin {
		start, end = m.driveStart, m.driveEnd
	}
	n := notify.Notify{Action: action, Path: local, Revision: end}
	if m.single {
		n.MergeRange = &svn.RevisionRange{Start: numericRevision(max(start, m.gapEnd)), End: numericRevision(max(end, m.gapEnd))}
	}
	m.options.Notify(n)
}

func (m *mergeDriver) notify(n notify.Notify) {
	if n.Action == notify.ActionTreeConflict {
		m.conflicted = true
	} else if n.Action == notify.ActionUpdateUpdate && (n.ContentState == 'C' || n.PropertyState == 'C') {
		if m.options.Accept == wc.ConflictPostpone {
			m.conflicted = true
		} else if !m.options.DryRun {
			nResolved := n
			nResolved.Action = notify.ActionResolved
			m.resolved = append(m.resolved, nResolved)
		}
	}
	if len(m.paths) > 1 || m.touched != nil {
		if rel, err := filepath.Rel(m.root, n.Path); err == nil {
			for name := filepath.ToSlash(rel); name != "." && name != ".." && name != "/"; name = path.Dir(name) {
				if m.touched != nil {
					m.touched[name] = true
				}
				if p := m.paths[name]; p != nil {
					p.touched = true
				}
			}
		}
	}
	if n.Action == notify.ActionUpdateDelete {
		if m.pendingDeleteIdx == nil {
			m.pendingDeleteIdx = make(map[string]int)
		}
		m.pendingDeleteIdx[n.Path] = len(m.pendingDeletes)
		m.pendingDeletes = append(m.pendingDeletes, n)
		return
	}
	if n.Action == notify.ActionUpdateAdd {
		if idx, ok := m.pendingDeleteIdx[n.Path]; ok {
			delete(m.pendingDeleteIdx, n.Path)
			m.pendingDeletes[idx].Action = 0
			n.Action = notify.ActionUpdateReplace
		}
	}
	m.emit(n)
}

func (m *mergeDriver) emit(n notify.Notify) {
	if !m.began {
		action := notify.ActionMergeBegin
		if !m.sameRepository {
			action = notify.ActionForeignMergeBegin
		}
		target := m.root
		if len(m.paths) > 1 && !m.eligible(".") {
			rel, _ := filepath.Rel(m.root, n.Path)
			for name := filepath.ToSlash(rel); name != "."; name = path.Dir(name) {
				if m.paths[name] != nil && m.eligible(name) {
					target = mergeLocalPath(m.root, name)
				}
			}
		}
		m.header(action, target)
		m.began = true
	}
	m.options.Notify(n)
}

func (m *mergeDriver) skip(name string, state byte) error {
	// An unversioned obstruction has no mergeinfo inheritance to override.
	if state != '~' {
		for parent := path.Dir(name); ; parent = path.Dir(parent) {
			if p := m.paths[parent]; p != nil {
				p.inheritable = false
				if m.touched != nil && p.excludedChild {
					m.touched["/"+parent] = true
				}
				break
			}
			if parent == "." {
				break
			}
		}
	}
	m.blocked[name] = "skip"
	m.notify(notify.Notify{Action: notify.ActionSkip, ContentState: state, Path: mergeLocalPath(m.root, name)})
	return nil
}

func (m *mergeDriver) shadowed(name string) bool {
	for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
		if m.blocked[parent] == "skip" || m.blocked[parent] == "obstructed" {
			return true
		}
	}
	return false
}

func (m *mergeDriver) eligible(name string) bool {
	var nearest *mergePath
	for ; ; name = path.Dir(name) {
		if m.blocked[name] != "" || m.deleted[name] {
			return false
		}
		if nearest == nil {
			nearest = m.paths[name]
		}
		if name == "." {
			break
		}
	}
	if nearest == nil {
		return true
	}
	for _, r := range nearest.remaining {
		if r.Start <= min(m.start, m.end) && r.End >= max(m.start, m.end) {
			return true
		}
	}
	return false
}

// merge.c:6478,7470. Snapshot inherited ranges before writing any parent.
func (m *mergeDriver) collect(ctx context.Context, c *Client, target *wc.Info) ([]string, error) {
	m.paths = make(map[string]*mergePath)
	var names []string
	var nodes []*wc.Status
	var missing []string
	missingDirs := make(map[string]bool)
	switchedParents := make(map[string]bool)
	excludedParents := make(map[string]bool)
	err := m.db.Status(ctx, m.root, wc.StatusOptions{Depth: m.options.Depth, Verbose: true, Excluded: func(local string) {
		excludedParents[filepath.Dir(local)] = true
	}}, func(s *wc.Status) error {
		if s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusDeleted {
			return nil
		}
		if s.NodeStatus == wc.StatusMissing {
			if !missingDirs[filepath.Dir(s.Path)] {
				missing = append(missing, s.Path)
			}
			if s.Kind == svn.NodeDir {
				missingDirs[s.Path] = true
			}
			return nil
		}
		nodes = append(nodes, s)
		if s.Switched && s.Path != target.Path {
			switchedParents[filepath.Dir(s.Path)] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, svn.NewError(svn.ErrClientNotReadyToMerge, "Merge tracking not allowed with missing subtrees; try restoring these items first:\n"+strings.Join(missing, "\n"))
	}
	collect := func(s *wc.Status) error {
		rel, err := filepath.Rel(target.Path, s.Path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		limited := s.Kind == svn.NodeDir && (m.options.Depth == svn.DepthEmpty || m.options.Depth == svn.DepthFiles || m.options.Depth == svn.DepthImmediates && name != ".")
		parent := m.paths[path.Dir(name)]
		child := parent != nil && parent.children || switchedParents[filepath.Dir(s.Path)] || switchedParents[s.Path] || excludedParents[s.Path] || excludedParents[filepath.Dir(s.Path)]
		if !child && name != "." && s.Kind != svn.NodeDir && !s.Switched && !s.HasProperties && !limited && m.options.Depth != svn.DepthFiles {
			return nil
		}
		info, err := m.db.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		sparse := s.Kind == svn.NodeDir && (info.Depth == svn.DepthEmpty || info.Depth == svn.DepthFiles)
		limited = limited || sparse
		_, explicit := info.WorkingProperties[props.Mergeinfo]
		if !child && name != "." && !s.Switched && !explicit && !limited && m.options.Depth != svn.DepthFiles {
			return nil
		}
		wcInfo, err := c.WorkingCopyMergeinfo(ctx, s.Path, mergeinfo.InheritanceInherited)
		if err != nil {
			return err
		}
		// Record-only drives do not materialize inherited mergeinfo (merge.c:5111).
		if !explicit && (s.Switched || m.options.RecordOnly || m.cousin != nil) {
			wcInfo.Inherited = false
			wcInfo.Mergeinfo = make(mergeinfo.Mergeinfo)
		}
		p := &mergePath{current: wcInfo.Mergeinfo, inherited: wcInfo.Inherited, touched: m.touched[name], explicit: explicit, inheritable: !limited || sparse && m.options.Depth == svn.DepthInfinity, switched: s.Switched}
		p.nonInheritable = explicit && strings.Contains(string(info.WorkingProperties[props.Mergeinfo]), "*")
		p.children = sparse || p.nonInheritable
		// An excluded child only blocks inheritance if this merge skips it (issue 4056).
		p.excludedChild = excludedParents[s.Path]
		if p.excludedChild && m.touched["/"+name] {
			p.inheritable = false
		}
		p.recordable = mergeinfo.Rangelist{{Start: min(m.start, m.end), End: max(m.start, m.end), Inheritable: true}}
		if m.single && !m.options.RecordOnly {
			lo := min(m.start, m.end)
			key := path.Join(m.source, name)
			var implicit mergeinfo.Rangelist
			// A mixed-revision boundary can hide inherited mergeinfo at BASE.
			lookup := name == "." && !explicit && !wcInfo.Inherited && info.Path != m.db.RootPath()
			if (info.Revision > lo || lookup) && info.Schedule == wc.ScheduleNormal && !info.Copied {
				t, err := c.resolveTarget(ctx, s.Path, InfoOptions{})
				if err != nil {
					return err
				}
				defer t.close()
				if lookup {
					catalog, err := c.mergeinfoCatalog(ctx, t, false)
					if err != nil {
						return err
					}
					p.current = catalog["."]
				}
				if info.Revision > lo {
					history, err := branchHistory(ctx, t, lo)
					if err != nil {
						return err
					}
					implicit = history[key]
				}
			}
			if m.start > m.end {
				// merge.c:filter_merged_revisions includes natural history on rollback.
				merged := mergeinfo.MergeRangelists(p.current[key], implicit)
				p.remaining = mergeinfo.IntersectRangelists(merged, p.recordable, false)
			} else {
				p.recordable = mergeinfo.RemoveRangelist(implicit, p.recordable, false)
				// merge.c:4678: children of non-inheritable paths have their own ranges.
				p.remaining = mergeinfo.RemoveRangelist(p.current[key], p.recordable, false)
			}
		} else {
			p.remaining = p.recordable
		}
		names = append(names, name)
		m.paths[name] = p
		return nil
	}
	for _, s := range nodes {
		if err := collect(s); err != nil {
			return nil, err
		}
	}
	// An empty directory has no child report to drive incoming additions.
	if len(names) == 1 && m.single && !m.options.RecordOnly && m.start < m.end {
		root := m.paths["."]
		if root != nil && root.nonInheritable && root.inheritable {
			root.remaining = mergeinfo.RemoveRangelist(root.current[m.source], root.recordable, true)
		}
	}
	return names, nil
}

// merge.c:get_operative_immediate_children. Only changes outside the
// requested depth require non-inheritable mergeinfo.
func (m *mergeDriver) shallowRanges(ctx context.Context, source *resolvedTarget) error {
	depth := m.options.Depth
	if depth != svn.DepthFiles && depth != svn.DepthEmpty && depth != svn.DepthImmediates {
		return nil
	}
	for _, p := range m.paths {
		p.inheritable = true
	}
	return source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: max(m.start, m.end), End: min(m.start, m.end) + 1, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
		for _, change := range entry.ChangedPaths {
			rel, ok := svnpath.FspathIsChild(m.source, change.Path)
			if !ok || rel == "" {
				continue
			}
			child, _, below := strings.Cut(rel, "/")
			name := "."
			if depth == svn.DepthImmediates {
				if !below {
					continue
				}
				name = child
			} else if depth == svn.DepthFiles && !below && change.NodeKind != svn.NodeDir {
				continue
			}
			if p := m.paths[name]; p != nil {
				p.inheritable = false
				p.operative = true
			}
		}
		return nil
	})
}

// merge.c:9192. Only inspect intervals that the root already covers.
func (m *mergeDriver) removeNoopSubtreeRanges(ctx context.Context, source *resolvedTarget) error {
	root := m.paths["."]
	if root == nil || len(m.paths) < 2 || m.options.RecordOnly {
		return nil
	}
	var gaps mergeinfo.Rangelist
	for _, p := range m.paths {
		gaps = mergeinfo.MergeRangelists(gaps, p.remaining)
	}
	gaps = mergeinfo.RemoveRangelist(root.remaining, gaps, false)
	if len(gaps) == 0 {
		return nil
	}
	var operative mergeinfo.Rangelist
	err := source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: gaps[len(gaps)-1].End, End: gaps[0].Start + 1, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
		for _, change := range entry.ChangedPaths {
			rel, ok := svnpath.FspathIsChild(m.source, change.Path)
			if !ok {
				continue
			}
			for name := rel; name != "."; name = path.Dir(name) {
				if p := m.paths[name]; p != nil {
					for _, r := range p.remaining {
						if r.Start < entry.Revision && entry.Revision <= r.End {
							operative = append(operative, mergeinfo.Range{Start: entry.Revision - 1, End: entry.Revision, Inheritable: true})
							return nil
						}
					}
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	noop := mergeinfo.RemoveRangelist(operative, gaps, false)
	for _, p := range m.paths {
		p.remaining = mergeinfo.RemoveRangelist(noop, p.remaining, false)
	}
	return nil
}

// merge.c:adjust_deleted_subtree_ranges. Outside a child's lifetime
// its parent must drive the add or delete, including the boundary revision.
func (m *mergeDriver) fixDeletedSubtreeRanges(ctx context.Context, source *resolvedTarget, names []string) error {
	lo, hi := min(m.start, m.end), max(m.start, m.end)
	for _, name := range names {
		if name == "." {
			continue
		}
		parent := path.Dir(name)
		for m.paths[parent] == nil && parent != "." {
			parent = path.Dir(parent)
		}
		p, child := m.paths[parent], m.paths[name]
		if p == nil || slices.Equal(p.remaining, child.remaining) && (!child.explicit || m.start >= m.end) {
			continue
		}
		key := path.Join(source.path, name)
		kind, err := source.session.CheckPath(ctx, key, hi)
		if err != nil {
			return err
		}
		start, end := lo, hi
		if kind == svn.NodeNone {
			kind, err = source.session.CheckPath(ctx, key, lo)
			if err != nil {
				return err
			}
			if kind == svn.NodeNone {
				child.remaining = p.remaining
				continue
			}
			deleted, err := source.session.GetDeletedRev(ctx, key, lo, hi)
			if err != nil {
				return err
			}
			if !deleted.IsValid() {
				continue
			}
			end = deleted - 1
		} else {
			err = source.session.GetLocationSegments(ctx, key, hi, hi, lo, func(seg ra.LocationSegment) error {
				if seg.RangeEnd == hi {
					start = seg.RangeStart
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if start > lo {
			child.created = start
		}
		if m.start < m.end && start > lo {
			child.recordable = mergeinfo.IntersectRangelists(child.recordable, mergeinfo.Rangelist{{Start: start - 1, End: hi, Inheritable: true}}, false)
		}
		if start == lo && end == hi {
			continue
		}
		var lifetime mergeinfo.Rangelist
		if start < end {
			lifetime = mergeinfo.Rangelist{{Start: start, End: end, Inheritable: true}}
		}
		child.remaining = mergeinfo.MergeRangelists(mergeinfo.IntersectRangelists(child.remaining, lifetime, false), mergeinfo.RemoveRangelist(lifetime, p.remaining, false))
	}
	return nil
}

// Split the report only where a subtree's eligibility changes. Each delta
// must be based on the left endpoint of its own outstanding interval.
func (m *mergeDriver) drive(ctx context.Context, c *Client, a, b *resolvedTarget, single bool) error {
	m.single = single
	target, err := m.db.Info(ctx, m.root)
	if err != nil {
		return err
	}
	stat, err := os.Lstat(m.root)
	if err != nil {
		return err
	}
	if stat.IsDir() != (target.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return svn.ErrClientNotReadyToMerge
	}
	m.sameRepository = target.RepositoryRoot == b.repositoryRoot
	if !m.sameRepository && m.options.Warn != nil {
		id, err := b.session.UUID(ctx)
		if err != nil {
			return err
		}
		if id == target.RepositoryUUID {
			m.options.Warn(svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("The locations '%s' and '%s' point to repositories with the same repository UUID using different repository root URLs ('%s' and '%s')", b.url, target.Path, b.repositoryRoot, target.RepositoryRoot)))
		}
	}
	track := !m.options.IgnoreAncestry && m.sameRepository && (single || m.cousin != nil)
	var names []string
	bounds := []svn.Revnum{m.start, m.end}
	ends := map[svn.Revnum]bool{m.end: true}
	sourceStart := m.start
	younger := b
	if track {
		if m.cousin == nil && m.start > m.end {
			younger = a
		}
		rel, ok := svnpath.URISkipAncestor(younger.repositoryRoot, younger.url)
		if !ok {
			return svn.ErrRAIllegalURL
		}
		m.source = "/" + rel
		names, err = m.collect(ctx, c, target)
		if err != nil {
			return err
		}
		if single && target.Kind == svn.NodeDir {
			if err := m.shallowRanges(ctx, younger); err != nil {
				return err
			}
		}
		if single {
			first := svn.InvalidRevnum
			for _, p := range m.paths {
				for _, r := range p.remaining {
					if m.start < m.end {
						if !first.IsValid() || r.Start < first {
							first = r.Start
						}
					} else {
						first = max(first, r.End)
					}
				}
			}
			if first.IsValid() {
				sourceStart = first
			}
			if m.start < m.end {
				if err := m.removeNoopSubtreeRanges(ctx, younger); err != nil {
					return err
				}
			}
			if err := m.fixDeletedSubtreeRanges(ctx, younger, names); err != nil {
				return err
			}
			for _, p := range m.paths {
				for _, r := range p.remaining {
					bounds = append(bounds, r.Start, r.End)
					if m.start > m.end {
						if p == m.paths["."] {
							ends[r.End] = true
						}
						ends[r.Start] = true
					} else {
						if p == m.paths["."] {
							ends[r.Start] = true
						}
						ends[r.End] = true
					}
				}
			}
			slices.Sort(bounds)
			bounds = slices.Compact(bounds)
			if m.start > m.end {
				slices.Reverse(bounds)
			}
		}
	}
	m.added = map[string]bool{}
	m.deleted = map[string]bool{}
	rangeStart := svn.InvalidRevnum
	attempted := false
	for i := 1; i < len(bounds); i++ {
		m.start, m.end = bounds[i-1], bounds[i]
		if track && !slices.ContainsFunc(names, m.eligible) {
			continue
		}
		attempted = true
		if !sourceStart.IsValid() {
			sourceStart = m.start
		}
		if !rangeStart.IsValid() {
			rangeStart = m.start
			m.began = false
			m.driveStart = m.start
			for _, end := range bounds[i:] {
				if ends[end] {
					m.driveEnd = end
					break
				}
			}
		}
		if !m.options.RecordOnly || track {
			if len(bounds) > 2 {
				if err := m.interval(ctx, c, younger, min(a.revision, b.revision)); err != nil {
					return err
				}
			} else if err := driveRepositoryDiff(ctx, a, b, nil, DiffOptions{Depth: m.options.Depth}, nil, m); err != nil {
				return err
			}
		}
		for _, d := range m.pendingDeletes {
			if d.Action != 0 {
				m.emit(d)
			}
		}
		m.pendingDeletes = nil
		clear(m.pendingDeleteIdx)
		// merge.c:6006,9630. A subtree start splits our reports, not Apache's range.
		if !ends[m.end] {
			continue
		}
		if (m.conflicted || len(m.resolved) > 0) && (m.moreRanges || i+1 < len(bounds)) {
			if err := m.recordRange(ctx, c, names, sourceStart); err != nil {
				return err
			}
			if !m.conflicted {
				for _, n := range m.resolved {
					m.options.Notify(n)
				}
				m.resolved = nil
				sourceStart, rangeStart = svn.InvalidRevnum, svn.InvalidRevnum
				continue
			}
			return svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("One or more conflicts were produced while merging r%d:%d into\n'%s' --\nresolve all conflicts and rerun the merge to apply the remaining\nunmerged revisions", rangeStart, m.end, m.root))
		}
		rangeStart = svn.InvalidRevnum
	}
	if !sourceStart.IsValid() || !attempted && sourceStart > m.end {
		return nil
	}
	m.end = bounds[len(bounds)-1]
	if err := m.recordRange(ctx, c, names, sourceStart); err != nil {
		return err
	}
	for _, n := range m.resolved {
		m.options.Notify(n)
	}
	return nil
}

func (m *mergeDriver) trackMergeinfo(name string, before, after svn.Props, state byte) {
	if m.paths == nil || state != 'U' && state != 'G' {
		return
	}
	old, was := before[props.Mergeinfo]
	next, now := after[props.Mergeinfo]
	if was == now && bytes.Equal(old, next) {
		return
	}
	p := m.paths[name]
	if now && (p == nil || name != "." && !was && len(p.current) == 0) {
		m.newMergeinfo = append(m.newMergeinfo, name)
	}
	switch {
	case p == nil:
	case name == "." && !now:
		p.current = make(mergeinfo.Mergeinfo)
	default:
		p.removed = !now
	}
}

// merge.c:9685 records once per source, not once per editor drive.
func (m *mergeDriver) recordRange(ctx context.Context, c *Client, names []string, start svn.Revnum) error {
	if m.options.DryRun || len(names) == 0 {
		return nil
	}
	m.start = start
	added, err := m.addNewMergeinfo(ctx, c)
	if err != nil {
		return err
	}
	names = append(names, added...)
	slices.Sort(names)
	for _, name := range names {
		if p := m.paths[name]; p.switched && p.touched && name != "." {
			if parent := m.paths[path.Dir(name)]; parent != nil {
				parent.inheritable = false
			}
		}
	}
	for _, name := range names {
		if err := m.recordPath(ctx, c, name); err != nil {
			return err
		}
	}
	if m.cousin != nil {
		return nil
	}
	// Keep the root's explicit (possibly empty) mergeinfo until every
	// subtree has had a chance to elide against it.
	return m.elidePath(ctx, c, m.root)
}

// merge.c:process_children_with_new_mergeinfo. Snapshot inheritance before
// recording the parent, including for newly explicit subtrees. It returns the
// names of the subtrees that were not tracked yet.
func (m *mergeDriver) addNewMergeinfo(ctx context.Context, c *Client) ([]string, error) {
	m.addSiblings()
	var names []string
	for _, name := range m.newMergeinfo {
		if m.deleted[name] || m.blocked[name] != "" {
			continue
		}
		inherited, err := m.inheritedMergeinfo(ctx, c, name)
		if err != nil {
			return nil, err
		}
		history, added := m.addedHistory[name]
		existing := m.paths[name]
		if existing == nil {
			if !added {
				history = m.paths["."].recordable
			}
			m.paths[name] = &mergePath{current: inherited, recordable: history, inheritable: true, touched: true}
			names = append(names, name)
			continue
		}
		existing.current, existing.explicit = inherited, false
		if added {
			existing.recordable = history
			existing.inheritable = true
			existing.removed = false
		}
	}
	return names, nil
}

// addSiblings finds added siblings of skipped paths. They may precede the
// skipped path in the editor drive.
func (m *mergeDriver) addSiblings() {
	for name := range m.addedHistory {
		if parent := m.paths[path.Dir(name)]; parent != nil && parent.excludedChild && !parent.inheritable && !slices.Contains(m.newMergeinfo, name) {
			m.newMergeinfo = append(m.newMergeinfo, name)
		}
	}
}

// inheritedMergeinfo returns what name inherits from the pre-merge tree, not
// from another newly added directory.
func (m *mergeDriver) inheritedMergeinfo(ctx context.Context, c *Client, name string) (mergeinfo.Mergeinfo, error) {
	ancestor := path.Dir(name)
	for ancestor != "." && m.added[ancestor] {
		ancestor = path.Dir(ancestor)
	}
	parent, err := c.WorkingCopyMergeinfo(ctx, mergeLocalPath(m.root, ancestor), mergeinfo.InheritanceInherited)
	if err != nil {
		return nil, err
	}
	suffix := name
	if ancestor != "." {
		suffix = strings.TrimPrefix(name, ancestor+"/")
	}
	return adjustInheritedMergeinfo(parent.Mergeinfo, suffix, true), nil
}

// recordPath records the merge on a subtree that it changed. Other subtrees
// may only elide their mergeinfo.
func (m *mergeDriver) recordPath(ctx context.Context, c *Client, name string) error {
	p := m.paths[name]
	if m.deleted[name] || m.blocked[name] != "" && (name != "." || m.blocked[name] != "obstructed") || p.removed {
		return nil
	}
	if name != "." && !m.options.RecordOnly && !p.touched && !p.operative {
		return m.elidePath(ctx, c, mergeLocalPath(m.root, name))
	}
	if len(p.recordable) == 0 {
		return nil
	}
	return m.record(ctx, c, name)
}

// elidePath elides the explicit mergeinfo of a node, if it has any.
func (m *mergeDriver) elidePath(ctx context.Context, c *Client, local string) error {
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return err
	}
	value, ok := info.WorkingProperties[props.Mergeinfo]
	if !ok {
		return nil
	}
	return m.elide(ctx, c, info, string(value))
}

func (m *mergeDriver) interval(ctx context.Context, c *Client, peg *resolvedTarget, older svn.Revnum) error {
	resolve := func(rev svn.Revnum) (*resolvedTarget, error) {
		// At a copy gap the older endpoint is the copy source, not the absent path.
		if rev <= m.gapEnd {
			rev = older
		}
		return c.resolveTarget(ctx, peg.url, InfoOptions{Revision: numericRevision(rev), PegRevision: numericRevision(peg.revision)})
	}
	a, err := resolve(m.start)
	if err != nil {
		return err
	}
	defer a.close()
	b, err := resolve(m.end)
	if err != nil {
		return err
	}
	defer b.close()
	return driveRepositoryDiff(ctx, a, b, nil, DiffOptions{Depth: m.options.Depth}, nil, m)
}

// merge.c:8587. Record parents first so elision compares with new inheritance.
func (m *mergeDriver) record(ctx context.Context, c *Client, name string) error {
	p := m.paths[name]
	key := path.Join(m.source, name)
	start := m.start
	if m.cousin != nil {
		start = m.cousin.Ancestor
	}
	r, err := m.recordable(ctx, name, start)
	if err != nil || len(r) == 0 {
		return err
	}
	info, err := m.db.Info(ctx, mergeLocalPath(m.root, name))
	if err != nil {
		return err
	}
	if mergeErr := m.mergeExplicit(name, p, info); mergeErr != nil {
		return mergeErr
	}
	old := mergeinfo.String(p.current)
	if start < m.end {
		p.current[key] = mergeinfo.MergeRangelists(p.current[key], r)
	} else {
		p.current[key] = mergeinfo.RemoveRangelist(r, p.current[key], false)
	}
	value := mergeinfo.String(p.current)
	if value == old && start < m.end && info.Kind == svn.NodeFile {
		return nil
	}
	return m.setMergeinfo(ctx, c, name, info, value, m.recordState(name, p, info, old))
}

// setMergeinfo sets the recorded mergeinfo and elides it if it is redundant.
func (m *mergeDriver) setMergeinfo(ctx context.Context, c *Client, name string, info *wc.Info, value string, state byte) error {
	local := mergeLocalPath(m.root, name)
	if !m.added[name] && (name == "." || m.cousin == nil) {
		m.header(notify.ActionMergeRecordBegin, local)
	}
	if name == "." {
		if err := m.preserveAbsent(ctx, c); err != nil {
			return err
		}
	}
	if err := m.db.SetProperty(ctx, local, props.Mergeinfo, []byte(value), false); err != nil {
		return err
	}
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: state})
	if name == "." || m.added[name] || m.cousin != nil {
		return nil
	}
	return m.elide(ctx, c, info, value)
}

// recordable returns the ranges to record on a subtree.
func (m *mergeDriver) recordable(ctx context.Context, name string, start svn.Revnum) (mergeinfo.Rangelist, error) {
	p := m.paths[name]
	ranges := p.recordable
	if m.cousin != nil {
		var err error
		ranges, err = m.cousinRanges(ctx, name, start)
		if err != nil {
			return nil, err
		}
	}
	ranges = mergeinfo.IntersectRangelists(ranges, mergeinfo.Rangelist{{Start: max(m.gapEnd, min(start, m.end)), End: max(start, m.end), Inheritable: true}}, false)
	for i := range ranges {
		ranges[i].Inheritable = p.inheritable
	}
	return ranges, nil
}

// cousinRanges returns the source history that a subtree shares.
func (m *mergeDriver) cousinRanges(ctx context.Context, name string, start svn.Revnum) (mergeinfo.Rangelist, error) {
	ranges := m.cousin.sourceHistory[m.source]
	if name != "." && !m.added[name] {
		history, err := m.nameHistory(ctx, strings.TrimPrefix(path.Join(m.source, name), "/"), start)
		if err != nil && !errors.Is(err, svn.ErrFSNotFound) {
			return nil, err
		}
		ranges = mergeinfo.IntersectRangelists(ranges, history, false)
	}
	if history, added := m.addedHistory[name]; added {
		ranges = mergeinfo.IntersectRangelists(ranges, history, false)
	}
	return ranges, nil
}

// mergeExplicit adds the explicit mergeinfo of the working node, which the
// editor drive can have changed.
func (m *mergeDriver) mergeExplicit(name string, p *mergePath, info *wc.Info) error {
	incoming, ok := info.WorkingProperties[props.Mergeinfo]
	if !ok {
		return nil
	}
	parsed, err := mergeinfo.Parse(string(incoming))
	if err != nil {
		return err
	}
	switch {
	case p.explicit || name == ".":
		p.current = parsed
	case m.options.Depth == svn.DepthFiles && !m.added[name]:
		// Depth-files children use the override captured before the drive.
	default:
		p.current = mergeinfo.Merge(parsed, p.current)
	}
	return nil
}

func (m *mergeDriver) recordState(name string, p *mergePath, info *wc.Info, old string) byte {
	working, explicit := info.WorkingProperties[props.Mergeinfo]
	base, pristine := info.BaseProperties[props.Mergeinfo]
	if m.added[name] {
		if explicit && old != string(working) {
			return 'G'
		}
		return 'U'
	}
	if pristine != explicit || !bytes.Equal(base, working) {
		return 'G'
	}
	parent := m.paths[path.Dir(name)]
	if !explicit && (p.inherited || old != "" || name != "." && parent != nil && parent.nonInheritable) {
		return 'G'
	}
	return 'U'
}

// preserveAbsent makes the pre-merge inheritance of skipped paths explicit
// before the root changes.
func (m *mergeDriver) preserveAbsent(ctx context.Context, c *Client) error {
	for child, reason := range m.blocked {
		if reason != "absent" {
			continue
		}
		skipped := mergeLocalPath(m.root, child)
		node, err := m.db.Info(ctx, skipped)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if _, explicit := node.WorkingProperties[props.Mergeinfo]; explicit || node.Presence != wc.PresenceNormal {
			continue
		}
		mi, err := c.WorkingCopyMergeinfo(ctx, skipped, mergeinfo.InheritanceInherited)
		if err != nil {
			return err
		}
		if err := m.db.SetProperty(ctx, skipped, props.Mergeinfo, []byte(mergeinfo.String(mi.Mergeinfo)), false); err != nil {
			return err
		}
		m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: skipped, PropertyState: 'U'})
	}
	return nil
}

func (m *mergeDriver) elide(ctx context.Context, c *Client, info *wc.Info, value string) error {
	parent, err := c.WorkingCopyMergeinfo(ctx, info.Path, mergeinfo.InheritanceNearestAncestor)
	if err != nil {
		return err
	}
	inherited := parent.Mergeinfo
	if !parent.Inherited {
		boundary, boundaryErr := m.inheritanceBoundary(info.Path)
		if boundaryErr != nil || !boundary {
			return boundaryErr
		}
	}
	if !parent.Inherited && info.OperationDepth == 0 {
		inherited, err = repositoryInheritance(ctx, c, info.Path, inherited)
		if err != nil {
			return err
		}
	}
	if value != mergeinfo.String(mergeinfo.InheritableMergeinfo(inherited)) {
		return nil
	}
	if err := m.db.SetProperty(ctx, info.Path, props.Mergeinfo, nil, false); err != nil {
		return err
	}
	m.options.Notify(notify.Notify{Action: notify.ActionMergeElide, Path: info.Path})
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: info.Path, PropertyState: 'U'})
	return nil
}

// inheritanceBoundary reports whether local is the merge target or switched,
// so that it can inherit from outside the working tree.
func (m *mergeDriver) inheritanceBoundary(local string) (bool, error) {
	root, err := filepath.Abs(m.root)
	if err != nil {
		return false, fmt.Errorf("resolve merge target: %w", err)
	}
	rel, err := filepath.Rel(root, local)
	if err != nil {
		return false, fmt.Errorf("merge subtree path: %w", err)
	}
	p := m.paths[filepath.ToSlash(rel)]
	return local == root || p != nil && p.switched, nil
}

// repositoryInheritance returns the mergeinfo of the repository parent of
// local, or fallback without any.
func repositoryInheritance(ctx context.Context, c *Client, local string, fallback mergeinfo.Mergeinfo) (mergeinfo.Mergeinfo, error) {
	t, err := c.resolveTarget(ctx, local, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer t.close()
	entries, err := t.session.GetMergeinfo(ctx, []string{t.path}, t.revision, mergeinfo.InheritanceNearestAncestor, false)
	if err != nil {
		return nil, err
	}
	for _, inherited := range entries {
		fallback = inherited
	}
	return fallback, nil
}
