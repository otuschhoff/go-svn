// Package inmem provides an in-memory reference implementation of ra.Session.
package inmem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// Node represents a file or directory and its last-change metadata.
type Node struct {
	Kind       svn.NodeKind
	Props      svn.Props
	Content    []byte
	Children   map[string]*Node
	CreatedRev svn.Revnum
	Time       time.Time
	Author     string
}

// Revision holds a tree snapshot, revision properties, and changed paths.
type Revision struct {
	Root    *Node
	Props   svn.Props
	Time    time.Time
	Changes []svn.ChangedPath
}

// Repository stores revision snapshots and locks shared by its sessions.
type Repository struct {
	mu        sync.RWMutex
	rootURL   string
	uuid      string
	revisions []Revision
	locks     map[string]*svn.Lock
	nextLock  uint64
}

// NewRepository creates a repository with an empty root at revision zero.
func NewRepository(rootURL, uuid string) *Repository {
	root := Directory()
	return &Repository{rootURL: strings.TrimSuffix(rootURL, "/"), uuid: uuid, revisions: []Revision{{Root: root, Props: make(svn.Props)}}, locks: make(map[string]*svn.Lock)}
}

// Directory builds a directory from child maps, with later entries replacing earlier ones.
func Directory(children ...map[string]*Node) *Node {
	node := &Node{Kind: svn.NodeDir, Props: make(svn.Props), Children: make(map[string]*Node), CreatedRev: svn.InvalidRevnum}
	for _, entries := range children {
		for name, child := range entries {
			node.Children[name] = child
		}
	}
	return node
}

// File builds a file with a private copy of content.
func File(content []byte) *Node {
	return &Node{Kind: svn.NodeFile, Props: make(svn.Props), Content: append([]byte(nil), content...), CreatedRev: svn.InvalidRevnum}
}

// AddRevision appends a copy of revision, filling in missing node metadata.
func (repository *Repository) AddRevision(revision Revision) svn.Revnum {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	number := svn.Revnum(len(repository.revisions))
	cloned := cloneRevision(revision)
	stampMetadata(cloned.Root, number, cloned.Time, string(cloned.Props["svn:author"]))
	repository.revisions = append(repository.revisions, cloned)
	return number
}

// Open creates a session rooted at rawURL within the repository.
func (repository *Repository) Open(rawURL string) (ra.Session, error) {
	base, ok := relativeURL(repository.rootURL, rawURL)
	if !ok {
		return nil, fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, rawURL)
	}
	return &Session{repository: repository, url: strings.TrimSuffix(rawURL, "/"), base: base}, nil
}

// Session implements ra.Session over a shared in-memory repository.
type Session struct {
	repository *Repository
	url        string
	base       string
}

// URL returns the current session URL.
func (session *Session) URL() string { return session.url }

// Reparent moves the session base to another URL in the same repository.
func (session *Session) Reparent(_ context.Context, rawURL string) error {
	base, ok := relativeURL(session.repository.rootURL, rawURL)
	if !ok {
		return fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, rawURL)
	}
	session.url, session.base = strings.TrimSuffix(rawURL, "/"), base
	return nil
}

// RepositoryRoot returns the root URL regardless of the session base.
func (session *Session) RepositoryRoot(context.Context) (string, error) {
	return session.repository.rootURL, nil
}

// UUID returns the identifier supplied to NewRepository.
func (session *Session) UUID(context.Context) (string, error) { return session.repository.uuid, nil }

// HasCapability reports all capabilities as supported by the reference session.
func (*Session) HasCapability(context.Context, ra.Capability) (bool, error) { return true, nil }

// LatestRevision returns the youngest revision number.
func (session *Session) LatestRevision(context.Context) (svn.Revnum, error) {
	session.repository.mu.RLock()
	defer session.repository.mu.RUnlock()
	return svn.Revnum(len(session.repository.revisions) - 1), nil
}

// DatedRevision returns the youngest revision at or before date, defaulting to zero.
func (session *Session) DatedRevision(_ context.Context, date time.Time) (svn.Revnum, error) {
	session.repository.mu.RLock()
	defer session.repository.mu.RUnlock()
	result := svn.Revnum(0)
	for index, revision := range session.repository.revisions {
		if revision.Time.After(date) {
			break
		}
		result = svn.Revnum(index)
	}
	return result, nil
}

// RevProps returns a copy of the revision properties.
func (session *Session) RevProps(_ context.Context, revision svn.Revnum) (svn.Props, error) {
	value, err := session.revision(revision)
	if err != nil {
		return nil, err
	}
	return value.Props.Clone(), nil
}

// RevProp returns a revision property and whether it is present.
func (session *Session) RevProp(ctx context.Context, revision svn.Revnum, name string) ([]byte, bool, error) {
	props, err := session.RevProps(ctx, revision)
	if err != nil {
		return nil, false, err
	}
	value, ok := props[name]
	return value, ok, nil
}

