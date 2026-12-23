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
	m.touch(n.Path)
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

// touch marks the subtrees that contain a changed path.
func (m *mergeDriver) touch(local string) {
	if len(m.paths) <= 1 && m.touched == nil {
		return
	}
	rel, err := filepath.Rel(m.root, local)
	if err != nil {
		return
	}
	for name := filepath.ToSlash(rel); name != "." && name != ".." && name != "/"; name = path.Dir(name) {
		if m.touched != nil {
			m.touched[name] = true
		}
		if p := m.paths[name]; p != nil {
			p.touched = true
		}
	}
}

func (m *mergeDriver) emit(n notify.Notify) {
	if !m.began {
		action := notify.ActionMergeBegin
		if !m.sameRepository {
			action = notify.ActionForeignMergeBegin
		}
		m.header(action, m.driveTarget(n.Path))
		m.began = true
	}
	m.options.Notify(n)
}

// driveTarget returns the topmost subtree above local that the current drive
// changes.
func (m *mergeDriver) driveTarget(local string) string {
	target := m.root
	if len(m.paths) <= 1 || m.eligible(".") {
		return target
	}
	rel, _ := filepath.Rel(m.root, local)
	for name := filepath.ToSlash(rel); name != "."; name = path.Dir(name) {
		if m.paths[name] != nil && m.eligible(name) {
			target = mergeLocalPath(m.root, name)
		}
	}
	return target
}

func (m *mergeDriver) skip(name string, state byte) error {
	// An unversioned obstruction has no mergeinfo inheritance to override.
	if state != '~' {
		m.blockInheritance(name)
	}
	m.blocked[name] = "skip"
	m.notify(notify.Notify{Action: notify.ActionSkip, ContentState: state, Path: mergeLocalPath(m.root, name)})
	return nil
}

