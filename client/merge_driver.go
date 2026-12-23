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

// mergeDrive is one merge of a source, split into editor drives.
type mergeDrive struct {
	*mergeDriver
	client        *Client
	a, b, younger *resolvedTarget
	track         bool
	names         []string
	bounds        []svn.Revnum
	ends          map[svn.Revnum]bool // Bounds that end a range which is reported.
	sourceStart   svn.Revnum
	rangeStart    svn.Revnum
	attempted     bool
}

// Split the report only where a subtree's eligibility changes. Each delta
// must be based on the left endpoint of its own outstanding interval.
func (m *mergeDriver) drive(ctx context.Context, c *Client, a, b *resolvedTarget, single bool) error {
	m.single = single
	target, err := m.checkRoot(ctx)
	if err != nil {
		return err
	}
	m.sameRepository = target.RepositoryRoot == b.repositoryRoot
	if err := m.warnForeign(ctx, b, target); err != nil {
		return err
	}
	d := &mergeDrive{
		mergeDriver: m, client: c, a: a, b: b, younger: b,
		track:  !m.options.IgnoreAncestry && m.sameRepository && (single || m.cousin != nil),
		bounds: []svn.Revnum{m.start, m.end}, ends: map[svn.Revnum]bool{m.end: true},
		sourceStart: m.start, rangeStart: svn.InvalidRevnum,
	}
	if d.track {
		if err := d.plan(ctx, target); err != nil {
			return err
		}
	}
	m.added = map[string]bool{}
	m.deleted = map[string]bool{}
	for i := 1; i < len(d.bounds); i++ {
		if err := d.step(ctx, i); err != nil {
			return err
		}
	}
	if !d.sourceStart.IsValid() || !d.attempted && d.sourceStart > m.end {
		return nil
	}
	m.end = d.bounds[len(d.bounds)-1]
	if err := m.recordRange(ctx, c, d.names, d.sourceStart); err != nil {
		return err
	}
	m.notifyResolved()
	return nil
}

func (m *mergeDriver) checkRoot(ctx context.Context) (*wc.Info, error) {
	target, err := m.db.Info(ctx, m.root)
	if err != nil {
		return nil, err
	}
	stat, err := os.Lstat(m.root)
	if err != nil {
		return nil, fmt.Errorf("stat merge target: %w", err)
	}
	if stat.IsDir() != (target.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return nil, svn.ErrClientNotReadyToMerge
	}
	return target, nil
}

// warnForeign warns if the source has another root URL but the same repository UUID.
func (m *mergeDriver) warnForeign(ctx context.Context, source *resolvedTarget, target *wc.Info) error {
	if m.sameRepository || m.options.Warn == nil {
		return nil
	}
	id, err := source.session.UUID(ctx)
	if err != nil {
		return err
	}
	if id == target.RepositoryUUID {
		m.options.Warn(svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("The locations '%s' and '%s' point to repositories with the same repository UUID using different repository root URLs ('%s' and '%s')", source.url, target.Path, source.repositoryRoot, target.RepositoryRoot)))
	}
	return nil
}

func (m *mergeDriver) notifyResolved() {
	for _, n := range m.resolved {
		m.options.Notify(n)
	}
	m.resolved = nil
}

// emitDeletes reports the deletions that no addition has turned into a replacement.
func (m *mergeDriver) emitDeletes() {
	for _, d := range m.pendingDeletes {
		if d.Action != 0 {
			m.emit(d)
		}
	}
	m.pendingDeletes = nil
	clear(m.pendingDeleteIdx)
}

// plan finds the ranges that the target and its subtrees need, and where to
// split the merge.
func (d *mergeDrive) plan(ctx context.Context, target *wc.Info) error {
	if d.cousin == nil && d.start > d.end {
		d.younger = d.a
	}
	rel, ok := svnpath.URISkipAncestor(d.younger.repositoryRoot, d.younger.url)
	if !ok {
		return svn.ErrRAIllegalURL
	}
	d.source = "/" + rel
	var err error
	d.names, err = d.collect(ctx, d.client, target)
	if err != nil || !d.single {
		return err
	}
	if target.Kind == svn.NodeDir {
		if err := d.shallowRanges(ctx, d.younger); err != nil {
			return err
		}
	}
	if first := d.firstRemaining(); first.IsValid() {
		d.sourceStart = first
	}
	if d.start < d.end {
		if err := d.removeNoopSubtreeRanges(ctx, d.younger); err != nil {
			return err
		}
	}
	if err := d.fixDeletedSubtreeRanges(ctx, d.younger, d.names); err != nil {
		return err
	}
	d.split()
	return nil
}