// ChangeRevProp sets or deletes a revision property, checking oldValue unless dontCare is set.
func (session *Session) ChangeRevProp(_ context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	session.repository.mu.Lock()
	defer session.repository.mu.Unlock()
	if !revision.IsValid() || int64(revision) >= int64(len(session.repository.revisions)) || name == "" {
		return fmt.Errorf("%w: revision property", svn.ErrIncorrectParams)
	}
	props := session.repository.revisions[revision].Props
	current, exists := props[name]
	if !dontCare && (exists != (oldValue != nil) || !bytes.Equal(current, oldValue)) {
		return fmt.Errorf("%w: revision property %s changed", svn.ErrFSPropBasevalueMismatch, name)
	}
	if value == nil {
		delete(props, name)
	} else {
		props[name] = append([]byte(nil), value...)
	}
	return nil
}

// CheckPath returns the node kind or svn.NodeNone for an absent path.
func (session *Session) CheckPath(_ context.Context, name string, revision svn.Revnum) (svn.NodeKind, error) {
	node, _, err := session.node(name, revision)
	if err != nil {
		return svn.NodeUnknown, err
	}
	if node == nil {
		return svn.NodeNone, nil
	}
	return node.Kind, nil
}

// Stat returns directory entry metadata or nil for an absent path.
func (session *Session) Stat(_ context.Context, name string, revision svn.Revnum) (*svn.Dirent, error) {
	node, _, err := session.node(name, revision)
	if err != nil || node == nil {
		return nil, err
	}
	return (&[]svn.Dirent{nodeDirent(path.Base(name), node)}[0]), nil
}

// GetFile writes file contents to a non-nil destination and optionally returns properties.
func (session *Session) GetFile(_ context.Context, name string, revision svn.Revnum, destination io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
	node, resolved, err := session.node(name, revision)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	if node == nil || node.Kind != svn.NodeFile {
		return svn.InvalidRevnum, nil, fmt.Errorf("%w: %s", svn.ErrFSNotFound, name)
	}
	if destination != nil {
		if _, err := destination.Write(node.Content); err != nil {
			return svn.InvalidRevnum, nil, err //nolint:wrapcheck // Pass the caller's writer error back unchanged.
		}
	}
	var props svn.Props
	if wantProps {
		props = node.Props.Clone()
	}
	return resolved, props, nil
}

// GetDir returns sorted child entries with the requested fields and the directory properties.
func (session *Session) GetDir(_ context.Context, name string, revision svn.Revnum, fields svn.DirentFields) ([]svn.Dirent, svn.Revnum, svn.Props, error) {
	node, resolved, err := session.node(name, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	if node == nil || node.Kind != svn.NodeDir {
		return nil, svn.InvalidRevnum, nil, fmt.Errorf("%w: %s", svn.ErrFSNotFound, name)
	}
	names := sortedChildren(node)
	entries := make([]svn.Dirent, 0, len(names))
	for _, childName := range names {
		entries = append(entries, maskDirent(nodeDirent(childName, node.Children[childName]), fields))
	}
	return entries, resolved, node.Props.Clone(), nil
}

// List visits matching descendants in depth-first order up to the requested depth.
func (session *Session) List(ctx context.Context, name string, revision svn.Revnum, patterns []string, depth svn.Depth, fields svn.DirentFields, handler func(string, *svn.Dirent) error) error {
	node, _, err := session.node(name, revision)
	if err != nil {
		return err
	}
	if node == nil {
		return fmt.Errorf("%w: %s", svn.ErrFSNotFound, name)
	}
	return walkList(ctx, node, "", depth, func(relative string, current *Node) error {
		if relative == "" || !svnutf.Matches(patterns, relative) {
			return nil
		}
		dirent := maskDirent(nodeDirent(relative, current), fields)
		return handler(relative, &dirent)
	})
}

func walkList(ctx context.Context, node *Node, relative string, depth svn.Depth, visit func(string, *Node) error) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("list repository paths", err)
	}
	if err := visit(relative, node); err != nil {
		return err
	}
	if node.Kind != svn.NodeDir || depth == svn.DepthEmpty {
		return nil
	}
	childDepth := depth
	if depth != svn.DepthInfinity && depth != svn.DepthUnknown {
		childDepth = svn.DepthEmpty
	}
	for _, name := range sortedChildren(node) {
		child := node.Children[name]
		if depth == svn.DepthFiles && child.Kind == svn.NodeDir {
			continue
		}
		childPath := strings.TrimPrefix(path.Join(relative, name), "./")
		if err := walkList(ctx, child, childPath, childDepth, visit); err != nil {
			return err
		}
	}
	return nil
}