// blockInheritance keeps the nearest tracked parent from recording inheritable
// mergeinfo for a skipped child.
func (m *mergeDriver) blockInheritance(name string) {
	parent := path.Dir(name)
	for m.paths[parent] == nil && parent != "." {
		parent = path.Dir(parent)
	}
	p := m.paths[parent]
	if p == nil {
		return
	}
	p.inheritable = false
	if m.touched != nil && p.excludedChild {
		m.touched["/"+parent] = true
	}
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

// mergeCollector finds the subtrees that need their own merge ranges.
type mergeCollector struct {
	*mergeDriver
	client          *Client
	target          *wc.Info
	nodes           []*wc.Status
	missing         []string
	missingDirs     map[string]bool
	switchedParents map[string]bool
	excludedParents map[string]bool
	names           []string
}

// merge.c:6478,7470. Snapshot inherited ranges before writing any parent.
func (m *mergeDriver) collect(ctx context.Context, client *Client, target *wc.Info) ([]string, error) {
	m.paths = make(map[string]*mergePath)
	c := &mergeCollector{mergeDriver: m, client: client, target: target, missingDirs: make(map[string]bool), switchedParents: make(map[string]bool), excludedParents: make(map[string]bool)}
	err := m.db.Status(ctx, m.root, wc.StatusOptions{Depth: m.options.Depth, Verbose: true, Excluded: func(local string) {
		c.excludedParents[filepath.Dir(local)] = true
	}}, c.status)
	if err != nil {
		return nil, err
	}
	if len(c.missing) > 0 {
		return nil, svn.NewError(svn.ErrClientNotReadyToMerge, "Merge tracking not allowed with missing subtrees; try restoring these items first:\n"+strings.Join(c.missing, "\n"))
	}
	for _, s := range c.nodes {
		if err := c.track(ctx, s); err != nil {
			return nil, err
		}
	}
	// An empty directory has no child report to drive incoming additions.
	if len(c.names) == 1 && m.single && !m.options.RecordOnly && m.start < m.end {
		root := m.paths["."]
		if root != nil && root.nonInheritable && root.inheritable {
			root.remaining = mergeinfo.RemoveRangelist(root.current[m.source], root.recordable, true)
		}
	}
	return c.names, nil
}

func (c *mergeCollector) status(s *wc.Status) error {
	if s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusDeleted {
		return nil
	}
	if s.NodeStatus == wc.StatusMissing {
		if !c.missingDirs[filepath.Dir(s.Path)] {
			c.missing = append(c.missing, s.Path)
		}
		if s.Kind == svn.NodeDir {
			c.missingDirs[s.Path] = true
		}
		return nil
	}
	c.nodes = append(c.nodes, s)
	if s.Switched && s.Path != c.target.Path {
		c.switchedParents[filepath.Dir(s.Path)] = true
	}
	return nil
}

// alwaysTracked reports whether a node needs its own mergeinfo wherever it has
// none: its parent has incomplete children, or it or a sibling is switched or
// excluded.
func (c *mergeCollector) alwaysTracked(name string, s *wc.Status) bool {
	if name == "." || s.Switched || c.options.Depth == svn.DepthFiles {
		return true
	}
	if parent := c.paths[path.Dir(name)]; parent != nil && parent.children {
		return true
	}
	dir := filepath.Dir(s.Path)
	return c.switchedParents[dir] || c.switchedParents[s.Path] || c.excludedParents[s.Path] || c.excludedParents[dir]
}

// limitsChildren reports whether a merge of the given depth leaves out
// children of the directory.
func limitsChildren(depth svn.Depth, name string) bool {
	return depth == svn.DepthEmpty || depth == svn.DepthFiles || depth == svn.DepthImmediates && name != "."
}

func (c *mergeCollector) track(ctx context.Context, s *wc.Status) error {
	rel, err := filepath.Rel(c.target.Path, s.Path)
	if err != nil {
		return fmt.Errorf("merge subtree path: %w", err)
	}
	name := filepath.ToSlash(rel)
	depth := c.options.Depth
	limited := s.Kind == svn.NodeDir && limitsChildren(depth, name)
	required := limited || c.alwaysTracked(name, s)
	if !required && s.Kind != svn.NodeDir && !s.HasProperties {
		return nil // Avoids reading the metadata of most files.
	}
	info, err := c.db.Info(ctx, s.Path)
	if err != nil {
		return err
	}
	sparse := s.Kind == svn.NodeDir && limitsChildren(info.Depth, ".")
	if _, explicit := info.WorkingProperties[props.Mergeinfo]; !required && !sparse && !explicit {
		return nil
	}
	p, err := c.newPath(ctx, name, s, info)
	if err != nil {
		return err
	}
	p.children = sparse || p.nonInheritable
	p.excludedChild = c.excludedParents[s.Path]
	// An excluded child only blocks inheritance if this merge skips it (issue 4056).
	skipped := p.excludedChild && c.touched["/"+name]
	p.inheritable = !skipped && (!limited && !sparse || sparse && depth == svn.DepthInfinity)
	c.names = append(c.names, name)
	c.paths[name] = p
	return nil
}

// newPath returns the mergeinfo and the ranges of a subtree.
func (c *mergeCollector) newPath(ctx context.Context, name string, s *wc.Status, info *wc.Info) (*mergePath, error) {
	raw, explicit := info.WorkingProperties[props.Mergeinfo]
	wcInfo, err := c.client.WorkingCopyMergeinfo(ctx, s.Path, mergeinfo.InheritanceInherited)
	if err != nil {
		return nil, err
	}
	// Record-only drives do not materialize inherited mergeinfo (merge.c:5111).
	if !explicit && (s.Switched || c.options.RecordOnly || c.cousin != nil) {
		wcInfo.Inherited = false
		wcInfo.Mergeinfo = make(mergeinfo.Mergeinfo)
	}
	p := &mergePath{current: wcInfo.Mergeinfo, inherited: wcInfo.Inherited, touched: c.touched[name], explicit: explicit, switched: s.Switched, nonInheritable: explicit && bytes.ContainsRune(raw, '*')}
	p.recordable = mergeinfo.Rangelist{{Start: min(c.start, c.end), End: max(c.start, c.end), Inheritable: true}}
	p.remaining = p.recordable
	if c.single && !c.options.RecordOnly {
		return p, c.findRemaining(ctx, name, info, p)
	}
	return p, nil
}

// findRemaining sets the ranges that the subtree still needs.
func (c *mergeCollector) findRemaining(ctx context.Context, name string, info *wc.Info, p *mergePath) error {
	key := path.Join(c.source, name)
	implicit, err := c.implicitRanges(ctx, name, key, info, p)
	if err != nil {
		return err
	}
	if c.start > c.end {
		// merge.c:filter_merged_revisions includes natural history on rollback.
		merged := mergeinfo.MergeRangelists(p.current[key], implicit)
		p.remaining = mergeinfo.IntersectRangelists(merged, p.recordable, false)
		return nil
	}
	p.recordable = mergeinfo.RemoveRangelist(implicit, p.recordable, false)
	// merge.c:4678: children of non-inheritable paths have their own ranges.
	p.remaining = mergeinfo.RemoveRangelist(p.current[key], p.recordable, false)
	return nil
}

// implicitRanges returns the natural history of the subtree under key. It also
// reads mergeinfo that a mixed-revision boundary can hide at BASE.
func (c *mergeCollector) implicitRanges(ctx context.Context, name, key string, info *wc.Info, p *mergePath) (mergeinfo.Rangelist, error) {
	lo := min(c.start, c.end)
	lookup := name == "." && !p.explicit && !p.inherited && info.Path != c.db.RootPath()
	if info.Revision <= lo && !lookup || info.Schedule != wc.ScheduleNormal || info.Copied {
		return nil, nil
	}
	t, err := c.client.resolveTarget(ctx, info.Path, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer t.close()
	if lookup {
		catalog, catalogErr := c.client.mergeinfoCatalog(ctx, t, false)
		if catalogErr != nil {
			return nil, catalogErr
		}
		p.current = catalog["."]
	}
	if info.Revision <= lo {
		return nil, nil
	}
	history, err := branchHistory(ctx, t, lo)
	return history[key], err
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
			if p := m.paths[shallowOwner(depth, rel, change.NodeKind)]; p != nil {
				p.inheritable = false
				p.operative = true
			}
		}
		return nil
	})
}