// firstRemaining returns where the first remaining range starts, in merge direction.
func (m *mergeDriver) firstRemaining() svn.Revnum {
	first := svn.InvalidRevnum
	for _, p := range m.paths {
		for _, r := range p.remaining {
			switch {
			case m.start >= m.end:
				first = max(first, r.End)
			case !first.IsValid() || r.Start < first:
				first = r.Start
			}
		}
	}
	return first
}

func (d *mergeDrive) split() {
	reverse := d.start > d.end
	for _, p := range d.paths {
		for _, r := range p.remaining {
			d.bounds = append(d.bounds, r.Start, r.End)
			from, to := r.Start, r.End
			if reverse {
				from, to = to, from
			}
			d.ends[to] = true
			if p == d.paths["."] {
				d.ends[from] = true
			}
		}
	}
	slices.Sort(d.bounds)
	d.bounds = slices.Compact(d.bounds)
	if reverse {
		slices.Reverse(d.bounds)
	}
}

// step merges the interval that ends at bound i.
func (d *mergeDrive) step(ctx context.Context, i int) error {
	d.start, d.end = d.bounds[i-1], d.bounds[i]
	if d.track && !slices.ContainsFunc(d.names, d.eligible) {
		return nil
	}
	d.attempted = true
	if !d.sourceStart.IsValid() {
		d.sourceStart = d.start
	}
	if !d.rangeStart.IsValid() {
		d.rangeStart = d.start
		d.began = false
		d.driveStart = d.start
		if end := slices.IndexFunc(d.bounds[i:], func(r svn.Revnum) bool { return d.ends[r] }); end >= 0 {
			d.driveEnd = d.bounds[i+end]
		}
	}
	if err := d.merge(ctx); err != nil {
		return err
	}
	d.emitDeletes()
	// merge.c:6006,9630. A subtree start splits our reports, not Apache's range.
	if !d.ends[d.end] {
		return nil
	}
	if (d.conflicted || len(d.resolved) > 0) && (d.moreRanges || i+1 < len(d.bounds)) {
		if err := d.finishConflicts(ctx); err != nil {
			return err
		}
	}
	d.rangeStart = svn.InvalidRevnum
	return nil
}

func (d *mergeDrive) merge(ctx context.Context) error {
	if d.options.RecordOnly && !d.track {
		return nil
	}
	if len(d.bounds) > 2 {
		return d.interval(ctx, d.client, d.younger, min(d.a.revision, d.b.revision))
	}
	return driveRepositoryDiff(ctx, d.a, d.b, nil, DiffOptions{Depth: d.options.Depth}, nil, d.mergeDriver)
}

// finishConflicts records what has been merged before later ranges, which need
// all conflicts resolved.
func (d *mergeDrive) finishConflicts(ctx context.Context) error {
	if err := d.recordRange(ctx, d.client, d.names, d.sourceStart); err != nil {
		return err
	}
	if d.conflicted {
		return svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("One or more conflicts were produced while merging r%d:%d into\n'%s' --\nresolve all conflicts and rerun the merge to apply the remaining\nunmerged revisions", d.rangeStart, d.end, d.root))
	}
	d.notifyResolved()
	d.sourceStart = svn.InvalidRevnum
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
	if p := m.paths[name]; p != nil {
		if name != "." && now && !was && len(p.current) == 0 {
			m.newMergeinfo = append(m.newMergeinfo, name)
		}
		if name == "." && !now {
			p.current = make(mergeinfo.Mergeinfo)
		} else {
			p.removed = !now
		}
	} else if now {
		m.newMergeinfo = append(m.newMergeinfo, name)
	}
}