// Log visits matching revisions from Start through End in either direction.
func (session *Session) Log(ctx context.Context, options ra.LogOptions, handler func(*svn.LogEntry) error) error {
	latest, _ := session.LatestRevision(ctx)
	start, end := resolveRevision(options.Start, latest), resolveRevision(options.End, latest)
	step := svn.Revnum(1)
	if start > end {
		step = -1
	}
	count := 0
	for revision := start; ; revision += step {
		value, err := session.revision(revision)
		if err != nil {
			return err
		}
		if logMatches(value.Changes, options.Paths) {
			if err := handler(value.logEntry(revision, options)); err != nil {
				return err
			}
			count++
		}
		if revision == end || options.Limit > 0 && count >= options.Limit {
			return nil
		}
	}
}

func (value Revision) logEntry(revision svn.Revnum, options ra.LogOptions) *svn.LogEntry {
	entry := &svn.LogEntry{
		Revision: revision,
		RevProps: filterProps(value.Props, options.RevProps),
		Author:   string(value.Props["svn:author"]),
		Message:  string(value.Props["svn:log"]),
		Date:     value.Time,
	}
	if options.DiscoverChangedPaths {
		entry.ChangedPaths = append([]svn.ChangedPath(nil), value.Changes...)
	}
	return entry
}

// GetLocations returns repository paths for revisions in which name exists.
func (session *Session) GetLocations(_ context.Context, name string, _ svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	result := make(map[svn.Revnum]string)
	for _, revision := range revisions {
		node, _, err := session.node(name, revision)
		if err != nil {
			return nil, err
		}
		if node != nil {
			result[revision] = "/" + join(session.base, name)
		}
	}
	return result, nil
}

// GetLocationSegments reports contiguous ranges where name exists, newest first.
func (session *Session) GetLocationSegments(ctx context.Context, name string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	latest, _ := session.LatestRevision(ctx)
	start = resolveRevision(start, resolveRevision(peg, latest))
	end = resolveRevision(end, 0)
	var active *ra.LocationSegment
	for revision := start; revision >= end; revision-- {
		node, _, err := session.node(name, revision)
		if err != nil {
			return err
		}
		switch {
		case node != nil && active == nil:
			active = &ra.LocationSegment{Path: join(session.base, name), RangeStart: revision, RangeEnd: revision}
		case node != nil:
			active.RangeStart = revision
		case active != nil:
			if err := handler(*active); err != nil {
				return err
			}
			active = nil
		}
	}
	if active != nil {
		return handler(*active)
	}
	return nil
}

// GetFileRevs streams full-text deltas when file contents change in the requested range.
func (session *Session) GetFileRevs(ctx context.Context, name string, start, end svn.Revnum, _ bool, handler ra.FileRevHandler) error {
	latest, _ := session.LatestRevision(ctx)
	start, end = resolveRevision(start, 0), resolveRevision(end, latest)
	step := svn.Revnum(1)
	if start > end {
		step = -1
	}
	var previous []byte
	for revision := start; ; revision += step {
		node, _, err := session.node(name, revision)
		if err != nil {
			return err
		}
		if node != nil && node.Kind == svn.NodeFile && !bytes.Equal(previous, node.Content) {
			value, _ := session.revision(revision)
			fileRevision := ra.FileRevision{Path: join(session.base, name), Revision: revision, RevProps: value.Props.Clone(), PropDiffs: node.Props.Clone(), Delta: fullDelta(node.Content)}
			if err := handler(ctx, fileRevision); err != nil {
				return err
			}
			previous = append(previous[:0], node.Content...)
		}
		if revision == end {
			return nil
		}
	}
}

// GetMergeinfo looks up mergeinfo for each path, optionally including descendants.
func (session *Session) GetMergeinfo(_ context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	result := make(map[string]mergeinfo.Mergeinfo)
	for _, name := range paths {
		node, err := session.mergeinfoNode(name, revision, inheritance)
		if err != nil {
			return nil, err
		}
		if node == nil {
			continue
		}
		if raw, ok := node.Props["svn:mergeinfo"]; ok {
			parsed, err := mergeinfo.Parse(string(raw))
			if err != nil {
				return nil, errctx.Wrap("parse svn:mergeinfo", err)
			}
			result[name] = parsed
		}
		if descendants {
			collectMergeinfo(result, name, node)
		}
	}
	return result, nil
}

func (session *Session) mergeinfoNode(name string, revision svn.Revnum, inheritance mergeinfo.Inheritance) (*Node, error) {
	node, _, err := session.node(name, revision)
	if err != nil || inheritance == mergeinfo.InheritanceExplicit {
		return node, err
	}
	for current := clean(name); node != nil && current != "." && current != ""; {
		if _, ok := node.Props["svn:mergeinfo"]; ok {
			break
		}
		current = path.Dir(current)
		node, _, _ = session.node(current, revision)
	}
	return node, nil
}

