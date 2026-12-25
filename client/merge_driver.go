package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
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
	conflicted, moreRanges   bool
	cousin                   *automaticMerge
	base                     ra.Session
	left, right              mergeSourceVersion
	db                       *wc.Database
	options                  MergeOptions
	root, source             string
	start, end, gapEnd       svn.Revnum
	pendingDeletes, resolved []notify.Notify
	pendingDeleteIdx         map[string]int
	newMergeinfo             []string
	addedHistory             map[string]mergeinfo.Rangelist
	paths                    map[string]*mergePath
	blocked                  map[string]string
	added, deleted           map[string]bool
	dryContents              map[string][]byte
	redirects                map[string]string
	touched                  map[string]bool
	single, sameRepository   bool
	lastHeader               string
	wholeFile                map[string]bool                // binary conflicts that the accept option cannot resolve by hunks
	ownHistory               map[string]mergeinfo.Mergeinfo // cached branchHistory per anchor/switched path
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
	implicit                                                    mergeinfo.Rangelist // natural history
	children, operative, removed, nonInheritable, excludedChild bool
	missingChild                                                bool
	inheritable, switched, touched, explicit, inherited         bool
}

func (m *mergeDriver) header(action notify.Action, local string, start, end svn.Revnum) {
	n := notify.Notify{Action: action, Path: local, Revision: end}
	if m.single {
		n.MergeRange = &svn.RevisionRange{Start: numericRevision(max(start, m.gapEnd)), End: numericRevision(max(end, m.gapEnd))}
	}
	m.options.Notify(n)
}