// merge.c:9685 records once per source, not once per editor drive.
func (m *mergeDriver) recordRange(ctx context.Context, c *Client, names []string, start svn.Revnum) error {
	if m.options.DryRun || len(names) == 0 {
		return nil
	}
	m.start = start
	// An added sibling may precede the skipped path in the editor drive.
	for name := range m.addedHistory {
		if parent := m.paths[path.Dir(name)]; parent != nil && parent.excludedChild && !parent.inheritable && !slices.Contains(m.newMergeinfo, name) {
			m.newMergeinfo = append(m.newMergeinfo, name)
		}
	}
	// merge.c:process_children_with_new_mergeinfo. Snapshot inheritance before
	// recording the parent, including for newly explicit subtrees.
	for _, name := range m.newMergeinfo {
		if m.deleted[name] || m.blocked[name] != "" {
			continue
		}
		// Inherit from the pre-merge tree, not another newly added directory.
		ancestor := path.Dir(name)
		for ancestor != "." && m.added[ancestor] {
			ancestor = path.Dir(ancestor)
		}
		parent, err := c.WorkingCopyMergeinfo(ctx, mergeLocalPath(m.root, ancestor), mergeinfo.InheritanceInherited)
		if err != nil {
			return err
		}
		suffix := name
		if ancestor != "." {
			suffix = strings.TrimPrefix(name, ancestor+"/")
		}
		inherited := adjustInheritedMergeinfo(parent.Mergeinfo, suffix, true)
		if existing := m.paths[name]; existing != nil {
			existing.current, existing.explicit = inherited, false
			if history, ok := m.addedHistory[name]; ok {
				existing.recordable = history
				existing.inheritable = true
				existing.removed = false
			}
			continue
		}
		recordable := m.paths["."].recordable
		if history, ok := m.addedHistory[name]; ok {
			recordable = history
		}
		m.paths[name] = &mergePath{current: inherited, recordable: recordable, inheritable: true, touched: true}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if p := m.paths[name]; p.switched && p.touched && name != "." {
			if parent := m.paths[path.Dir(name)]; parent != nil {
				parent.inheritable = false
			}
		}
	}
	for _, name := range names {
		p := m.paths[name]
		if m.deleted[name] || m.blocked[name] != "" && (name != "." || m.blocked[name] != "obstructed") || p.removed {
			continue
		}
		if name == "." || m.options.RecordOnly || p.touched || p.operative {
			if len(p.recordable) != 0 {
				if err := m.record(ctx, c, name); err != nil {
					return err
				}
			}
		} else {
			info, err := m.db.Info(ctx, mergeLocalPath(m.root, name))
			if err != nil {
				return err
			}
			if value, ok := info.WorkingProperties[props.Mergeinfo]; ok {
				if err := m.elide(ctx, c, info, string(value)); err != nil {
					return err
				}
			}
		}
	}
	if m.cousin != nil {
		return nil
	}
	// Keep the root's explicit (possibly empty) mergeinfo until every
	// subtree has had a chance to elide against it.
	info, err := m.db.Info(ctx, m.root)
	if err != nil {
		return err
	}
	if value, ok := info.WorkingProperties[props.Mergeinfo]; ok {
		return m.elide(ctx, c, info, string(value))
	}
	return nil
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
	local := mergeLocalPath(m.root, name)
	key := path.Join(m.source, name)
	start := m.start
	if m.cousin != nil {
		start = m.cousin.Ancestor
	}
	recordable := p.recordable
	if m.cousin != nil {
		recordable = m.cousin.sourceHistory[m.source]
		if name != "." && !m.added[name] {
			var history mergeinfo.Rangelist
			err := m.base.GetLocationSegments(ctx, strings.TrimPrefix(key, "/"), m.end, m.end, start, func(seg ra.LocationSegment) error {
				if "/"+strings.TrimPrefix(seg.Path, "/") == key {
					history = append(history, mergeinfo.Range{Start: seg.RangeStart - 1, End: seg.RangeEnd, Inheritable: true})
				}
				return nil
			})
			if err != nil && !errors.Is(err, svn.ErrFSNotFound) {
				return err
			}
			recordable = mergeinfo.IntersectRangelists(recordable, history, false)
		}
		if history, added := m.addedHistory[name]; added {
			recordable = mergeinfo.IntersectRangelists(recordable, history, false)
		}
	}
	r := mergeinfo.IntersectRangelists(recordable, mergeinfo.Rangelist{{Start: max(m.gapEnd, min(start, m.end)), End: max(start, m.end), Inheritable: true}}, false)
	if len(r) == 0 {
		return nil
	}
	for i := range r {
		r[i].Inheritable = p.inheritable
	}
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return err
	}
	if incoming, ok := info.WorkingProperties[props.Mergeinfo]; ok {
		parsed, err := mergeinfo.Parse(string(incoming))
		if err != nil {
			return err
		}
		if !p.explicit && name != "." {
			// Depth-files children use the override captured before the drive.
			if m.options.Depth == svn.DepthFiles && !m.added[name] {
				parsed = p.current
			} else {
				parsed = mergeinfo.Merge(parsed, p.current)
			}
		}
		p.current = parsed
	}
	old := mergeinfo.String(p.current)
	if start < m.end {
		p.current[key] = mergeinfo.MergeRangelists(p.current[key], r)
	} else {
		p.current[key] = mergeinfo.RemoveRangelist(r, p.current[key], false)
	}
	value := mergeinfo.String(p.current)
	_, explicit := info.WorkingProperties[props.Mergeinfo]
	if value == old && start < m.end && info.Kind == svn.NodeFile {
		return nil
	}
	state := byte('U')
	base, pristine := info.BaseProperties[props.Mergeinfo]
	parent := m.paths[path.Dir(name)]
	if m.added[name] {
		if explicit && old != string(info.WorkingProperties[props.Mergeinfo]) {
			state = 'G'
		}
	} else if pristine != explicit || !bytes.Equal(base, info.WorkingProperties[props.Mergeinfo]) || !explicit && (p.inherited || old != "" || name != "." && parent != nil && parent.nonInheritable) {
		state = 'G'
	}
	if !m.added[name] && (name == "." || m.cousin == nil) {
		m.header(notify.ActionMergeRecordBegin, local)
	}
	if name == "." {
		// Preserve skipped paths' pre-merge inheritance before changing the root.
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
	}
	data := []byte(value)
	if err := m.db.SetProperty(ctx, local, props.Mergeinfo, data, false); err != nil {
		return err
	}
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: state})
	if name == "." || m.added[name] || m.cousin != nil {
		return nil
	}
	return m.elide(ctx, c, info, value)
}