// GetInheritedProps returns properties on ancestors in order from the session base.
func (session *Session) GetInheritedProps(_ context.Context, name string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	parts := strings.Split(clean(name), "/")
	result := make([]ra.InheritedProps, 0)
	for index := 0; index < len(parts); index++ {
		ancestor := strings.Join(parts[:index], "/")
		node, _, err := session.node(ancestor, revision)
		if err != nil {
			return nil, err
		}
		if node != nil && len(node.Props) > 0 {
			result = append(result, ra.InheritedProps{Path: ancestor, Props: node.Props.Clone()})
		}
	}
	return result, nil
}

// GetDeletedRev finds the first revision after peg through end where name is absent.
func (session *Session) GetDeletedRev(_ context.Context, name string, peg, end svn.Revnum) (svn.Revnum, error) {
	for revision := peg + 1; revision <= end; revision++ {
		node, _, err := session.node(name, revision)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if node == nil {
			return revision, nil
		}
	}
	return svn.InvalidRevnum, nil
}

// DoUpdate starts a report to update target to the requested revision.
func (session *Session) DoUpdate(_ context.Context, revision svn.Revnum, target string, depth svn.Depth, _ bool, _ bool, editor delta.Editor) (ra.Reporter, error) {
	return session.newReporter(revision, target, join(session.base, target), depth, editor, false)
}

// DoSwitch starts a report to update target from switchURL.
func (session *Session) DoSwitch(_ context.Context, revision svn.Revnum, target string, depth svn.Depth, switchURL string, _ bool, _ bool, editor delta.Editor) (ra.Reporter, error) {
	source, ok := relativeURL(session.repository.rootURL, switchURL)
	if !ok {
		return nil, fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, switchURL)
	}
	return session.newReporter(revision, target, source, depth, editor, true)
}

// DoStatus starts a report comparing target with the requested revision.
func (session *Session) DoStatus(_ context.Context, target string, revision svn.Revnum, depth svn.Depth, editor delta.Editor) (ra.Reporter, error) {
	return session.newReporter(revision, target, join(session.base, target), depth, editor, false)
}

// DoDiff starts a report comparing target with versusURL, optionally sending text deltas.
func (session *Session) DoDiff(_ context.Context, revision svn.Revnum, target string, depth svn.Depth, _ bool, textDeltas bool, versusURL string, editor delta.Editor) (ra.Reporter, error) {
	source, ok := relativeURL(session.repository.rootURL, versusURL)
	if !ok {
		return nil, fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, versusURL)
	}
	r, err := session.newReporter(revision, target, source, depth, editor, true)
	if err != nil {
		return nil, err
	}
	r.skipText = !textDeltas
	return r, nil
}

// GetCommitEditor starts an edit based on the youngest revision and calls callback after commit.
func (session *Session) GetCommitEditor(_ context.Context, props svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	return session.newCommitEditor(props, lockTokens, keepLocks, callback)
}

// Lock attempts to lock files in path order, optionally replacing existing locks.
func (session *Session) Lock(_ context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	paths := make([]string, 0, len(pathRevisions))
	for name := range pathRevisions {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		fullPath := "/" + join(session.base, name)
		session.repository.mu.Lock()
		node := findNode(session.repository.revisions[len(session.repository.revisions)-1].Root, strings.TrimPrefix(fullPath, "/"))
		var lock *svn.Lock
		var itemErr error
		if node == nil || node.Kind != svn.NodeFile {
			itemErr = fmt.Errorf("%w: %s", svn.ErrFSNotFound, name)
		} else if pathRevisions[name].IsValid() && node.CreatedRev > pathRevisions[name] {
			itemErr = fmt.Errorf("%w: %s", svn.ErrFSOutOfDate, name)
		} else if existing := session.repository.locks[fullPath]; existing != nil && !steal {
			itemErr = fmt.Errorf("%w: %s", svn.ErrFSPathAlreadyLocked, name)
		} else {
			session.repository.nextLock++
			lock = &svn.Lock{Path: fullPath, Token: fmt.Sprintf("opaquelocktoken:inmem-%d", session.repository.nextLock), Owner: "inmem", Comment: comment, CreationDate: time.Now().UTC()}
			session.repository.locks[fullPath] = lock
		}
		session.repository.mu.Unlock()
		if callback != nil {
			itemErr = callback(name, cloneLock(lock), itemErr)
		}
		if itemErr != nil {
			return itemErr
		}
	}
	return nil
}