func (m *mergeDriver) notify(n notify.Notify) {
	m.trackConflictNotification(n)
	m.markTouchedPath(n.Path)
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

func (m *mergeDriver) trackConflictNotification(n notify.Notify) {
	if n.Action == notify.ActionTreeConflict {
		if m.options.Accept == wc.ConflictPostpone || m.options.DryRun {
			m.conflicted = true
		} else {
			m.resolved = append(m.resolved, notify.Notify{Action: notify.ActionResolved, Path: n.Path, Kind: n.Kind})
		}
		return
	}
	if n.Action != notify.ActionUpdateUpdate || (n.ContentState != 'C' && n.PropertyState != 'C') {
		return
	}
	if m.options.Accept == wc.ConflictPostpone {
		m.conflicted = true
	} else if !m.options.DryRun {
		nResolved := n
		nResolved.Action = notify.ActionResolved
		m.resolved = append(m.resolved, nResolved)
	}
}

func (m *mergeDriver) markTouchedPath(localPath string) {
	if len(m.paths) <= 1 && m.touched == nil {
		return
	}
	rel, err := filepath.Rel(m.root, localPath)
	if err != nil {
		return
	}
	if root := m.paths["."]; root != nil {
		root.touched = true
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
	m.emitMergeHeader(n)
	m.options.Notify(n)
}

// merge.c:notify_merge_begin. Each path that got its own ranges has its own header.
func (m *mergeDriver) emitMergeHeader(n notify.Notify) {
	action := notify.ActionMergeBegin
	if !m.sameRepository {
		action = notify.ActionForeignMergeBegin
	}
	name, start, end := ".", m.start, m.end
	if m.single && m.paths != nil {
		rel, err := filepath.Rel(m.root, n.Path)
		if err != nil {
			return
		}
		name, start, end = m.mergedRange(filepath.ToSlash(rel), n.Action != notify.ActionUpdateDelete)
	}
	if m.lastHeader == name {
		return
	}
	m.lastHeader = name
	if start.IsValid() {
		m.header(action, mergeLocalPath(m.root, name), start, end)
	}
}

// merge.c:find_nearest_ancestor_with_intersecting_ranges. It returns the path whose merge
// changes name, and the range that is merged there.
func (m *mergeDriver) mergedRange(name string, own bool) (string, svn.Revnum, svn.Revnum) {
	found, start, end := ".", svn.InvalidRevnum, svn.InvalidRevnum
	var nearest *mergePath
	for ; ; name = path.Dir(name) {
		p := m.paths[name]
		if p != nil && !p.removed && (own || name == ".") {
			first, last, ok := p.next(m.start > m.end)
			switch {
			case nearest == nil:
				nearest, found = p, name
				if !ok {
					return found, start, end
				}
				start, end = first, last
			case ok && min(first, last) < max(start, end) && min(start, end) < max(first, last):
				found = name
				if m.start > m.end {
					start, end = max(start, first), min(end, last)
				} else {
					start, end = min(start, first), max(end, last)
				}
			}
		}
		if name == "." {
			return found, start, end
		}
		own = true
	}
}

// next returns the first range that is still to be merged.
func (p *mergePath) next(reverse bool) (svn.Revnum, svn.Revnum, bool) {
	switch n := len(p.remaining); {
	case n == 0:
		return svn.InvalidRevnum, svn.InvalidRevnum, false
	case reverse:
		return p.remaining[n-1].End, p.remaining[n-1].Start, true
	default:
		return p.remaining[0].Start, p.remaining[0].End, true
	}
}

func (m *mergeDriver) skip(name string, state byte) error {
	// An unversioned obstruction has no mergeinfo inheritance to override.
	if state != '~' {
		m.markParentNonInheritable(name)
	}
	m.blocked[name] = "skip"
	m.notify(notify.Notify{Action: notify.ActionSkip, ContentState: state, Path: mergeLocalPath(m.root, name)})
	return nil
}

func (m *mergeDriver) markParentNonInheritable(name string) {
	for parent := path.Dir(name); ; parent = path.Dir(parent) {
		if p := m.paths[parent]; p != nil {
			p.inheritable = false
			if m.touched != nil && p.excludedChild {
				m.touched["/"+parent] = true
			}
			return
		}
		if parent == "." {
			return
		}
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
		if p := m.paths[name]; nearest == nil && p != nil && !p.removed {
			nearest = p
		}
		if name == "." {
			break
		}
	}
	if nearest == nil || !m.single {
		return true
	}
	start, _, ok := nearest.next(m.start > m.end)
	return ok && (start < m.end) == (m.start < m.end) && start != m.end
}

// merge.c:6478,7470. Snapshot inherited ranges before writing any parent.
func (m *mergeDriver) collect(ctx context.Context, c *Client, target *wc.Info) ([]string, error) {
	m.paths = make(map[string]*mergePath)
	nodes, switchedParents, excludedParents, err := m.scanSubtreeStatus(ctx, target)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range nodes {
		name, p, err := m.collectNode(ctx, c, target, s, switchedParents, excludedParents)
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

func (m *mergeDriver) scanSubtreeStatus(ctx context.Context, target *wc.Info) ([]*wc.Status, map[string]bool, map[string]bool, error) {
	var nodes []*wc.Status
	var missing []string
	missingDirs := make(map[string]bool)
	switchedParents := make(map[string]bool)
	excludedParents := make(map[string]bool)
	err := m.db.Status(ctx, m.root, wc.StatusOptions{Depth: m.options.Depth, Verbose: true, Excluded: func(local string) {
		excludedParents[filepath.Dir(local)] = true
	}}, func(s *wc.Status) error {
		if skipMergeStatus(s) {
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
		return nil, nil, nil, err
	}
	if len(missing) > 0 {
		return nil, nil, nil, svn.NewError(svn.ErrClientNotReadyToMerge, "Merge tracking not allowed with missing subtrees; try restoring these items first:\n"+strings.Join(missing, "\n"))
	}
	return nodes, switchedParents, excludedParents, nil
}

func skipMergeStatus(s *wc.Status) bool {
	return s.FileExternal || s.NodeStatus == wc.StatusExternal || s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored || s.NodeStatus == wc.StatusDeleted
}

func (m *mergeDriver) collectNode(ctx context.Context, c *Client, target *wc.Info, s *wc.Status, switchedParents, excludedParents map[string]bool) (string, *mergePath, error) {
	rel, err := filepath.Rel(target.Path, s.Path)
	if err != nil {
		return "", nil, fmt.Errorf("relative merge subtree path: %w", err)
	}
	name := filepath.ToSlash(rel)
	limited := s.Kind == svn.NodeDir && (m.options.Depth == svn.DepthEmpty || m.options.Depth == svn.DepthFiles || m.options.Depth == svn.DepthImmediates && name != ".")
	parent := m.paths[path.Dir(name)]
	child := parent != nil && parent.children || switchedParents[filepath.Dir(s.Path)] || switchedParents[s.Path] || excludedParents[s.Path] || excludedParents[filepath.Dir(s.Path)]
	if !child && name != "." && s.Kind != svn.NodeDir && !s.Switched && !s.HasProperties && !limited && m.options.Depth != svn.DepthFiles {
		return "", nil, nil
	}
	info, err := m.db.Info(ctx, s.Path)
	if err != nil {
		return "", nil, err
	}
	sparse := s.Kind == svn.NodeDir && (info.Depth == svn.DepthEmpty || info.Depth == svn.DepthFiles)
	limited = limited || sparse
	_, explicit := info.WorkingProperties[props.Mergeinfo]
	if !child && name != "." && !s.Switched && !explicit && !limited && m.options.Depth != svn.DepthFiles {
		return "", nil, nil
	}
	p, err := m.buildMergePath(ctx, c, s, info, name, explicit, limited, sparse, excludedParents[s.Path])
	return name, p, err
}

func (m *mergeDriver) buildMergePath(ctx context.Context, c *Client, s *wc.Status, info *wc.Info, name string, explicit, limited, sparse, excludedChild bool) (*mergePath, error) {
	wcInfo, err := c.WorkingCopyMergeinfo(ctx, s.Path, mergeinfo.InheritanceInherited)
	if err != nil {
		return nil, err
	}
	// Record-only drives do not materialize inherited mergeinfo (merge.c:5111).
	if !explicit && (s.Switched || m.options.RecordOnly || m.cousin != nil) {
		wcInfo.Inherited = false
		wcInfo.Mergeinfo = make(mergeinfo.Mergeinfo)
	}
	p := &mergePath{
		current: wcInfo.Mergeinfo, inherited: wcInfo.Inherited, touched: m.touched[name],
		explicit: explicit, inheritable: !limited || sparse && m.options.Depth == svn.DepthInfinity && !m.options.RecordOnly,
		switched: s.Switched, excludedChild: excludedChild,
		nonInheritable: explicit && strings.Contains(string(info.WorkingProperties[props.Mergeinfo]), "*"),
	}
	p.children = sparse || p.nonInheritable
	p.missingChild = sparse || excludedChild
	// An excluded child only blocks inheritance if this merge skips it (issue 4056).
	if p.excludedChild && m.touched["/"+name] {
		p.inheritable = false
	}
	p.recordable = mergeinfo.Rangelist{{Start: min(m.start, m.end), End: max(m.start, m.end), Inheritable: true}}
	if !m.single || m.options.RecordOnly {
		p.remaining = p.recordable
		if m.single {
			p.implicit, err = m.naturalHistory(ctx, c, s.Path, info, name, false, p)
			p.recordable = mergeinfo.RemoveRangelist(p.implicit, p.recordable, false)
		}
		return p, err
	}
	return p, m.computeSingleSourceRemaining(ctx, c, s.Path, info, name, explicit, wcInfo.Inherited, p)
}

// naturalHistory returns the ranges of the source that are in the history of the node itself.
func (m *mergeDriver) naturalHistory(ctx context.Context, c *Client, localPath string, info *wc.Info, name string, lookup bool, p *mergePath) (mergeinfo.Rangelist, error) {
	if name != "." && !p.switched {
		// merge.c:inherit_implicit_mergeinfo_from_parent.
		if parent := m.nearestPath(path.Dir(name)); parent != nil {
			return parent.implicit, nil
		}
		return nil, nil
	}
	lo := min(m.start, m.end)
	if info.Revision <= lo && !lookup || info.Schedule != wc.ScheduleNormal || info.Copied {
		return nil, nil
	}
	return m.loadImplicitHistory(ctx, c, localPath, info, path.Join(m.source, name), lo, lookup, p)
}

// nearestPath returns the closest path with own ranges at or above name. The target has them.
func (m *mergeDriver) nearestPath(name string) *mergePath {
	for m.paths[name] == nil && name != "." {
		name = path.Dir(name)
	}
	return m.paths[name]
}

func (m *mergeDriver) computeSingleSourceRemaining(ctx context.Context, c *Client, localPath string, info *wc.Info, name string, explicit, inherited bool, p *mergePath) error {
	key := path.Join(m.source, name)
	// A mixed-revision boundary can hide inherited mergeinfo at BASE.
	lookup := name == "." && !explicit && !inherited && info.Path != m.db.RootPath()
	implicit, err := m.naturalHistory(ctx, c, localPath, info, name, lookup, p)
	if err != nil {
		return err
	}
	p.implicit = implicit
	if m.start > m.end {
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

func (m *mergeDriver) loadImplicitHistory(ctx context.Context, c *Client, localPath string, info *wc.Info, key string, lo svn.Revnum, lookup bool, p *mergePath) (mergeinfo.Rangelist, error) {
	t, err := c.resolveTarget(ctx, localPath, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer t.close()
	if lookup {
		catalog, catErr := c.mergeinfoCatalog(ctx, t, false)
		if catErr != nil {
			return nil, catErr
		}
		p.current = catalog["."]
		if p.current == nil {
			p.current = make(mergeinfo.Mergeinfo)
		}
	}
	if info.Revision <= lo {
		return nil, nil
	}
	history, err := branchHistory(ctx, t, lo)
	if err != nil {
		return nil, err
	}
	return history[key], nil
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
	if m.start > m.end || m.options.RecordOnly {
		return nil
	}
	return source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: max(m.start, m.end), End: min(m.start, m.end) + 1, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
		m.markShallowChanges(entry.ChangedPaths, depth)
		return nil
	})
}

func (m *mergeDriver) markShallowChanges(changes []svn.ChangedPath, depth svn.Depth) {
	for _, change := range changes {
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
		if m.isSubtreeRevisionOperative(entry) {
			operative = append(operative, mergeinfo.Range{Start: entry.Revision - 1, End: entry.Revision, Inheritable: true})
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

func (m *mergeDriver) isSubtreeRevisionOperative(entry *svn.LogEntry) bool {
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathIsChild(m.source, change.Path)
		if ok && m.nearestPathCovers(rel, entry.Revision) {
			return true
		}
	}
	return false
}

func (m *mergeDriver) nearestPathCovers(rel string, rev svn.Revnum) bool {
	for name := rel; name != "."; name = path.Dir(name) {
		p := m.paths[name]
		if p == nil {
			continue
		}
		return slices.ContainsFunc(p.remaining, func(r mergeinfo.Range) bool {
			return r.Start < rev && rev <= r.End
		})
	}
	return false
}

// merge.c:adjust_deleted_subtree_ranges. Outside a child's lifetime
// its parent must drive the add or delete, including the boundary revision.
func (m *mergeDriver) fixDeletedSubtreeRanges(ctx context.Context, source *resolvedTarget, names []string) error {
	lo, hi := min(m.start, m.end), max(m.start, m.end)
	for _, name := range names {
		if name == "." {
			continue
		}
		if err := m.fixDeletedSubtree(ctx, source, name, lo, hi); err != nil {
			return err
		}
	}
	return nil
}

func (m *mergeDriver) fixDeletedSubtree(ctx context.Context, source *resolvedTarget, name string, lo, hi svn.Revnum) error {
	parent := path.Dir(name)
	for m.paths[parent] == nil && parent != "." {
		parent = path.Dir(parent)
	}
	p, child := m.paths[parent], m.paths[name]
	if p == nil || slices.Equal(p.remaining, child.remaining) {
		return nil
	}
	start, end, absent, err := subtreeLifetime(ctx, source, path.Join(source.path, name), lo, hi)
	if err != nil {
		return err
	}
	if absent {
		child.remaining = p.remaining
		return nil
	}
	if start == lo && end == hi {
		return nil
	}
	var lifetime mergeinfo.Rangelist
	if start < end {
		lifetime = mergeinfo.Rangelist{{Start: start, End: end, Inheritable: true}}
	}
	child.remaining = mergeinfo.MergeRangelists(mergeinfo.IntersectRangelists(child.remaining, lifetime, false), mergeinfo.RemoveRangelist(lifetime, p.remaining, false))
	return nil
}

func subtreeLifetime(ctx context.Context, source *resolvedTarget, key string, lo, hi svn.Revnum) (svn.Revnum, svn.Revnum, bool, error) {
	kind, err := source.session.CheckPath(ctx, key, hi)
	if err != nil {
		return 0, 0, false, err
	}
	if kind == svn.NodeNone {
		return deletedSubtreeLifetime(ctx, source, key, lo, hi)
	}
	start := lo
	err = source.session.GetLocationSegments(ctx, key, hi, hi, lo, func(seg ra.LocationSegment) error {
		if seg.RangeEnd == hi {
			start = seg.RangeStart
		}
		return nil
	})
	return start, hi, false, err
}

func deletedSubtreeLifetime(ctx context.Context, source *resolvedTarget, key string, lo, hi svn.Revnum) (svn.Revnum, svn.Revnum, bool, error) {
	kind, err := source.session.CheckPath(ctx, key, lo)
	if err != nil {
		return 0, 0, false, err
	}
	if kind == svn.NodeNone {
		return lo, hi, true, nil
	}
	deleted, err := source.session.GetDeletedRev(ctx, key, lo, hi)
	if err != nil {
		return 0, 0, false, err
	}
	if !deleted.IsValid() {
		return lo, hi, false, nil
	}
	return lo, deleted - 1, false, nil
}

// Split the report only where a subtree's eligibility changes. Each delta
// must be based on the left endpoint of its own outstanding interval.
func (m *mergeDriver) drive(ctx context.Context, c *Client, a, b *resolvedTarget, single bool) error {
	m.single = single
	target, err := m.validateDriveTarget(ctx, b)
	if err != nil {
		return err
	}
	if m.options.RecordOnly && !m.sameRepository {
		return svn.NewError(svn.ErrIncorrectParams, "Merge from foreign repository is not compatible with mergeinfo modification")
	}
	plan, err := m.prepareDrivePlan(ctx, c, target, a, b, single)
	if err != nil {
		return err
	}
	if m.options.RecordOnly && m.options.DryRun {
		return nil // nothing to show
	}
	return m.runDrivePlan(ctx, c, a, b, plan)
}

func (m *mergeDriver) validateDriveTarget(ctx context.Context, b *resolvedTarget) (*wc.Info, error) {
	target, err := m.db.Info(ctx, m.root)
	if err != nil {
		return nil, err
	}
	stat, err := os.Lstat(m.root)
	if err != nil {
		return nil, fmt.Errorf("stat merge target %s: %w", m.root, err)
	}
	if stat.IsDir() != (target.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return nil, svn.ErrClientNotReadyToMerge
	}
	m.sameRepository = target.RepositoryRoot == b.repositoryRoot
	if !m.sameRepository && m.options.Warn != nil {
		id, uuidErr := b.session.UUID(ctx)
		if uuidErr != nil {
			return nil, uuidErr
		}
		if id == target.RepositoryUUID {
			m.options.Warn(svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("The locations '%s' and '%s' point to repositories with the same repository UUID using different repository root URLs ('%s' and '%s')", b.url, target.Path, b.repositoryRoot, target.RepositoryRoot)))
		}
	}
	return target, nil
}

type mergeDrivePlan struct {
	track, file bool
	names       []string
	end         svn.Revnum
	sourceStart svn.Revnum
	sourceBegin svn.Revnum
	younger     *resolvedTarget
}

// checkFutureHistory rejects a reverse merge that does nothing because the working copy
// is older than the changes. merge.c:calculate_remaining_ranges.
func (m *mergeDriver) checkFutureHistory(ctx context.Context, plan *mergeDrivePlan) error {
	if !m.single || m.options.RecordOnly || m.start <= m.end {
		return nil
	}
	for _, name := range plan.names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(m.paths[name].remaining) > 0 {
			continue
		}
		info, err := m.db.Info(ctx, mergeLocalPath(m.root, name))
		if err != nil {
			return err
		}
		if info.Schedule == wc.ScheduleAdd || !info.Revision.IsValid() || info.Revision > m.end {
			continue
		}
		locations, err := plan.younger.session.GetLocations(ctx, path.Join(plan.younger.path, name), m.start, []svn.Revnum{info.Revision})
		if errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrClientUnrelatedResources) {
			continue
		}
		if err != nil {
			return err
		}
		if at, ok := locations[info.Revision]; ok && strings.TrimPrefix(at, "/") == info.RepositoryPath {
			return svn.NewError(svn.ErrClientMergeUpdateRequired, "Cannot reverse-merge a range from a path's own future history; try updating first")
		}
	}
	return nil
}

func (m *mergeDriver) prepareDrivePlan(ctx context.Context, c *Client, target *wc.Info, a, b *resolvedTarget, single bool) (*mergeDrivePlan, error) {
	plan := &mergeDrivePlan{
		track:       !m.options.IgnoreAncestry && m.sameRepository && (single || m.cousin != nil),
		file:        target.Kind == svn.NodeFile,
		end:         m.end,
		sourceStart: m.start,
		sourceBegin: m.start,
		younger:     b,
	}
	if !plan.track {
		return plan, nil
	}
	if m.cousin == nil && m.start > m.end {
		plan.younger = a
	}
	rel, ok := svnpath.URISkipAncestor(plan.younger.repositoryRoot, plan.younger.url)
	if !ok {
		return nil, svn.ErrRAIllegalURL
	}
	m.source = "/" + rel
	var err error
	plan.names, err = m.collect(ctx, c, target)
	if err != nil {
		return nil, err
	}
	if err = m.checkFutureHistory(ctx, plan); err != nil {
		return nil, err
	}
	// merge.c:do_file_merge records nothing if nothing remained.
	if single && target.Kind == svn.NodeFile && !m.options.RecordOnly && len(m.paths["."].remaining) == 0 {
		plan.names = nil
	}
	if single && target.Kind == svn.NodeDir {
		if err = m.shallowRanges(ctx, plan.younger); err != nil {
			return nil, err
		}
	}
	if single {
		if err = m.planSingleSourceBounds(ctx, plan); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func (m *mergeDriver) planSingleSourceBounds(ctx context.Context, plan *mergeDrivePlan) error {
	if first, _ := m.nextInterval(); first.IsValid() {
		plan.sourceStart = first
	}
	if m.start < m.end {
		if err := m.removeNoopSubtreeRanges(ctx, plan.younger); err != nil {
			return err
		}
	}
	return m.fixDeletedSubtreeRanges(ctx, plan.younger, plan.names)
}

// merge.c:get_most_inclusive_rev. nextInterval returns the first start and the first end of the
// ranges that the target and its subtrees still need.
func (m *mergeDriver) nextInterval() (svn.Revnum, svn.Revnum) {
	reverse := m.start > m.end
	start, end := svn.InvalidRevnum, svn.InvalidRevnum
	for _, p := range m.paths {
		first, last, ok := p.next(reverse)
		switch {
		case !ok || p.removed:
		case !start.IsValid():
			start, end = first, last
		case reverse:
			start, end = max(start, first), max(end, last)
		default:
			start, end = min(start, first), min(end, last)
		}
	}
	// Issue 3324: the target must not start later than the drive.
	root := m.paths["."]
	if root == nil {
		return start, end
	}
	first, _, ok := root.next(reverse)
	switch {
	case !ok || first == start:
		return start, end
	case reverse:
		return start, max(end, first)
	default:
		return start, min(end, first)
	}
}

// sliceRanges makes every first range that begins before end stop there.
func (m *mergeDriver) sliceRanges(end svn.Revnum) {
	for _, p := range m.paths {
		for i, r := range p.remaining {
			if r.Start < end && end < r.End {
				left, right := r, r
				left.End, right.Start = end, end
				p.remaining = slices.Concat(p.remaining[:i], mergeinfo.Rangelist{left, right}, p.remaining[i+1:])
				break
			}
		}
	}
}

func (m *mergeDriver) dropRanges() {
	reverse := m.start > m.end
	for _, p := range m.paths {
		if _, end, ok := p.next(reverse); !ok || end != m.end {
			continue
		}
		if reverse {
			p.remaining = p.remaining[:len(p.remaining)-1]
		} else {
			p.remaining = p.remaining[1:]
		}
	}
}

// merge.c:do_mergeinfo_aware_dir_merge. One drive merges the first range of every path.
func (m *mergeDriver) runDrivePlan(ctx context.Context, c *Client, a, b *resolvedTarget, plan *mergeDrivePlan) error {
	m.added = map[string]bool{}
	m.deleted = map[string]bool{}
	start, end := m.start, m.end
	tracked := plan.track && m.single
	if tracked {
		start, end = m.nextInterval()
	}
	for start.IsValid() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !plan.sourceStart.IsValid() {
			plan.sourceStart = start
		}
		m.sliceRanges(end)
		m.start, m.end, m.lastHeader = start, end, ""
		if err := m.driveInterval(ctx, c, a, b, plan); err != nil {
			return err
		}
		m.flushPendingDeletes()
		if err := m.handleRangeEnd(ctx, c, plan, m.moreRanges || end != plan.end); err != nil {
			return err
		}
		m.start = start
		m.dropRanges()
		if !tracked {
			break
		}
		start, end = m.nextInterval()
	}
	if !plan.sourceStart.IsValid() {
		return nil
	}
	return m.finishDrive(ctx, c, plan)
}

// finishDrive records the merge and resolves the conflicts of the last range.
func (m *mergeDriver) finishDrive(ctx context.Context, c *Client, plan *mergeDrivePlan) error {
	m.end = plan.end
	if plan.younger != nil && len(plan.names) > 0 && !m.options.DryRun {
		// The sessions of the single ranges are closed by now.
		if err := plan.younger.session.Reparent(ctx, plan.younger.repositoryRoot); err != nil {
			return err
		}
		m.base = plan.younger.session
	}
	if m.cousin != nil {
		// merge.c:merge_cousins_and_supplement_mergeinfo records after the merge itself.
		if err := m.resolveConflicts(ctx); err != nil {
			return err
		}
	}
	if err := m.recordRange(ctx, c, plan.names, plan.sourceStart); err != nil {
		return err
	}
	if err := m.resolveConflicts(ctx); err != nil {
		return err
	}
	return m.elideTarget(ctx, c, plan)
}

func (m *mergeDriver) driveInterval(ctx context.Context, c *Client, a, b *resolvedTarget, plan *mergeDrivePlan) error {
	// merge.c:do_file_merge and merge_cousins_and_supplement_mergeinfo only record.
	if m.options.RecordOnly && (m.cousin != nil || plan.file) {
		return nil
	}
	if !m.single || m.start == plan.sourceBegin && m.end == plan.end {
		return driveRepositoryDiff(ctx, a, b, nil, DiffOptions{Depth: m.options.Depth}, nil, m)
	}
	return m.interval(ctx, c, plan.younger, min(a.revision, b.revision))
}

type reportedPath struct {
	name  string
	start svn.Revnum
}

// merge.c:drive_merge_report_editor. reportedPaths lists the target and the subtrees that need
// another range than their nearest parent. A path that needs nothing is reported up to date.
func (m *mergeDriver) reportedPaths(left, right svn.Revnum) []reportedPath {
	if !m.single || len(m.paths) == 0 {
		return []reportedPath{{"", left}}
	}
	reverse := m.start > m.end
	paths := []reportedPath{{"", m.reportedStart(m.paths["."], left, right)}}
	for name, p := range m.paths {
		if name == "." || p.removed || m.gone(name) {
			continue
		}
		first, _, ok := p.next(reverse)
		var parentFirst svn.Revnum
		var parentOK bool
		if parent := m.reportedParent(name); parent != nil {
			parentFirst, _, parentOK = parent.next(reverse)
		}
		later := ok && (reverse && first < m.end || !reverse && first > m.end)
		if later || ok == parentOK && first == parentFirst {
			continue
		}
		paths = append(paths, reportedPath{name, m.reportedStart(p, left, right)})
	}
	slices.SortFunc(paths, func(a, b reportedPath) int {
		return compareSlashPath(a.name, b.name)
	})
	return paths
}

func (m *mergeDriver) reportedStart(p *mergePath, left, right svn.Revnum) svn.Revnum {
	if p == nil {
		return right
	}
	reverse := m.start > m.end
	first, _, ok := p.next(reverse)
	switch {
	case !ok || reverse && first <= m.end || !reverse && first >= m.end:
		return right
	case first == m.start:
		return left
	default:
		return first
	}
}

func (m *mergeDriver) reportedParent(name string) *mergePath {
	parent := path.Dir(name)
	for m.paths[parent] == nil || m.paths[parent].removed && parent != "." {
		parent = path.Dir(parent)
	}
	return m.paths[parent]
}

// gone tells whether the merge deleted name or one of its parents.
func (m *mergeDriver) gone(name string) bool {
	for ; name != "."; name = path.Dir(name) {
		if m.deleted[name] {
			return true
		}
	}
	return false
}

// flushDeletes reports the deleted children of a directory. An addition that
// turns a delete into a replacement can come until the directory is closed.
func (m *mergeDriver) flushDeletes(name string) {
	local := mergeLocalPath(m.root, name)
	for i := range m.pendingDeletes {
		if d := &m.pendingDeletes[i]; d.Action != 0 && filepath.Dir(d.Path) == local {
			m.emit(*d)
			d.Action = 0
			delete(m.pendingDeleteIdx, d.Path)
		}
	}
}

func (m *mergeDriver) flushPendingDeletes() {
	for _, d := range m.pendingDeletes {
		if d.Action != 0 {
			m.emit(d)
		}
	}
	m.pendingDeletes = nil
	clear(m.pendingDeleteIdx)
}

// resolveConflicts applies the accept option to the tree conflicts of the last range and
// reports them with the text and property conflicts, which are resolved already.
func (m *mergeDriver) resolveConflicts(ctx context.Context) error {
	defer clear(m.wholeFile)
	slices.SortStableFunc(m.resolved, func(a, b notify.Notify) int {
		return compareSlashPath(filepath.ToSlash(a.Path), filepath.ToSlash(b.Path))
	})
	resolved := m.resolved
	m.resolved = nil
	for i, n := range resolved {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		switch {
		case isTreeConflict(n):
			err = m.resolveTreeConflict(ctx, n.Path)
		case m.wholeFile[n.Path]:
			err = svn.NewError(svn.ErrWCConflictResolverFailure, fmt.Sprintf("Conflict on '%s' cannot be resolved to 'theirs-conflict' or 'mine-conflict' because a merged version of the file cannot be created.", n.Path))
		}
		if err != nil {
			return m.reportUnresolved(resolved[i+1:], err)
		}
		m.options.Notify(n)
	}
	return nil
}

func isTreeConflict(n notify.Notify) bool { return n.ContentState != 'C' && n.PropertyState != 'C' }

// ErrConflictsUnresolved tells that the accept option cannot resolve several of the conflicts.
// The Warn function of the options got one warning for each.
var ErrConflictsUnresolved = svn.NewError(svn.ErrWCConflictResolverFailure, "Failure occurred resolving one or more conflicts")

// reportUnresolved goes on after the first tree conflict that the accept option cannot resolve.
// svn stops there, too, and leaves the other conflicts to the resolver of the command.
func (m *mergeDriver) reportUnresolved(rest []notify.Notify, err error) error {
	for _, n := range rest {
		if isTreeConflict(n) || m.wholeFile[n.Path] {
			err = ErrConflictsUnresolved
			if m.options.Warn != nil {
				m.options.Warn(svn.NewError(svn.ErrClientConflictOptionNotApplicable, fmt.Sprintf("Inapplicable conflict resolution option given for conflicted path '%s'", n.Path)))
			}
			continue
		}
		if n.ContentState == 'C' && n.PropertyState != 'C' {
			n.Action = notify.ActionResolvedText
		}
		m.options.Notify(n)
	}
	return err
}

// compareSlashPath compares slash-separated paths segment by segment without
// allocating intermediate slices via strings.Split.
func compareSlashPath(a, b string) int {
	for {
		sa, ra, aMore := strings.Cut(a, "/")
		sb, rb, bMore := strings.Cut(b, "/")
		if c := strings.Compare(sa, sb); c != 0 {
			return c
		}
		switch {
		case !aMore && !bMore:
			return 0
		case !aMore:
			return -1
		case !bMore:
			return 1
		}
		a, b = ra, rb
	}
}

// conflicts.c:resolve_tree_conflict_on_node: only the working state can resolve one of a merge.
func (m *mergeDriver) resolveTreeConflict(ctx context.Context, local string) error {
	if m.options.Accept != wc.ConflictWorking {
		abs, _ := filepath.Abs(local)
		return svn.NewError(svn.ErrWCConflictResolverFailure, fmt.Sprintf("Tree conflict can only be resolved to 'working' state; '%s' not resolved", abs))
	}
	if err := m.db.Resolve(ctx, local); err != nil {
		return err
	}
	if rel, err := filepath.Rel(m.root, local); err == nil {
		delete(m.blocked, filepath.ToSlash(rel))
	}
	return nil
}

func (m *mergeDriver) handleRangeEnd(ctx context.Context, c *Client, plan *mergeDrivePlan, more bool) error {
	if (!m.conflicted && len(m.resolved) == 0) || !more {
		return nil
	}
	begin := m.start
	if err := m.recordRange(ctx, c, plan.names, plan.sourceStart); err != nil {
		return err
	}
	if !m.conflicted {
		plan.sourceStart = svn.InvalidRevnum
		return m.resolveConflicts(ctx)
	}
	if err := m.elideTarget(ctx, c, plan); err != nil {
		return err
	}
	abs, _ := filepath.Abs(m.root)
	return svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("One or more conflicts were produced while merging r%d:%d into\n'%s' --\nresolve all conflicts and rerun the merge to apply the remaining\nunmerged revisions", begin, m.end, abs))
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
	if p == nil {
		if now {
			m.newMergeinfo = append(m.newMergeinfo, name)
		}
		return
	}
	if name != "." && now && !was && len(p.current) == 0 {
		m.newMergeinfo = append(m.newMergeinfo, name)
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
	names, err := m.addNewMergeinfoPaths(ctx, c, names)
	if err != nil {
		return err
	}
	slices.Sort(names)
	m.markSwitchedParents(names)
	for _, name := range names {
		if err = m.recordOrElidePath(ctx, c, name); err != nil {
			return err
		}
	}
	return m.recordAddedChildren(ctx)
}

// merge.c:record_mergeinfo_for_added_subtrees. A new node cannot inherit the mergeinfo of
// the merge if its parent got non-inheritable mergeinfo.
func (m *mergeDriver) recordAddedChildren(ctx context.Context) error {
	start := m.start
	if m.cousin != nil {
		start = m.cousin.Ancestor
	}
	if start >= m.end {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(m.added)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.paths[name] != nil || m.deleted[name] || m.blocked[name] != "" {
			continue
		}
		if err := m.recordOneAddedChild(ctx, name, start); err != nil {
			return err
		}
	}
	return nil
}

func (m *mergeDriver) recordOneAddedChild(ctx context.Context, name string, start svn.Revnum) error {
	local := mergeLocalPath(m.root, name)
	parent, err := m.db.Info(ctx, filepath.Dir(local))
	if err != nil {
		return err
	}
	if !bytes.Contains(parent.WorkingProperties[props.Mergeinfo], []byte("*")) {
		return nil
	}
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return err
	}
	key := path.Join(m.source, name)
	history, err := nameHistory(ctx, m.base, key, start, m.end)
	if err != nil {
		return err
	}
	history = mergeinfo.IntersectRangelists(history, mergeinfo.Rangelist{{Start: start, End: m.end, Inheritable: true}}, false)
	for i := range history {
		history[i].Inheritable = info.Kind == svn.NodeFile || m.options.Depth != svn.DepthInfinity && m.options.Depth != svn.DepthImmediates
	}
	value := mergeinfo.String(mergeinfo.Mergeinfo{key: history})
	if err = m.db.SetProperty(ctx, local, props.Mergeinfo, []byte(value), false); err != nil {
		return err
	}
	m.options.Notify(notify.Notify{Action: notify.ActionUpdateUpdate, Path: local, PropertyState: 'U'})
	return nil
}

// elideTarget comes last, so that every subtree could elide against the target.
func (m *mergeDriver) elideTarget(ctx context.Context, c *Client, plan *mergeDrivePlan) error {
	if m.options.DryRun || len(plan.names) == 0 || m.cousin != nil {
		return nil
	}
	return m.elidePath(ctx, c, m.root)
}

func (m *mergeDriver) addNewMergeinfoPaths(ctx context.Context, c *Client, names []string) ([]string, error) {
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
		added, err := m.snapshotInheritedMergeinfo(ctx, c, name)
		if err != nil {
			return nil, err
		}
		if added {
			names = append(names, name)
		}
	}
	return names, nil
}

func (m *mergeDriver) snapshotInheritedMergeinfo(ctx context.Context, c *Client, name string) (bool, error) {
	// Inherit from the pre-merge tree, not another newly added directory.
	ancestor := path.Dir(name)
	for ancestor != "." && m.added[ancestor] {
		ancestor = path.Dir(ancestor)
	}
	parent, err := c.WorkingCopyMergeinfo(ctx, mergeLocalPath(m.root, ancestor), mergeinfo.InheritanceInherited)
	if err != nil {
		return false, err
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
		return false, nil
	}
	recordable := m.paths["."].recordable
	if history, ok := m.addedHistory[name]; ok {
		recordable = history
	}
	m.paths[name] = &mergePath{current: inherited, recordable: recordable, inheritable: true, touched: true}
	return true, nil
}

func (m *mergeDriver) markSwitchedParents(names []string) {
	// svn forgets missing children only after the merge touched the directory.
	if root := m.paths["."]; root != nil && root.missingChild && !root.touched {
		root.inheritable = false
	}
	for _, name := range names {
		p := m.paths[name]
		if !p.switched || name == "." {
			continue
		}
		// svn ignores untouched switched children only below a directory that the merge touched.
		if parent := m.paths[path.Dir(name)]; parent != nil && (p.touched || !parent.touched || m.options.RecordOnly) {
			parent.inheritable = false
		}
	}
}

func (m *mergeDriver) recordOrElidePath(ctx context.Context, c *Client, name string) error {
	p := m.paths[name]
	// merge.c:flag_subtrees_needing_mergeinfo leaves out skipped paths, but not tree conflicts.
	if m.deleted[name] || m.blocked[name] == "skip" || m.blocked[name] == "absent" || p.removed {
		return nil
	}
	if name == "." || m.options.RecordOnly || p.touched || p.operative {
		if len(p.recordable) == 0 {
			return nil
		}
		return m.record(ctx, c, name)
	}
	return m.elidePath(ctx, c, mergeLocalPath(m.root, name))
}

func (m *mergeDriver) elidePath(ctx context.Context, c *Client, local string) error {
	info, err := m.db.Info(ctx, local)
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
	r, err := m.recordableRange(ctx, name, key, start, p)
	if err != nil {
		return err
	}
	info, err := m.db.Info(ctx, local)
	if err != nil {
		return err
	}
	_, explicit := info.WorkingProperties[props.Mergeinfo]
	if m.added[name] && !explicit {
		// merge.c:record_mergeinfo_for_added_subtrees. The other ones inherit it.
		parent, parentErr := m.db.Info(ctx, filepath.Dir(local))
		if parentErr != nil || !bytes.Contains(parent.WorkingProperties[props.Mergeinfo], []byte("*")) {
			return parentErr
		}
	}
	return m.recordRanges(ctx, c, name, local, start, r, p, info, explicit)
}

func (m *mergeDriver) recordRanges(ctx context.Context, c *Client, name, local string, start svn.Revnum, r mergeinfo.Rangelist, p *mergePath, info *wc.Info, explicit bool) error {
	key := path.Join(m.source, name)
	var removed mergeinfo.Rangelist
	var err error
	removedKey := ""
	if m.cousin != nil && !m.added[name] {
		removedKey = path.Join(m.cousin.removedPath, name)
		if removed, err = m.withoutOwnHistory(ctx, name, m.cousin.removedPath, m.cousin.removed); err != nil {
			return err
		}
	}
	if len(r) == 0 && len(removed) == 0 && (m.cousin == nil || !explicit) {
		return nil
	}
	if err = m.mergeExistingWorkingMergeinfo(info, name, p); err != nil {
		return err
	}
	old := mergeinfo.String(p.current)
	if start < m.end {
		p.current[key] = mergeinfo.MergeRangelists(p.current[key], r)
	} else {
		p.current[key] = mergeinfo.RemoveRangelist(r, p.current[key], false)
	}
	// merge.c:merge_cousins_and_supplement_mergeinfo adds what the addition and the removal leave.
	if len(r) == 0 && len(removed) > 0 {
		p.current[removedKey] = mergeinfo.RemoveRangelist(removed, p.current[removedKey], false)
	}
	value := mergeinfo.String(p.current)
	if value == old && start < m.end && info.Kind == svn.NodeFile && m.cousin == nil {
		return nil
	}
	return m.writeRecordedMergeinfo(ctx, c, info, name, local, old, value, p)
}

func (m *mergeDriver) writeRecordedMergeinfo(ctx context.Context, c *Client, info *wc.Info, name, local, old, value string, p *mergePath) error {
	state := m.mergeinfoNotifyState(info, name, old, p)
	if !m.added[name] && (name == "." || m.cousin == nil) {
		m.header(notify.ActionMergeRecordBegin, local, m.start, m.end)
	}
	if name == "." {
		if err := m.preserveAbsentMergeinfo(ctx, c); err != nil {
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

func (m *mergeDriver) recordableRange(ctx context.Context, name, key string, start svn.Revnum, p *mergePath) (mergeinfo.Rangelist, error) {
	recordable := p.recordable
	var err error
	switch {
	case m.cousin != nil:
		recordable, err = m.cousinRecordable(ctx, name, key, start)
	case name != "." && start < m.end && !m.added[name] && !m.options.RecordOnly:
		// merge.c:record_mergeinfo_for_dir_merge. The path need not have been there all the time.
		var history mergeinfo.Rangelist
		if history, err = nameHistory(ctx, m.base, key, start, m.end); err == nil {
			recordable = mergeinfo.IntersectRangelists(recordable, history, false)
		} else if errors.Is(err, svn.ErrFSNotFound) {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	r := mergeinfo.IntersectRangelists(recordable, mergeinfo.Rangelist{{Start: max(m.gapEnd, min(start, m.end)), End: max(start, m.end), Inheritable: true}}, false)
	for i := range r {
		r[i].Inheritable = p.inheritable
	}
	return r, nil
}

// nameHistory returns the ranges from start to end in which the node was called key.
func nameHistory(ctx context.Context, session ra.Session, key string, start, end svn.Revnum) (mergeinfo.Rangelist, error) {
	rel := strings.TrimPrefix(key, "/")
	var history mergeinfo.Rangelist
	err := session.GetLocationSegments(ctx, rel, end, end, start, func(seg ra.LocationSegment) error {
		if strings.TrimPrefix(seg.Path, "/") == rel {
			history = append(history, mergeinfo.Range{Start: seg.RangeStart - 1, End: seg.RangeEnd, Inheritable: true})
		}
		return nil
	})
	return history, err
}

func (m *mergeDriver) cousinRecordable(ctx context.Context, name, key string, start svn.Revnum) (mergeinfo.Rangelist, error) {
	recordable := m.cousin.sourceHistory[m.source]
	recordable, err := m.withoutOwnHistory(ctx, name, m.source, recordable)
	if err != nil {
		return nil, err
	}
	if name != "." && !m.added[name] {
		history, err := nameHistory(ctx, m.base, key, start, m.end)
		if err != nil && !errors.Is(err, svn.ErrFSNotFound) {
			return nil, err
		}
		recordable = mergeinfo.IntersectRangelists(recordable, history, false)
	}
	if history, added := m.addedHistory[name]; added {
		recordable = mergeinfo.IntersectRangelists(recordable, history, false)
	}
	return recordable, nil
}

// merge.c:filter_natural_history_from_mergeinfo. The source can be the branch of the target.
// A path has the history of the target, or of the switched path that it is in.
func (m *mergeDriver) withoutOwnHistory(ctx context.Context, name, source string, ranges mergeinfo.Rangelist) (mergeinfo.Rangelist, error) {
	for name != "." && (m.paths[name] == nil || !m.paths[name].switched) {
		name = path.Dir(name)
	}
	if history, ok := m.ownHistory[name]; ok {
		if history == nil {
			return ranges, nil
		}
		return mergeinfo.RemoveRangelist(history[path.Join(source, name)], ranges, false), nil
	}
	info, err := m.db.Info(ctx, mergeLocalPath(m.root, name))
	if err != nil || !info.Revision.IsValid() || info.Copied {
		if err == nil {
			m.cacheOwnHistory(name, nil)
		}
		return ranges, err
	}
	target := resolvedTarget{session: m.base, path: info.RepositoryPath, revision: info.Revision, url: info.URL, repositoryRoot: info.RepositoryRoot}
	history, err := branchHistory(ctx, &target, 0)
	if err != nil {
		return nil, err
	}
	m.cacheOwnHistory(name, history)
	return mergeinfo.RemoveRangelist(history[path.Join(source, name)], ranges, false), nil
}

func (m *mergeDriver) cacheOwnHistory(name string, history mergeinfo.Mergeinfo) {
	if m.ownHistory == nil {
		m.ownHistory = make(map[string]mergeinfo.Mergeinfo)
	}
	m.ownHistory[name] = history
}

func (m *mergeDriver) mergeExistingWorkingMergeinfo(info *wc.Info, name string, p *mergePath) error {
	incoming, ok := info.WorkingProperties[props.Mergeinfo]
	if !ok {
		return nil
	}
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
	return nil
}

func (m *mergeDriver) mergeinfoNotifyState(info *wc.Info, name, old string, p *mergePath) byte {
	_, explicit := info.WorkingProperties[props.Mergeinfo]
	base, pristine := info.BaseProperties[props.Mergeinfo]
	parent := m.paths[path.Dir(name)]
	if m.added[name] {
		if explicit && old != string(info.WorkingProperties[props.Mergeinfo]) {
			return 'G'
		}
		return 'U'
	}
	if pristine != explicit || !bytes.Equal(base, info.WorkingProperties[props.Mergeinfo]) || !explicit && (p.inherited || old != "" || name != "." && parent != nil && parent.nonInheritable) {
		return 'G'
	}
	return 'U'
}

// Preserve skipped paths' pre-merge inheritance before changing the root.
func (m *mergeDriver) preserveAbsentMergeinfo(ctx context.Context, c *Client) error {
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
	local := info.Path
	parent, err := c.WorkingCopyMergeinfo(ctx, local, mergeinfo.InheritanceNearestAncestor)
	if err != nil {
		return err
	}
	if !parent.Inherited {
		eligible, inherited, inheritErr := m.repositoryParentMergeinfo(ctx, c, info, local)
		if inheritErr != nil || !eligible {
			return inheritErr
		}
		if inherited != nil {
			parent.Mergeinfo = inherited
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

func (m *mergeDriver) repositoryParentMergeinfo(ctx context.Context, c *Client, info *wc.Info, local string) (bool, mergeinfo.Mergeinfo, error) {
	root, err := filepath.Abs(m.root)
	if err != nil {
		return false, nil, fmt.Errorf("resolve merge root %q: %w", m.root, err)
	}
	rel, err := filepath.Rel(root, local)
	if err != nil {
		return false, nil, fmt.Errorf("relative elide path %q: %w", local, err)
	}
	p := m.paths[filepath.ToSlash(rel)]
	if local != root && (p == nil || !p.switched) {
		return false, nil, nil
	}
	// At a WC inheritance boundary, check the target's repository parent.
	if info.OperationDepth != 0 {
		return true, nil, nil
	}
	t, err := c.resolveTarget(ctx, local, InfoOptions{})
	if err != nil {
		return false, nil, err
	}
	defer t.close()
	entries, err := t.session.GetMergeinfo(ctx, []string{t.path}, t.revision, mergeinfo.InheritanceNearestAncestor, false)
	if err != nil {
		return false, nil, err
	}
	var merged mergeinfo.Mergeinfo
	for _, inherited := range entries {
		merged = inherited
	}
	return true, merged, nil
}
