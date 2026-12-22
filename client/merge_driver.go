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

	"github.com/otuschhoff/go-svn/internal/errctx"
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
	m.trackConflict(n)
	m.markTouched(n.Path)
	if n.Action == notify.ActionUpdateDelete {
		m.pendingDeletes = append(m.pendingDeletes, n)
		return
	}
	if n.Action == notify.ActionUpdateAdd {
		for i, d := range m.pendingDeletes {
			if d.Path == n.Path {
				n.Action = notify.ActionUpdateReplace
				m.pendingDeletes = slices.Delete(m.pendingDeletes, i, i+1)
				break
			}
		}
	}
	m.emit(n)
}

func (m *mergeDriver) trackConflict(n notify.Notify) {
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
}

func (m *mergeDriver) markTouched(local string) {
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
		m.header(action, m.headerTarget(n.Path))
		m.began = true
	}
	m.options.Notify(n)
}

func (m *mergeDriver) headerTarget(local string) string {
	if len(m.paths) <= 1 || m.eligible(".") {
		return m.root
	}
	target := m.root
	rel, _ := filepath.Rel(m.root, local)
	for name := filepath.ToSlash(rel); name != "."; name = path.Dir(name) {
		if m.paths[name] != nil && m.eligible(name) {
			target = mergeLocalPath(m.root, name)
		}
	}
	return target
}

func (m *mergeDriver) trackedParent(name string) string {
	parent := path.Dir(name)
	for m.paths[parent] == nil && parent != "." {
		parent = path.Dir(parent)
	}
	return parent
}