// Unlock removes locks in path order, checking tokens unless breakLock is set.
func (session *Session) Unlock(_ context.Context, pathTokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	paths := make([]string, 0, len(pathTokens))
	for name := range pathTokens {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		fullPath := "/" + join(session.base, name)
		session.repository.mu.Lock()
		lock := session.repository.locks[fullPath]
		var itemErr error
		switch {
		case lock == nil:
			itemErr = fmt.Errorf("%w: %s", svn.ErrFSNoSuchLock, name)
		case !breakLock && pathTokens[name] != lock.Token:
			itemErr = fmt.Errorf("%w: %s", svn.ErrFSBadLockToken, name)
		default:
			delete(session.repository.locks, fullPath)
		}
		session.repository.mu.Unlock()
		if callback != nil {
			itemErr = callback(name, nil, itemErr)
		}
		if itemErr != nil {
			return itemErr
		}
	}
	return nil
}

// GetLock returns a copy of the path's lock or nil if it is unlocked.
func (session *Session) GetLock(_ context.Context, name string) (*svn.Lock, error) {
	session.repository.mu.RLock()
	defer session.repository.mu.RUnlock()
	return cloneLock(session.repository.locks["/"+join(session.base, name)]), nil
}

// GetLocks returns copies of locks selected by path and depth.
func (session *Session) GetLocks(_ context.Context, name string, depth svn.Depth) (map[string]*svn.Lock, error) {
	session.repository.mu.RLock()
	defer session.repository.mu.RUnlock()
	prefix := "/" + join(session.base, name)
	result := make(map[string]*svn.Lock)
	for lockPath, lock := range session.repository.locks {
		relative := strings.TrimPrefix(strings.TrimPrefix(lockPath, prefix), "/")
		if lockPath == prefix || depth == svn.DepthInfinity || (depth >= svn.DepthFiles && !strings.Contains(relative, "/")) {
			result[lockPath] = cloneLock(lock)
		}
	}
	return result, nil
}

// Replay drives editor with the changes from the preceding revision.
func (session *Session) Replay(ctx context.Context, revision, _ svn.Revnum, _ bool, editor delta.Editor) error {
	current, err := session.revision(revision)
	if err != nil {
		return err
	}
	previous := Revision{Root: Directory()}
	if revision > 0 {
		previous, _ = session.revision(revision - 1)
	}
	if err := editor.SetTargetRevision(ctx, revision); err != nil {
		return errctx.Wrap("set editor target revision", err)
	}
	return driveDiff(ctx, editor, previous.Root, current.Root, revision, true)
}

// ReplayRange replays each revision from start through end with its own editor.
func (session *Session) ReplayRange(ctx context.Context, start, end, low svn.Revnum, send bool, begin func(svn.Revnum, svn.Props) (delta.Editor, error), finish func(svn.Revnum, svn.Props, delta.Editor) error) error {
	for revision := start; revision <= end; revision++ {
		value, err := session.revision(revision)
		if err != nil {
			return err
		}
		editor, err := begin(revision, value.Props.Clone())
		if err != nil {
			return err
		}
		if err := session.Replay(ctx, revision, low, send, editor); err != nil {
			return err
		}
		if err := finish(revision, value.Props.Clone(), editor); err != nil {
			return err
		}
	}
	return nil
}

// Close is a no-op; the repository owns the in-memory state.
func (*Session) Close() error { return nil }

func (session *Session) revision(number svn.Revnum) (Revision, error) {
	session.repository.mu.RLock()
	defer session.repository.mu.RUnlock()
	if !number.IsValid() {
		number = svn.Revnum(len(session.repository.revisions) - 1)
	}
	if number < 0 || int64(number) >= int64(len(session.repository.revisions)) {
		return Revision{}, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, number)
	}
	return session.repository.revisions[number], nil
}

func (session *Session) node(name string, revision svn.Revnum) (*Node, svn.Revnum, error) {
	value, err := session.revision(revision)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	resolved := revision
	if !resolved.IsValid() {
		resolved = svn.Revnum(len(session.repository.revisions) - 1)
	}
	return findNode(value.Root, join(session.base, name)), resolved, nil
}

type report struct {
	session        *Session
	revision       svn.Revnum
	target         string
	source         string
	editor         delta.Editor
	depth          svn.Depth
	explicitSource bool
	skipText       bool
	entries        map[string]reportEntry
	done           bool
}

type reportEntry struct {
	revision       svn.Revnum
	source         string
	depth          svn.Depth
	empty, deleted bool
}

func (session *Session) newReporter(revision svn.Revnum, target, source string, depth svn.Depth, editor delta.Editor, explicitSource bool) (*report, error) {
	if editor == nil {
		return nil, fmt.Errorf("%w: nil editor", svn.ErrIncorrectParams)
	}
	return &report{session: session, revision: revision, target: target, source: source, editor: editor, depth: depth, explicitSource: explicitSource, entries: make(map[string]reportEntry)}, nil
}

func (report *report) SetPath(_ context.Context, name string, revision svn.Revnum, depth svn.Depth, startEmpty bool, _ string) error {
	report.entries[clean(name)] = reportEntry{revision: revision, source: join(join(report.session.base, report.target), name), depth: depth, empty: startEmpty}
	return nil
}