func (m *mergeDriver) elide(ctx context.Context, c *Client, info *wc.Info, value string) error {
	local := info.Path
	parent, err := c.WorkingCopyMergeinfo(ctx, local, mergeinfo.InheritanceNearestAncestor)
	if err != nil {
		return err
	}
	if !parent.Inherited {
		root, err := filepath.Abs(m.root)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, local)
		if err != nil {
			return err
		}
		p := m.paths[filepath.ToSlash(rel)]
		if local != root && (p == nil || !p.switched) {
			return nil
		}
		// At a WC inheritance boundary, check the target's repository parent.
		if info.OperationDepth == 0 {
			t, err := c.resolveTarget(ctx, local, InfoOptions{})
			if err != nil {
				return err
			}
			defer t.close()
			entries, err := t.session.GetMergeinfo(ctx, []string{t.path}, t.revision, mergeinfo.InheritanceNearestAncestor, false)
			if err != nil {
				return err
			}
			for _, inherited := range entries {
				parent.Mergeinfo = inherited
			}
		}
	}
	if value == mergeinfo.String(mergeinfo.InheritableMergeinfo(parent.Mergeinfo)) {
		if err := m.db.SetProperty(ctx, local, props.Mergeinfo, nil, false); err != nil {
			return err
		}
		m.options.Notify(notify.Notify{Action: notify.ActionMergeElide, Path: local})
		m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: 'U'})
	}
	return nil
}