func (m *mergeDriver) skip(name string, state byte) error {
	// An unversioned obstruction has no mergeinfo inheritance to override.
	if state != '~' {
		parent := m.trackedParent(name)
		if p := m.paths[parent]; p != nil {
			p.inheritable = false
			if m.touched != nil && p.excludedChild {
				m.touched["/"+parent] = true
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

type mergeScan struct {
	nodes                            []*wc.Status
	switchedParents, excludedParents map[string]bool
}

func (m *mergeDriver) scanTargets(ctx context.Context, target *wc.Info) (*mergeScan, error) {
	scan := &mergeScan{switchedParents: make(map[string]bool), excludedParents: make(map[string]bool)}
	var missing []string
	missingDirs := make(map[string]bool)
	err := m.db.Status(ctx, m.root, wc.StatusOptions{Depth: m.options.Depth, Verbose: true, Excluded: func(local string) {
		scan.excludedParents[filepath.Dir(local)] = true
	}}, func(s *wc.Status) error {
		if s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusDeleted {
			return nil
		}
		if s.NodeStatus != wc.StatusMissing {
			scan.nodes = append(scan.nodes, s)
			if s.Switched && s.Path != target.Path {
				scan.switchedParents[filepath.Dir(s.Path)] = true
			}
			return nil
		}
		if !missingDirs[filepath.Dir(s.Path)] {
			missing = append(missing, s.Path)
		}
		if s.Kind == svn.NodeDir {
			missingDirs[s.Path] = true
		}
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("scan merge target status", err)
	}
	if len(missing) > 0 {
		return nil, errctx.Wrap("check for missing merge subtrees", svn.NewError(svn.ErrClientNotReadyToMerge, "Merge tracking not allowed with missing subtrees; try restoring these items first:\n"+strings.Join(missing, "\n")))
	}
	return scan, nil
}

// merge.c:6478,7470. Snapshot inherited ranges before writing any parent.
func (m *mergeDriver) collect(ctx context.Context, c *Client, target *wc.Info) ([]string, error) {
	m.paths = make(map[string]*mergePath)
	scan, err := m.scanTargets(ctx, target)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range scan.nodes {
		rel, err := filepath.Rel(target.Path, s.Path)
		if err != nil {
			return nil, errctx.Wrap("make merge path relative to target", err)
		}
		name := filepath.ToSlash(rel)
		p, err := m.collectPath(ctx, c, scan, s, name)
		if err != nil {
			return nil, err
		}
		if p != nil {
			names = append(names, name)
			m.paths[name] = p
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

func (m *mergeDriver) collectPath(ctx context.Context, c *Client, scan *mergeScan, s *wc.Status, name string) (*mergePath, error) {
	required := name == "." || s.Switched || m.options.Depth == svn.DepthFiles || scan.tracksChildren(s.Path, m.paths[path.Dir(name)])
	if !required && s.Kind != svn.NodeDir && !s.HasProperties {
		return nil, nil
	}
	info, err := m.db.Info(ctx, s.Path)
	if err != nil {
		return nil, errctx.Wrap("read merge path metadata", err)
	}
	sparse := s.Kind == svn.NodeDir && (info.Depth == svn.DepthEmpty || info.Depth == svn.DepthFiles)
	limited := sparse || s.Kind == svn.NodeDir && m.limitsDirectory(name)
	_, explicit := info.WorkingProperties[props.Mergeinfo]
	if !required && !explicit && !limited {
		return nil, nil
	}
	p := &mergePath{
		explicit: explicit, switched: s.Switched, touched: m.touched[name], excludedChild: scan.excludedParents[s.Path],
		inheritable: !limited || sparse && m.options.Depth == svn.DepthInfinity,
		recordable:  mergeinfo.Rangelist{{Start: min(m.start, m.end), End: max(m.start, m.end), Inheritable: true}},
	}
	p.nonInheritable = explicit && strings.Contains(string(info.WorkingProperties[props.Mergeinfo]), "*")
	p.children = sparse || p.nonInheritable
	if err := m.loadMergeinfo(ctx, c, p, name, s.Path, info); err != nil {
		return nil, err
	}
	return p, nil
}

func (scan *mergeScan) tracksChildren(local string, parent *mergePath) bool {
	dir := filepath.Dir(local)
	return parent != nil && parent.children || scan.switchedParents[dir] || scan.switchedParents[local] || scan.excludedParents[local] || scan.excludedParents[dir]
}

func (m *mergeDriver) limitsDirectory(name string) bool {
	depth := m.options.Depth
	return depth == svn.DepthEmpty || depth == svn.DepthFiles || depth == svn.DepthImmediates && name != "."
}

func (m *mergeDriver) loadMergeinfo(ctx context.Context, c *Client, p *mergePath, name, local string, info *wc.Info) error {
	wcInfo, err := c.WorkingCopyMergeinfo(ctx, local, mergeinfo.InheritanceInherited)
	if err != nil {
		return err
	}
	// Record-only drives do not materialize inherited mergeinfo (merge.c:5111).
	if !p.explicit && (p.switched || m.options.RecordOnly || m.cousin != nil) {
		wcInfo.Inherited = false
		wcInfo.Mergeinfo = make(mergeinfo.Mergeinfo)
	}
	p.current, p.inherited = wcInfo.Mergeinfo, wcInfo.Inherited
	// An excluded child only blocks inheritance if this merge skips it (issue 4056).
	if p.excludedChild && m.touched["/"+name] {
		p.inheritable = false
	}
	if !m.single || m.options.RecordOnly {
		p.remaining = p.recordable
		return nil
	}
	lo := min(m.start, m.end)
	key := path.Join(m.source, name)
	implicit, err := m.implicitHistory(ctx, c, local, info, p, name == ".", lo)
	if err != nil {
		return err
	}
	if m.start > m.end {
		// merge.c:filter_merged_revisions includes natural history on rollback.
		merged := mergeinfo.MergeRangelists(p.current[key], implicit[key])
		p.remaining = mergeinfo.IntersectRangelists(merged, p.recordable, false)
	} else {
		p.recordable = mergeinfo.RemoveRangelist(implicit[key], p.recordable, false)
		// merge.c:4678: children of non-inheritable paths have their own ranges.
		p.remaining = mergeinfo.RemoveRangelist(p.current[key], p.recordable, false)
	}
	return nil
}

func (m *mergeDriver) implicitHistory(ctx context.Context, c *Client, local string, info *wc.Info, p *mergePath, root bool, lo svn.Revnum) (mergeinfo.Mergeinfo, error) {
	// A mixed-revision boundary can hide inherited mergeinfo at BASE.
	lookup := root && !p.explicit && !p.inherited && info.Path != m.db.RootPath()
	if info.Revision <= lo && !lookup || info.Schedule != wc.ScheduleNormal || info.Copied {
		return nil, nil
	}
	t, err := c.resolveTarget(ctx, local, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer t.close()
	if lookup {
		catalog, catalogErr := c.mergeinfoCatalog(ctx, t, false)
		if catalogErr != nil {
			return nil, catalogErr
		}
		p.current = catalog["."]
	}
	if info.Revision <= lo {
		return nil, nil
	}
	return branchHistory(ctx, t, lo)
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
	err := source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: max(m.start, m.end), End: min(m.start, m.end) + 1, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
		for _, change := range entry.ChangedPaths {
			if p := m.shallowParent(change); p != nil {
				p.inheritable = false
				p.operative = true
			}
		}
		return nil
	})
	return errctx.Wrap("log changes beyond merge depth", err)
}

func (m *mergeDriver) shallowParent(change svn.ChangedPath) *mergePath {
	rel, ok := svnpath.FspathIsChild(m.source, change.Path)
	if !ok || rel == "" {
		return nil
	}
	child, _, below := strings.Cut(rel, "/")
	name := "."
	if m.options.Depth == svn.DepthImmediates {
		if !below {
			return nil
		}
		name = child
	} else if m.options.Depth == svn.DepthFiles && !below && change.NodeKind != svn.NodeDir {
		return nil
	}
	return m.paths[name]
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
			if m.subtreeNeedsRevision(change.Path, entry.Revision) {
				operative = append(operative, mergeinfo.Range{Start: entry.Revision - 1, End: entry.Revision, Inheritable: true})
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return errctx.Wrap("log subtree merge gaps", err)
	}
	noop := mergeinfo.RemoveRangelist(operative, gaps, false)
	for _, p := range m.paths {
		p.remaining = mergeinfo.RemoveRangelist(noop, p.remaining, false)
	}
	return nil
}

func (m *mergeDriver) subtreeNeedsRevision(changed string, rev svn.Revnum) bool {
	rel, ok := svnpath.FspathIsChild(m.source, changed)
	if !ok {
		return false
	}
	for name := rel; name != "."; name = path.Dir(name) {
		if p := m.paths[name]; p != nil {
			return slices.ContainsFunc(p.remaining, func(r mergeinfo.Range) bool {
				return r.Start < rev && rev <= r.End
			})
		}
	}
	return false
}

// merge.c:adjust_deleted_subtree_ranges. Outside a child's lifetime
// its parent must drive the add or delete, including the boundary revision.
func (m *mergeDriver) fixDeletedSubtreeRanges(ctx context.Context, source *resolvedTarget, names []string) error {
	for _, name := range names {
		if name == "." {
			continue
		}
		p, child := m.paths[m.trackedParent(name)], m.paths[name]
		if p == nil || slices.Equal(p.remaining, child.remaining) && (!child.explicit || m.start >= m.end) {
			continue
		}
		if err := m.adjustSubtreeLifetime(ctx, source.session, path.Join(source.path, name), p, child); err != nil {
			return err
		}
	}
	return nil
}

func (m *mergeDriver) adjustSubtreeLifetime(ctx context.Context, session ra.Session, key string, parent, child *mergePath) error {
	lo, hi := min(m.start, m.end), max(m.start, m.end)
	kind, err := session.CheckPath(ctx, key, hi)
	if err != nil {
		return errctx.Wrap("check subtree at younger revision", err)
	}
	if kind != svn.NodeNone {
		start := lo
		err = session.GetLocationSegments(ctx, key, hi, hi, lo, func(seg ra.LocationSegment) error {
			if seg.RangeEnd == hi {
				start = seg.RangeStart
			}
			return nil
		})
		if err != nil {
			return errctx.Wrap("trace subtree creation revision", err)
		}
		m.applySubtreeLifetime(parent, child, start, hi)
		return nil
	}
	kind, err = session.CheckPath(ctx, key, lo)
	if err != nil {
		return errctx.Wrap("check subtree at older revision", err)
	}
	if kind == svn.NodeNone {
		child.remaining = parent.remaining
		return nil
	}
	deleted, err := session.GetDeletedRev(ctx, key, lo, hi)
	if err != nil {
		return errctx.Wrap("find subtree deletion revision", err)
	}
	if !deleted.IsValid() {
		return nil
	}
	m.applySubtreeLifetime(parent, child, lo, deleted-1)
	return nil
}

func (m *mergeDriver) applySubtreeLifetime(parent, child *mergePath, start, end svn.Revnum) {
	lo, hi := min(m.start, m.end), max(m.start, m.end)
	if start > lo {
		child.created = start
	}
	if m.start < m.end && start > lo {
		child.recordable = mergeinfo.IntersectRangelists(child.recordable, mergeinfo.Rangelist{{Start: start - 1, End: hi, Inheritable: true}}, false)
	}
	if start == lo && end == hi {
		return
	}
	var lifetime mergeinfo.Rangelist
	if start < end {
		lifetime = mergeinfo.Rangelist{{Start: start, End: end, Inheritable: true}}
	}
	child.remaining = mergeinfo.MergeRangelists(mergeinfo.IntersectRangelists(child.remaining, lifetime, false), mergeinfo.RemoveRangelist(lifetime, parent.remaining, false))
}

type mergeReport struct {
	track                   bool
	younger                 *resolvedTarget
	names                   []string
	bounds                  []svn.Revnum
	ends                    map[svn.Revnum]bool
	sourceStart, rangeStart svn.Revnum
}

// Split the report only where a subtree's eligibility changes. Each delta
// must be based on the left endpoint of its own outstanding interval.
func (m *mergeDriver) drive(ctx context.Context, c *Client, a, b *resolvedTarget, single bool) error {
	m.single = single
	target, err := m.checkTarget(ctx, b)
	if err != nil {
		return err
	}
	report := mergeReport{
		track:   !m.options.IgnoreAncestry && m.sameRepository && (single || m.cousin != nil),
		younger: b, bounds: []svn.Revnum{m.start, m.end}, ends: map[svn.Revnum]bool{m.end: true},
		sourceStart: m.start, rangeStart: svn.InvalidRevnum,
	}
	if report.track {
		if m.cousin == nil && m.start > m.end {
			report.younger = a
		}
		if err := m.prepareReport(ctx, c, target, &report); err != nil {
			return err
		}
	}
	return m.runReport(ctx, c, a, b, &report)
}

func (m *mergeDriver) runReport(ctx context.Context, c *Client, a, b *resolvedTarget, report *mergeReport) error {
	m.added = map[string]bool{}
	m.deleted = map[string]bool{}
	attempted := false
	for i := 1; i < len(report.bounds); i++ {
		m.start, m.end = report.bounds[i-1], report.bounds[i]
		if report.track && !slices.ContainsFunc(report.names, m.eligible) {
			continue
		}
		attempted = true
		m.beginRange(report, i)
		if err := m.driveInterval(ctx, c, a, b, report); err != nil {
			return err
		}
		if err := m.finishRange(ctx, c, report, i); err != nil {
			return err
		}
	}
	if !report.sourceStart.IsValid() || !attempted && report.sourceStart > m.end {
		return nil
	}
	m.end = report.bounds[len(report.bounds)-1]
	if err := m.recordRange(ctx, c, report.names, report.sourceStart); err != nil {
		return err
	}
	for _, n := range m.resolved {
		m.options.Notify(n)
	}
	return nil
}

func (m *mergeDriver) checkTarget(ctx context.Context, b *resolvedTarget) (*wc.Info, error) {
	target, err := m.db.Info(ctx, m.root)
	if err != nil {
		return nil, errctx.Wrap("read merge target metadata", err)
	}
	stat, err := os.Lstat(m.root)
	if err != nil {
		return nil, errctx.Wrap("inspect merge target on disk", err)
	}
	if stat.IsDir() != (target.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return nil, svn.ErrClientNotReadyToMerge
	}
	m.sameRepository = target.RepositoryRoot == b.repositoryRoot
	if !m.sameRepository && m.options.Warn != nil {
		id, err := b.session.UUID(ctx)
		if err != nil {
			return nil, errctx.Wrap("check foreign repository UUID", err)
		}
		if id == target.RepositoryUUID {
			m.options.Warn(svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("The locations '%s' and '%s' point to repositories with the same repository UUID using different repository root URLs ('%s' and '%s')", b.url, target.Path, b.repositoryRoot, target.RepositoryRoot)))
		}
	}
	return target, nil
}

func (m *mergeDriver) prepareReport(ctx context.Context, c *Client, target *wc.Info, report *mergeReport) error {
	younger := report.younger
	rel, ok := svnpath.URISkipAncestor(younger.repositoryRoot, younger.url)
	if !ok {
		return svn.ErrRAIllegalURL
	}
	m.source = "/" + rel
	names, err := m.collect(ctx, c, target)
	if err != nil {
		return err
	}
	report.names = names
	if !m.single {
		return nil
	}
	if target.Kind == svn.NodeDir {
		if err := m.shallowRanges(ctx, younger); err != nil {
			return err
		}
	}
	report.sourceStart = m.firstRemainingRevision()
	if m.start < m.end {
		if err := m.removeNoopSubtreeRanges(ctx, younger); err != nil {
			return err
		}
	}
	if err := m.fixDeletedSubtreeRanges(ctx, younger, names); err != nil {
		return err
	}
	m.splitReport(report)
	return nil
}

func (m *mergeDriver) firstRemainingRevision() svn.Revnum {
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
		return first
	}
	return m.start
}

func (m *mergeDriver) splitReport(report *mergeReport) {
	for _, p := range m.paths {
		for _, r := range p.remaining {
			report.bounds = append(report.bounds, r.Start, r.End)
			start, end := r.Start, r.End
			if m.start > m.end {
				start, end = end, start
			}
			if p == m.paths["."] {
				report.ends[start] = true
			}
			report.ends[end] = true
		}
	}
	slices.Sort(report.bounds)
	report.bounds = slices.Compact(report.bounds)
	if m.start > m.end {
		slices.Reverse(report.bounds)
	}
}

func (m *mergeDriver) beginRange(report *mergeReport, i int) {
	if !report.sourceStart.IsValid() {
		report.sourceStart = m.start
	}
	if report.rangeStart.IsValid() {
		return
	}
	report.rangeStart = m.start
	m.began = false
	m.driveStart = m.start
	for _, end := range report.bounds[i:] {
		if report.ends[end] {
			m.driveEnd = end
			break
		}
	}
}

func (m *mergeDriver) driveInterval(ctx context.Context, c *Client, a, b *resolvedTarget, report *mergeReport) error {
	if !m.options.RecordOnly || report.track {
		var err error
		if len(report.bounds) > 2 {
			err = m.interval(ctx, c, report.younger, min(a.revision, b.revision))
		} else {
			err = driveRepositoryDiff(ctx, a, b, nil, DiffOptions{Depth: m.options.Depth}, nil, m)
		}
		if err != nil {
			return err
		}
	}
	for _, d := range m.pendingDeletes {
		m.emit(d)
	}
	m.pendingDeletes = nil
	return nil
}

func (m *mergeDriver) finishRange(ctx context.Context, c *Client, report *mergeReport, i int) error {
	// merge.c:6006,9630. A subtree start splits our reports, not Apache's range.
	if !report.ends[m.end] {
		return nil
	}
	if (m.conflicted || len(m.resolved) > 0) && (m.moreRanges || i+1 < len(report.bounds)) {
		if err := m.recordRange(ctx, c, report.names, report.sourceStart); err != nil {
			return err
		}
		if m.conflicted {
			return errctx.Wrap("stop merge at conflict", svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("One or more conflicts were produced while merging r%d:%d into\n'%s' --\nresolve all conflicts and rerun the merge to apply the remaining\nunmerged revisions", report.rangeStart, m.end, m.root)))
		}
		for _, n := range m.resolved {
			m.options.Notify(n)
		}
		m.resolved = nil
		report.sourceStart = svn.InvalidRevnum
	}
	report.rangeStart = svn.InvalidRevnum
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
	if p == nil {
		return
	}
	if name == "." && !now {
		p.current = make(mergeinfo.Mergeinfo)
	} else {
		p.removed = !now
	}
}

// merge.c:9685 records once per source, not once per editor drive.
func (m *mergeDriver) recordRange(ctx context.Context, c *Client, names []string, start svn.Revnum) error {
	if m.options.DryRun || len(names) == 0 {
		return nil
	}
	m.start = start
	names, err := m.snapshotNewMergeinfo(ctx, c, names)
	if err != nil {
		return err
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

func (m *mergeDriver) snapshotNewMergeinfo(ctx context.Context, c *Client, names []string) ([]string, error) {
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
		inherited, err := m.preMergeInheritance(ctx, c, name)
		if err != nil {
			return nil, err
		}
		p := m.paths[name]
		if p == nil {
			p = &mergePath{recordable: m.paths["."].recordable, inheritable: true, touched: true}
			m.paths[name] = p
			names = append(names, name)
		}
		p.current, p.explicit = inherited, false
		if history, ok := m.addedHistory[name]; ok {
			p.recordable = history
			p.inheritable = true
			p.removed = false
		}
	}
	return names, nil
}

func (m *mergeDriver) preMergeInheritance(ctx context.Context, c *Client, name string) (mergeinfo.Mergeinfo, error) {
	// Inherit from the pre-merge tree, not another newly added directory.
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

func (m *mergeDriver) elidePath(ctx context.Context, c *Client, local string) error {
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return errctx.Wrap("read mergeinfo for elision", err)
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
	start, r, err := m.rangesToRecord(ctx, name, key)
	if err != nil || len(r) == 0 {
		return err
	}
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return errctx.Wrap("read mergeinfo before recording", err)
	}
	if err := m.applyIncomingMergeinfo(name, info, p); err != nil {
		return err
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
	state := m.mergeinfoState(name, info, old)
	if err := m.beginRecording(ctx, c, name, local); err != nil {
		return err
	}
	data := []byte(value)
	if err := m.db.SetProperty(ctx, local, props.Mergeinfo, data, false); err != nil {
		return errctx.Wrap("record mergeinfo", err)
	}
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: state})
	if name == "." || m.added[name] || m.cousin != nil {
		return nil
	}
	return m.elide(ctx, c, info, value)
}

func (m *mergeDriver) beginRecording(ctx context.Context, c *Client, name, local string) error {
	if !m.added[name] && (name == "." || m.cousin == nil) {
		m.header(notify.ActionMergeRecordBegin, local)
	}
	if name == "." {
		return m.preserveSkippedMergeinfo(ctx, c)
	}
	return nil
}

func (m *mergeDriver) rangesToRecord(ctx context.Context, name, key string) (svn.Revnum, mergeinfo.Rangelist, error) {
	p := m.paths[name]
	start := m.start
	recordable := p.recordable
	if m.cousin != nil {
		start = m.cousin.Ancestor
		var err error
		recordable, err = m.cousinRanges(ctx, name, key, start)
		if err != nil {
			return svn.InvalidRevnum, nil, err
		}
	}
	r := mergeinfo.IntersectRangelists(recordable, mergeinfo.Rangelist{{Start: max(m.gapEnd, min(start, m.end)), End: max(start, m.end), Inheritable: true}}, false)
	for i := range r {
		r[i].Inheritable = p.inheritable
	}
	return start, r, nil
}

func (m *mergeDriver) cousinRanges(ctx context.Context, name, key string, start svn.Revnum) (mergeinfo.Rangelist, error) {
	recordable := m.cousin.sourceHistory[m.source]
	if name != "." && !m.added[name] {
		var history mergeinfo.Rangelist
		err := m.base.GetLocationSegments(ctx, strings.TrimPrefix(key, "/"), m.end, m.end, start, func(seg ra.LocationSegment) error {
			if "/"+strings.TrimPrefix(seg.Path, "/") == key {
				history = append(history, mergeinfo.Range{Start: seg.RangeStart - 1, End: seg.RangeEnd, Inheritable: true})
			}
			return nil
		})
		if err != nil && !errors.Is(err, svn.ErrFSNotFound) {
			return nil, errctx.Wrap("trace cousin subtree history", err)
		}
		recordable = mergeinfo.IntersectRangelists(recordable, history, false)
	}
	if history, added := m.addedHistory[name]; added {
		recordable = mergeinfo.IntersectRangelists(recordable, history, false)
	}
	return recordable, nil
}

func (m *mergeDriver) applyIncomingMergeinfo(name string, info *wc.Info, p *mergePath) error {
	incoming, ok := info.WorkingProperties[props.Mergeinfo]
	if !ok {
		return nil
	}
	parsed, err := mergeinfo.Parse(string(incoming))
	if err != nil {
		return errctx.Wrap("parse incoming mergeinfo", err)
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
	return nil
}

func (m *mergeDriver) mergeinfoState(name string, info *wc.Info, old string) byte {
	working, explicit := info.WorkingProperties[props.Mergeinfo]
	state := byte('U')
	base, pristine := info.BaseProperties[props.Mergeinfo]
	parent := m.paths[path.Dir(name)]
	if m.added[name] {
		if explicit && old != string(working) {
			state = 'G'
		}
	} else if pristine != explicit || !bytes.Equal(base, working) || !explicit && (m.paths[name].inherited || old != "" || name != "." && parent != nil && parent.nonInheritable) {
		state = 'G'
	}
	return state
}

func (m *mergeDriver) preserveSkippedMergeinfo(ctx context.Context, c *Client) error {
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
			return errctx.Wrap("read skipped merge path", err)
		}
		if _, explicit := node.WorkingProperties[props.Mergeinfo]; explicit || node.Presence != wc.PresenceNormal {
			continue
		}
		mi, err := c.WorkingCopyMergeinfo(ctx, skipped, mergeinfo.InheritanceInherited)
		if err != nil {
			return err
		}
		if err := m.db.SetProperty(ctx, skipped, props.Mergeinfo, []byte(mergeinfo.String(mi.Mergeinfo)), false); err != nil {
			return errctx.Wrap("preserve skipped path mergeinfo", err)
		}
		m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: skipped, PropertyState: 'U'})
	}
	return nil
}

func (m *mergeDriver) elide(ctx context.Context, c *Client, info *wc.Info, value string) error {
	local := info.Path
	parent, err := c.WorkingCopyMergeinfo(ctx, local, mergeinfo.InheritanceNearestAncestor)
	if err != nil {
		return err
	}
	if !parent.Inherited {
		boundary, boundaryErr := m.inheritanceBoundary(local)
		if boundaryErr != nil || !boundary {
			return boundaryErr
		}
	}
	// At a WC inheritance boundary, check the target's repository parent.
	if !parent.Inherited && info.OperationDepth == 0 {
		t, err := c.resolveTarget(ctx, local, InfoOptions{})
		if err != nil {
			return err
		}
		defer t.close()
		entries, err := t.session.GetMergeinfo(ctx, []string{t.path}, t.revision, mergeinfo.InheritanceNearestAncestor, false)
		if err != nil {
			return errctx.Wrap("read repository parent mergeinfo", err)
		}
		for _, inherited := range entries {
			parent.Mergeinfo = inherited
		}
	}
	if value != mergeinfo.String(mergeinfo.InheritableMergeinfo(parent.Mergeinfo)) {
		return nil
	}
	if err := m.db.SetProperty(ctx, local, props.Mergeinfo, nil, false); err != nil {
		return errctx.Wrap("elide inherited mergeinfo", err)
	}
	m.options.Notify(notify.Notify{Action: notify.ActionMergeElide, Path: local})
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: 'U'})
	return nil
}

func (m *mergeDriver) inheritanceBoundary(local string) (bool, error) {
	root, err := filepath.Abs(m.root)
	if err != nil {
		return false, errctx.Wrap("make merge root absolute", err)
	}
	rel, err := filepath.Rel(root, local)
	if err != nil {
		return false, errctx.Wrap("locate mergeinfo inheritance boundary", err)
	}
	p := m.paths[filepath.ToSlash(rel)]
	return local == root || p != nil && p.switched, nil
}