func (report *report) LinkPath(_ context.Context, name, rawURL string, revision svn.Revnum, depth svn.Depth, startEmpty bool, _ string) error {
	source, ok := relativeURL(report.session.repository.rootURL, rawURL)
	if !ok {
		return fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, rawURL)
	}
	report.entries[clean(name)] = reportEntry{revision: revision, source: source, depth: depth, empty: startEmpty}
	return nil
}

func (report *report) DeletePath(_ context.Context, name string) error {
	report.entries[clean(name)] = reportEntry{deleted: true}
	return nil
}

func (report *report) FinishReport(ctx context.Context) error {
	if report.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
	}
	report.done = true
	value, err := report.session.revision(report.revision)
	if err != nil {
		return err
	}
	incomingSource := report.source
	if root, ok := report.entries[""]; ok && root.source != "" && !report.explicitSource {
		incomingSource = root.source
	}
	target := findNode(value.Root, incomingSource)
	base, err := report.baseTree()
	if err != nil {
		return err
	}
	name := ""
	if report.target != "" || target != nil && target.Kind != svn.NodeDir || base != nil && base.Kind != svn.NodeDir {
		name = path.Base(report.target)
		if report.target == "" {
			name = path.Base(report.source)
		}
		base = parentDirectory(name, base)
		target = parentDirectory(name, target)
	}
	editor := delta.DepthFilter(report.editor, report.depth, name)
	return driveDiff(ctx, editor, base, target, report.revision, !report.skipText)
}

func parentDirectory(name string, child *Node) *Node {
	parent := Directory()
	if child != nil {
		parent.Children[name] = child
	}
	return parent
}

func (report *report) baseTree() (*Node, error) {
	base, err := report.baseRoot()
	if err != nil {
		return nil, err
	}
	// Apply parent entries before their children override individual paths.
	names := make([]string, 0, len(report.entries))
	for name := range report.entries {
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool { return strings.Count(names[i], "/") < strings.Count(names[j], "/") })
	if base == nil && len(names) != 0 {
		base = Directory()
	}
	for _, name := range names {
		node, err := report.entryNode(report.entries[name])
		if err != nil {
			return nil, err
		}
		if node == nil {
			removeNode(base, name)
		} else {
			setNode(base, name, node)
		}
	}
	return base, nil
}

func (report *report) baseRoot() (*Node, error) {
	root, ok := report.entries[""]
	if root.deleted && len(report.entries) == 1 && report.target != "" && report.revision > 0 {
		previous, err := report.session.revision(report.revision - 1)
		if err != nil {
			return nil, err
		}
		return cloneNode(findNode(previous.Root, report.source)), nil
	}
	if !ok || root.deleted || root.empty || root.depth == svn.DepthExclude {
		return nil, nil
	}
	base, err := report.entryNode(root)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = Directory()
	}
	return base, nil
}

func (report *report) entryNode(entry reportEntry) (*Node, error) {
	if entry.deleted {
		return nil, nil
	}
	value, err := report.session.revision(entry.revision)
	if err != nil {
		return nil, err
	}
	node := limitNodeDepth(cloneNode(findNode(value.Root, entry.source)), entry.depth)
	if node == nil || !entry.empty {
		return node, nil
	}
	if node.Kind == svn.NodeDir {
		return Directory(), nil
	}
	return File(nil), nil
}

func limitNodeDepth(node *Node, depth svn.Depth) *Node {
	if node == nil || node.Kind != svn.NodeDir {
		return node
	}
	switch depth {
	case svn.DepthInfinity, svn.DepthUnknown:
		return node
	case svn.DepthExclude:
		return nil
	case svn.DepthEmpty:
		clear(node.Children)
	case svn.DepthFiles, svn.DepthImmediates:
		for name, child := range node.Children {
			if child.Kind != svn.NodeDir {
				continue
			}
			if depth == svn.DepthFiles {
				delete(node.Children, name)
			} else {
				child.Children = make(map[string]*Node)
			}
		}
	}
	return node
}

func (report *report) AbortReport(context.Context) error {
	if report.done {
		return nil
	}
	report.done = true
	return nil
}

func driveDiff(ctx context.Context, editor delta.Editor, old, current *Node, revision svn.Revnum, text bool) error {
	if err := editor.SetTargetRevision(ctx, revision); err != nil {
		return errctx.Wrap("set editor target revision", err)
	}
	root, err := editor.OpenRoot(ctx, revision)
	if err != nil {
		return errctx.Wrap("open diff root", err)
	}
	if err := changeProps(ctx, root.ChangeProp, propsOf(old), propsOf(current)); err != nil {
		return err
	}
	if err := diffDir(ctx, root, old, current, "", revision, text); err != nil {
		_ = editor.AbortEdit(ctx)
		return err
	}
	if err := root.Close(ctx); err != nil {
		return errctx.Wrap("close diff root", err)
	}
	return errctx.Wrap("finish diff edit", editor.CloseEdit(ctx))
}