// shallowOwner returns the subtree whose mergeinfo cannot be inherited because
// a merge of the given depth leaves out the change at rel, or an empty string.
func shallowOwner(depth svn.Depth, rel string, kind svn.NodeKind) string {
	child, _, below := strings.Cut(rel, "/")
	switch {
	case depth == svn.DepthImmediates && below:
		return child
	case depth == svn.DepthImmediates, depth == svn.DepthFiles && !below && kind != svn.NodeDir:
		return ""
	}
	return "."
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
			if ok && m.subtreeNeeds(rel, entry.Revision) {
				operative = append(operative, mergeinfo.Range{Start: entry.Revision - 1, End: entry.Revision, Inheritable: true})
				return nil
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

// subtreeNeeds reports whether the nearest subtree below the root that contains
// name has yet to merge the revision.
func (m *mergeDriver) subtreeNeeds(name string, revision svn.Revnum) bool {
	for name != "." && m.paths[name] == nil {
		name = path.Dir(name)
	}
	return name != "." && slices.ContainsFunc(m.paths[name].remaining, func(r mergeinfo.Range) bool {
		return r.Start < revision && revision <= r.End
	})
}

func (m *mergeDriver) fixDeletedSubtree(ctx context.Context, source *resolvedTarget, key string, parent, child *mergePath) error {
	lo, hi := min(m.start, m.end), max(m.start, m.end)
	start, end, err := lifetime(ctx, source, key, lo, hi)
	if err != nil {
		return err
	}
	if !start.IsValid() {
		child.remaining = parent.remaining
		return nil
	}
	if start > lo {
		child.created = start
		if m.start < m.end {
			child.recordable = mergeinfo.IntersectRangelists(child.recordable, mergeinfo.Rangelist{{Start: start - 1, End: hi, Inheritable: true}}, false)
		}
	}
	if start == lo && end == hi {
		return nil
	}
	var alive mergeinfo.Rangelist
	if start < end {
		alive = mergeinfo.Rangelist{{Start: start, End: end, Inheritable: true}}
	}
	child.remaining = mergeinfo.MergeRangelists(mergeinfo.IntersectRangelists(child.remaining, alive, false), mergeinfo.RemoveRangelist(alive, parent.remaining, false))
	return nil
}

// lifetime returns the first and last revision from lo to hi in which key
// exists, or InvalidRevnum if it is missing at both ends.
func lifetime(ctx context.Context, source *resolvedTarget, key string, lo, hi svn.Revnum) (svn.Revnum, svn.Revnum, error) {
	kind, err := source.session.CheckPath(ctx, key, hi)
	if err != nil {
		return svn.InvalidRevnum, svn.InvalidRevnum, err
	}
	if kind != svn.NodeNone {
		start := lo
		err = source.session.GetLocationSegments(ctx, key, hi, hi, lo, func(seg ra.LocationSegment) error {
			if seg.RangeEnd == hi {
				start = seg.RangeStart
			}
			return nil
		})
		return start, hi, err
	}
	kind, err = source.session.CheckPath(ctx, key, lo)
	if err != nil || kind == svn.NodeNone {
		return svn.InvalidRevnum, svn.InvalidRevnum, err
	}
	deleted, err := source.session.GetDeletedRev(ctx, key, lo, hi)
	if err != nil {
		return svn.InvalidRevnum, svn.InvalidRevnum, err
	}
	if !deleted.IsValid() {
		return lo, hi, nil
	}
	return lo, deleted - 1, nil
}

// merge.c:adjust_deleted_subtree_ranges. Outside a child's lifetime
// its parent must drive the add or delete, including the boundary revision.
func (m *mergeDriver) fixDeletedSubtreeRanges(ctx context.Context, source *resolvedTarget, names []string) error {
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
		if err := m.fixDeletedSubtree(ctx, source, path.Join(source.path, name), p, child); err != nil {
			return err
		}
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