func diffDir(ctx context.Context, output delta.DirEditor, old, current *Node, prefix string, revision svn.Revnum, text bool) error {
	if old == nil {
		old = Directory()
	}
	if current == nil {
		current = Directory()
	}
	for _, name := range sortedChildren(old) {
		if current.Children[name] != nil {
			continue
		}
		if err := output.DeleteEntry(ctx, path.Join(prefix, name), revision-1); err != nil {
			return errctx.Wrap("delete removed entry", err)
		}
	}
	for _, name := range sortedChildren(current) {
		if err := diffEntry(ctx, output, old.Children[name], current.Children[name], path.Join(prefix, name), revision, text); err != nil {
			return err
		}
	}
	return nil
}

func diffEntry(ctx context.Context, output delta.DirEditor, before, next *Node, name string, revision svn.Revnum, text bool) error {
	if before != nil && before.Kind != next.Kind {
		if err := output.DeleteEntry(ctx, name, revision-1); err != nil {
			return errctx.Wrap("delete replaced entry", err)
		}
		before = nil
	}
	if next.Kind != svn.NodeDir {
		return diffFile(ctx, output, before, next, name, revision, text)
	}
	var child delta.DirEditor
	var err error
	if before == nil {
		child, err = output.AddDirectory(ctx, name, nil)
	} else {
		child, err = output.OpenDirectory(ctx, name, revision-1)
	}
	if err != nil {
		return errctx.Wrap("begin directory diff", err)
	}
	if err := changeProps(ctx, child.ChangeProp, propsOf(before), next.Props); err != nil {
		return err
	}
	if err := diffDir(ctx, child, before, next, name, revision, text); err != nil {
		return err
	}
	return errctx.Wrap("close diff directory", child.Close(ctx))
}

func diffFile(ctx context.Context, output delta.DirEditor, before, next *Node, name string, revision svn.Revnum, text bool) error {
	var file delta.FileEditor
	var err error
	if before == nil {
		file, err = output.AddFile(ctx, name, nil)
	} else {
		file, err = output.OpenFile(ctx, name, revision-1)
	}
	if err != nil {
		return errctx.Wrap("begin file diff", err)
	}
	if err := changeProps(ctx, file.ChangeProp, propsOf(before), next.Props); err != nil {
		return err
	}
	if before == nil || !bytes.Equal(before.Content, next.Content) {
		if err := sendTextDelta(ctx, file, before, next, text); err != nil {
			return err
		}
	}
	checksum := svn.Sum(svn.ChecksumMD5, next.Content)
	return errctx.Wrap("close diff file", file.Close(ctx, &checksum))
}

func sendTextDelta(ctx context.Context, file delta.FileEditor, before, next *Node, text bool) error {
	handler, err := file.ApplyTextDelta(ctx, checksumOf(before))
	if err != nil {
		return errctx.Wrap("begin text delta", err)
	}
	windows := delta.Windows()
	if text {
		windows = fullDelta(next.Content)
	}
	for {
		window, err := windows.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errctx.Wrap("read text delta window", err)
		}
		if err := handler.Window(window); err != nil {
			return errctx.Wrap("send text delta window", err)
		}
	}
	return errctx.Wrap("close text delta", handler.Close())
}

func changeProps(ctx context.Context, change func(context.Context, string, []byte) error, old, current svn.Props) error {
	names := make(map[string]bool)
	for name := range old {
		names[name] = true
	}
	for name := range current {
		names[name] = true
	}
	for name := range names {
		a, ok := old[name]
		b, exists := current[name]
		if ok != exists || !bytes.Equal(a, b) {
			if exists && b == nil {
				b = []byte{}
			}
			if err := change(ctx, name, b); err != nil {
				return err
			}
		}
	}
	return nil
}

func fullDelta(content []byte) delta.WindowReader {
	if len(content) == 0 {
		return delta.Windows()
	}
	return delta.Windows(delta.Window{TargetLength: len(content), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(content)}}, NewData: append([]byte(nil), content...)})
}

func checksumOf(node *Node) *svn.Checksum {
	if node == nil {
		return nil
	}
	checksum := svn.Sum(svn.ChecksumMD5, node.Content)
	return &checksum
}

func propsOf(node *Node) svn.Props {
	if node == nil {
		return nil
	}
	return node.Props
}

func findNode(root *Node, name string) *Node {
	if root == nil {
		return nil
	}
	name = clean(name)
	if name == "" {
		return root
	}
	current := root
	for _, part := range strings.Split(name, "/") {
		if current == nil || current.Kind != svn.NodeDir {
			return nil
		}
		current = current.Children[part]
	}
	return current
}

func setNode(root *Node, name string, node *Node) {
	parent, base := parentNode(root, name)
	if parent != nil {
		parent.Children[base] = node
	}
}

func removeNode(root *Node, name string) {
	parent, base := parentNode(root, name)
	if parent != nil {
		delete(parent.Children, base)
	}
}

func parentNode(root *Node, name string) (*Node, string) {
	parentName, base := path.Split(clean(name))
	return findNode(root, strings.TrimSuffix(parentName, "/")), base
}

func clean(name string) string {
	return strings.Trim(strings.TrimPrefix(path.Clean("/"+name), "/"), "/")
}
func join(first, second string) string { return clean(path.Join(first, second)) }
func sortedChildren(node *Node) []string {
	names := make([]string, 0)
	if node != nil {
		for name := range node.Children {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func nodeDirent(name string, node *Node) svn.Dirent {
	size := int64(0)
	if node.Kind == svn.NodeFile {
		size = int64(len(node.Content))
	}
	return svn.Dirent{Path: name, Kind: node.Kind, Size: size, HasProps: len(node.Props) > 0, CreatedRev: node.CreatedRev, Time: node.Time, LastAuthor: node.Author}
}

func maskDirent(value svn.Dirent, fields svn.DirentFields) svn.Dirent {
	if fields&svn.DirentKind == 0 {
		value.Kind = svn.NodeUnknown
	}
	if fields&svn.DirentSize == 0 {
		value.Size = 0
	}
	if fields&svn.DirentHasProps == 0 {
		value.HasProps = false
	}
	if fields&svn.DirentCreatedRev == 0 {
		value.CreatedRev = svn.InvalidRevnum
	}
	if fields&svn.DirentTime == 0 {
		value.Time = time.Time{}
	}
	if fields&svn.DirentLastAuthor == 0 {
		value.LastAuthor = ""
	}
	return value
}

func resolveRevision(value, fallback svn.Revnum) svn.Revnum {
	if value.IsValid() {
		return value
	}
	return fallback
}

func filterProps(props svn.Props, names []string) svn.Props {
	if names == nil {
		return props.Clone()
	}
	result := make(svn.Props)
	for _, name := range names {
		if value, ok := props[name]; ok {
			result[name] = append([]byte(nil), value...)
		}
	}
	return result
}

func logMatches(changes []svn.ChangedPath, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	for _, change := range changes {
		for _, filter := range paths {
			filter = clean(filter)
			changed := clean(change.Path)
			if changed == filter || strings.HasPrefix(changed, filter+"/") || strings.HasPrefix(filter, changed+"/") {
				return true
			}
		}
	}
	return false
}

func collectMergeinfo(result map[string]mergeinfo.Mergeinfo, prefix string, node *Node) {
	if node == nil {
		return
	}
	if raw, ok := node.Props["svn:mergeinfo"]; ok {
		if parsed, err := mergeinfo.Parse(string(raw)); err == nil {
			result[prefix] = parsed
		}
	}
	for name, child := range node.Children {
		collectMergeinfo(result, path.Join(prefix, name), child)
	}
}

func relativeURL(root, raw string) (string, bool) {
	root = strings.TrimSuffix(root, "/")
	raw = strings.TrimSuffix(raw, "/")
	if raw == root {
		return "", true
	}
	if strings.HasPrefix(raw, root+"/") {
		return strings.TrimPrefix(raw, root+"/"), true
	}
	return "", false
}

func cloneRevision(value Revision) Revision {
	return Revision{Root: cloneNode(value.Root), Props: value.Props.Clone(), Time: value.Time, Changes: append([]svn.ChangedPath(nil), value.Changes...)}
}

func cloneNode(node *Node) *Node {
	if node == nil {
		return nil
	}
	cloned := &Node{Kind: node.Kind, Props: node.Props.Clone(), Content: append([]byte(nil), node.Content...), CreatedRev: node.CreatedRev, Time: node.Time, Author: node.Author}
	if node.Children != nil {
		cloned.Children = make(map[string]*Node, len(node.Children))
		for name, child := range node.Children {
			cloned.Children[name] = cloneNode(child)
		}
	}
	return cloned
}

func stampMetadata(node *Node, revision svn.Revnum, date time.Time, author string) {
	if node == nil {
		return
	}
	if !node.CreatedRev.IsValid() {
		node.CreatedRev = revision
	}
	if node.Time.IsZero() {
		node.Time = date
	}
	if node.Author == "" {
		node.Author = author
	}
	for _, child := range node.Children {
		stampMetadata(child, revision, date, author)
	}
}

func cloneLock(lock *svn.Lock) *svn.Lock {
	if lock == nil {
		return nil
	}
	cloned := *lock
	return &cloned
}
