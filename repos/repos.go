package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// HookFunc executes a repository hook in-process instead of spawning <repo>/hooks/* scripts.
type HookFunc func(ctx context.Context, name string, arguments []string, stdin []byte) (string, error)

// Repository coordinates filesystem access, hooks and history authorization.
// Views created by With methods share the underlying filesystem.
type Repository struct {
	path                            string
	fs                              fs.FS
	user                            *string
	capabilities                    string
	hooksEnv                        string
	hookRunner                      HookFunc
	skipPreRevprop, skipPostRevprop bool
	readHistory                     func(context.Context, string) (bool, error)
}

// WithHookRunner returns a view that dispatches repository hooks to fn in-process.
func (repository Repository) WithHookRunner(fn HookFunc) *Repository {
	repository.hookRunner = fn
	return &repository
}

// WithRevpropHooks returns a view selecting the pre- and post-revprop-change
// hooks for ChangeRevisionProp. Both default to true. With pre false, even
// an installed veto hook is skipped. Keep such views private to trusted callers.
func (repository Repository) WithRevpropHooks(pre, post bool) *Repository {
	repository.skipPreRevprop, repository.skipPostRevprop = !pre, !post
	return &repository
}

// WithUser returns a view that attributes writes to name, overriding supplied
// authors and lock owners. An empty name is anonymous. Without this view,
// callers supply authors and lock owners, and revprop and unlock hooks get "".
func (repository Repository) WithUser(name string) *Repository {
	repository.user = &name
	return &repository
}

// WithClientCapabilities returns a view advertising the given capabilities
// to start-commit in client order. The default is none.
func (repository Repository) WithClientCapabilities(capabilities []string) *Repository {
	repository.capabilities = strings.Join(capabilities, ":")
	return &repository
}

// Username returns the identity set by WithUser, or "" for anonymous or unset.
func (repository *Repository) Username() string {
	if repository.user != nil {
		return *repository.user
	}
	return ""
}

// CreateOptions selects the FSFS storage format, sharding and compression.
type CreateOptions struct {
	Format      int
	ShardSize   int64
	Compression fsfs.Compression
}

// Create initializes an FSFS repository at repositoryPath and opens it.
func Create(ctx context.Context, repositoryPath string, options CreateOptions) (*Repository, error) {
	filesystem, err := fsfs.Create(ctx, repositoryPath, fsfs.CreateOptions{Format: options.Format, ShardSize: options.ShardSize, Compression: options.Compression})
	if err != nil {
		return nil, errctx.Wrap("create FSFS repository", err)
	}
	return &Repository{path: filesystem.Path(), fs: filesystem}, nil
}

// Open opens an existing repository using a registered filesystem backend.
func Open(ctx context.Context, repositoryPath string) (*Repository, error) {
	filesystem, err := fs.Open(ctx, repositoryPath)
	if err != nil {
		return nil, errctx.Wrap("open repository filesystem", err)
	}
	return &Repository{path: filesystem.Path(), fs: filesystem}, nil
}

// OpenOptions configures OpenWithOptions.
type OpenOptions struct {
	Cache *fsfs.Cache

	// RepCacheDriver selects the database/sql driver for db/rep-cache.db.
	// Empty defaults to "sqlite". repos.Open and ra.Open with file:// URLs
	// use the driver registered under "sqlite". For a per-repository name
	// over file://, pass the result of repos.OpenWithOptions to ralocal.NewSession.
	// See fsfs.OpenOptions for the driver contract.
	RepCacheDriver string
}

// OpenWithCache opens an FSFS repository sharing cache across handles.
// If cache is nil, OpenWithCache behaves like Open.
func OpenWithCache(ctx context.Context, repositoryPath string, cache *fsfs.Cache) (*Repository, error) {
	return OpenWithOptions(ctx, repositoryPath, OpenOptions{Cache: cache})
}

// OpenWithOptions opens a repository with explicit FSFS cache and rep-cache
// SQLite driver settings. When opts is zero, OpenWithOptions behaves like Open.
func OpenWithOptions(ctx context.Context, repositoryPath string, opts OpenOptions) (*Repository, error) {
	if opts == (OpenOptions{}) {
		return Open(ctx, repositoryPath)
	}
	filesystem, err := fsfs.OpenWithOptions(ctx, repositoryPath, fsfs.OpenOptions{
		Cache:          opts.Cache,
		RepCacheDriver: opts.RepCacheDriver,
	})
	if err != nil {
		return nil, errctx.Wrap("open FSFS repository with options", err)
	}
	return &Repository{path: filesystem.Path(), fs: filesystem}, nil
}

// Close releases storage resources shared with views of this repository.
func (repository *Repository) Close() error {
	if closer, ok := repository.fs.(io.Closer); ok {
		return errctx.Wrap("close repository filesystem", closer.Close())
	}
	return nil
}

// Path returns the repository directory on disk.
func (repository *Repository) Path() string { return repository.path }

// URL returns the repository file URL, or an empty string if conversion fails.
func (repository *Repository) URL() string {
	value, err := svnpath.DirentToFileURL(repository.path)
	if err != nil {
		return ""
	}
	return value
}

// UUID returns the repository identifier stored by the filesystem.
func (repository *Repository) UUID(ctx context.Context) (string, error) {
	uuid, err := repository.fs.UUID(ctx)
	return uuid, errctx.Wrap("read repository UUID", err)
}

func (repository *Repository) applyLoadUUID(ctx context.Context, uuid string, action UUIDAction, youngest svn.Revnum) error {
	if action == UUIDIgnore || action == UUIDDefault && youngest != 0 {
		return nil
	}
	if filesystem, ok := repository.fs.(*fsfs.FS); ok {
		return errctx.Wrap("set loaded repository UUID", filesystem.SetUUID(ctx, uuid))
	}
	return fmt.Errorf("%w: filesystem does not support changing UUID", svn.ErrFSUnsupportedFormat)
}

// Youngest returns the most recently committed revision number.
func (repository *Repository) Youngest(ctx context.Context) (svn.Revnum, error) {
	revision, err := repository.fs.YoungestRevision(ctx)
	return revision, errctx.Wrap("read youngest revision", err)
}

// RevisionProps returns the revision properties visible to this history view.
func (repository *Repository) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	access, err := repository.revisionAccess(ctx, revision)
	if err != nil {
		return nil, err
	}
	return repository.visibleProps(ctx, revision, access)
}

// ChangeRevisionProp sets or deletes a revision property, running the enabled hooks.
// Unless dontCare is true, the current value must match oldValue.
func (repository *Repository) ChangeRevisionProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_change_rev_prop4.
	access, err := repository.revisionAccess(ctx, revision)
	if err != nil {
		return err
	}
	if access != fullAccess {
		return svn.ErrAuthzUnreadable
	}
	if validateWritePropErr := ValidateWriteProp(name, value); validateWritePropErr != nil {
		return validateWritePropErr
	}
	if dontCare {
		properties, readErr := repository.fs.RevisionProps(ctx, revision)
		if readErr != nil {
			return errctx.Wrap("read old revision property", readErr)
		}
		oldValue = properties[name]
	}
	action := "M"
	if value == nil {
		action = "D"
	} else if oldValue == nil {
		action = "A"
	}
	arguments := []string{repository.path, fmt.Sprint(revision), repository.Username(), name, action}
	if !repository.skipPreRevprop {
		if _, runHookErr := repository.RunHook(ctx, "pre-revprop-change", arguments, value); runHookErr != nil {
			return runHookErr
		}
	}
	if err = repository.fs.ChangeRevisionProp(ctx, revision, name, value, oldValue, false); err != nil {
		return errctx.Wrap("change revision property", err)
	}
	if !repository.skipPostRevprop {
		postCtx, cancel := postHookContext(ctx)
		defer cancel()
		_, err = repository.RunHook(postCtx, "post-revprop-change", arguments, oldValue)
	}
	return err
}

// GetLock looks up the lock on nodePath.
func (repository *Repository) GetLock(ctx context.Context, nodePath string) (*svn.Lock, error) {
	lock, err := repository.fs.GetLock(ctx, nodePath)
	return lock, errctx.Wrap("read repository lock", err)
}

// GetLocks lists locks at and below nodePath up to the requested depth.
func (repository *Repository) GetLocks(ctx context.Context, nodePath string, depth svn.Depth) (map[string]*svn.Lock, error) {
	locks, err := repository.fs.GetLocks(ctx, nodePath, depth)
	return locks, errctx.Wrap("list repository locks", err)
}

// Root returns the filesystem root and resolved revision number for revision.
func (repository *Repository) Root(ctx context.Context, revision svn.Revnum) (fs.Root, svn.Revnum, error) {
	resolved, err := repository.ResolveRevision(ctx, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	root, err := repository.fs.RevisionRoot(ctx, resolved)
	return root, resolved, errctx.Wrap("open resolved revision root", err)
}

// ResolveRevision checks that revision exists, treating an invalid number as HEAD.
func (repository *Repository) ResolveRevision(ctx context.Context, revision svn.Revnum) (svn.Revnum, error) {
	if revision.IsValid() {
		youngest, err := repository.Youngest(ctx)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if revision > youngest {
			return svn.InvalidRevnum, fmt.Errorf("%w: revision %d", svn.ErrFSNoSuchRevision, revision)
		}
		return revision, nil
	}
	return repository.Youngest(ctx)
}

// DatedRevision finds the youngest revision at or before date, falling back to r0.
func (repository *Repository) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	low, high := svn.Revnum(0), youngest
	for low <= high {
		middle := low + (high-low)/2
		props, err := repository.RevisionProps(ctx, middle)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		stamp, err := revisionDate(props)
		if err != nil || stamp.After(date) {
			high = middle - 1
		} else {
			low = middle + 1
		}
	}
	if high < 0 {
		return 0, nil
	}
	return high, nil
}

// Dirent returns the requested fields for nodePath, or nil for a missing node.
func (repository *Repository) Dirent(ctx context.Context, root fs.Root, nodePath string, fields svn.DirentFields) (*svn.Dirent, error) {
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil || kind == svn.NodeNone {
		return nil, errctx.Wrap("check directory entry", err)
	}
	entry := &svn.Dirent{Path: path.Base(nodePath), Kind: kind, CreatedRev: svn.InvalidRevnum}
	if fields&svn.DirentSize != 0 && kind == svn.NodeFile {
		entry.Size, err = root.FileLength(ctx, nodePath)
	}
	if err == nil && fields&svn.DirentHasProps != 0 {
		var props svn.Props
		props, err = root.NodeProps(ctx, nodePath)
		entry.HasProps = len(props) != 0
	}
	if err == nil && fields&svn.DirentCreatedRev != 0 {
		entry.CreatedRev, err = root.NodeCreatedRevision(ctx, nodePath)
	}
	if err == nil && fields&(svn.DirentTime|svn.DirentLastAuthor) != 0 {
		err = repository.direntRevProps(ctx, root, nodePath, fields, entry)
	}
	if fields&svn.DirentKind == 0 {
		entry.Kind = svn.NodeUnknown
	}
	return entry, err
}

func (repository *Repository) direntRevProps(ctx context.Context, root fs.Root, nodePath string, fields svn.DirentFields, entry *svn.Dirent) error {
	created := entry.CreatedRev
	if !created.IsValid() {
		var err error
		created, err = root.NodeCreatedRevision(ctx, nodePath)
		if err != nil {
			return errctx.Wrap("find directory entry revision", err)
		}
	}
	props, err := repository.RevisionProps(ctx, created)
	if fields&svn.DirentLastAuthor != 0 {
		entry.LastAuthor = strings.TrimSpace(string(props["svn:author"]))
	}
	if fields&svn.DirentTime != 0 {
		entry.Time, err = revisionDate(props)
	}
	return err
}

func (repository *Repository) revisionChanges(ctx context.Context, rev svn.Revnum) (fs.Root, map[string]fs.PathChange, error) {
	root, _, err := repository.Root(ctx, rev)
	if err != nil {
		return nil, nil, err
	}
	changes, err := root.PathsChanged(ctx)
	return root, changes, errctx.Wrap("read revision changes", err)
}

type mergeinfoChange struct {
	added   mergeinfo.Rangelist
	deleted mergeinfo.Rangelist
}

// MergeinfoChanges collects ranges added to or removed from the effective mergeinfo of the targets.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): get_merged_mergeinfo.
func (repository *Repository) MergeinfoChanges(ctx context.Context, revision svn.Revnum, targetPaths []string) (map[string]mergeinfo.Rangelist, error) {
	result := make(mergeinfo.Mergeinfo)
	if revision == 0 {
		return result, nil
	}
	current, changes, err := repository.revisionChanges(ctx, revision)
	if err != nil {
		return nil, err
	}
	for _, target := range targetPaths {
		name := "/" + clean(target)
		for changed, c := range changes {
			if !c.PropsModified || !svnpath.FspathIsAncestor(changed, name) {
				continue
			}
			delta, diffErr := repository.targetMergeinfoChanges(ctx, current, revision, name)
			if diffErr != nil {
				return nil, diffErr
			}
			if delta != nil {
				result = mergeinfo.Merge(result, delta)
			}
			break
		}
	}
	return result, nil
}

func (repository *Repository) targetMergeinfoChanges(ctx context.Context, current fs.Root, revision svn.Revnum, name string) (mergeinfo.Mergeinfo, error) {
	previous, _, err := repository.Root(ctx, revision-1)
	if err != nil {
		return nil, err
	}
	kind, err := previous.CheckPath(ctx, name)
	if err != nil || kind == svn.NodeNone {
		return nil, errctx.Wrap("check previous mergeinfo target", err)
	}
	before, after, err := inheritedMergeinfoPair(ctx, previous, current, name)
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	deleted, added := mergeinfo.Diff(before, after, false)
	return mergeinfo.Merge(added, deleted), nil
}

func inheritedMergeinfoPair(ctx context.Context, previous, current fs.Root, name string) (mergeinfo.Mergeinfo, mergeinfo.Mergeinfo, error) {
	before, err := inheritedMergeinfo(ctx, previous, name)
	if err != nil {
		return nil, nil, err
	}
	after, err := inheritedMergeinfo(ctx, current, name)
	return before, after, err
}

func inheritedMergeinfo(ctx context.Context, root fs.Root, name string) (mergeinfo.Mergeinfo, error) {
	name = "/" + clean(name)
	for parent := name; ; parent = path.Dir(parent) {
		info, err := nodeMergeinfo(ctx, root, parent)
		if err != nil {
			return nil, err
		}
		if info != nil {
			if parent == name {
				return info, nil
			}
			return adjustMergeinfo(info, strings.TrimPrefix(name, parent)), nil
		}
		if parent == "/" {
			return nil, nil
		}
	}
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): fs_mergeinfo_changed, get_combined_mergeinfo_changes.
func (repository *Repository) mergeinfoChanges(ctx context.Context, current fs.Root, changes map[string]fs.PathChange, targetPaths []string) (map[string]mergeinfoChange, error) {
	revision := current.Revision()
	previous, _, err := repository.Root(ctx, revision-1)
	if err != nil {
		return nil, err
	}
	diff := mergeinfoComparison{previous: previous, current: current, targets: targetPaths, result: make(map[string]mergeinfoChange)}
	for changedPath, change := range changes {
		if !change.PropsModified || change.Kind == fs.ChangeDelete {
			continue
		}
		base, basePath, baseErr := repository.mergeinfoBase(ctx, previous, current, revision, changedPath, change)
		if baseErr != nil {
			return nil, baseErr
		}
		before, err := nodeMergeinfo(ctx, base, basePath)
		var after mergeinfo.Mergeinfo
		if err == nil {
			after, err = nodeMergeinfo(ctx, current, changedPath)
		}
		if errors.Is(err, svn.ErrMergeinfoParseError) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err = diff.collect(ctx, base, basePath, changedPath, before, after); err != nil {
			return nil, err
		}
	}
	return diff.result, nil
}

// Compare a copied node against its source, including copies of its parent.
func (repository *Repository) mergeinfoBase(ctx context.Context, previous, current fs.Root, revision svn.Revnum, changedPath string, change fs.PathChange) (fs.Root, string, error) {
	if change.Kind == fs.ChangeAdd || change.Kind == fs.ChangeReplace {
		if !change.CopyFromRev.IsValid() {
			return nil, changedPath, nil
		}
		base, _, err := repository.Root(ctx, change.CopyFromRev)
		return base, change.CopyFromPath, err
	}
	if change.Kind == fs.ChangeModify {
		appeared, prev, err := repository.previousLocation(ctx, current, changedPath)
		if err != nil {
			return nil, "", err
		}
		if appeared == revision {
			base, _, rootErr := repository.Root(ctx, prev.Revision)
			return base, prev.Path, rootErr
		}
	}
	return previous, changedPath, nil
}

type mergeinfoComparison struct {
	previous, current fs.Root
	targets           []string
	result            map[string]mergeinfoChange
}

func (diff *mergeinfoComparison) collect(ctx context.Context, base fs.Root, basePath, changedPath string, before, after mergeinfo.Mergeinfo) error {
	var err error
	if before == nil && after == nil {
		return nil
	}
	if before == nil && base != nil {
		before, err = inheritedMergeinfo(ctx, base, basePath)
	} else if after == nil {
		after, err = inheritedMergeinfo(ctx, diff.current, changedPath)
	}
	if err != nil {
		return err
	}
	for _, target := range diff.targets {
		if svnpath.FspathIsAncestor(target, changedPath) {
			diff.addRanges(before, after)
			continue
		}
		// Issue #4022: a first inherited mergeinfo value isn't a merge on the child.
		if len(before) == 0 || !svnpath.FspathIsAncestor(changedPath, target) {
			continue
		}
		from, to, err := inheritedMergeinfoPair(ctx, diff.previous, diff.current, target)
		if err != nil {
			return err
		}
		diff.addRanges(from, to)
	}
	return nil
}

func (diff *mergeinfoComparison) addRanges(from, to mergeinfo.Mergeinfo) {
	deleted, added := mergeinfo.Diff(from, to, false)
	for source, ranges := range added {
		item := diff.result[source]
		item.added = mergeinfo.MergeRangelists(item.added, ranges)
		diff.result[source] = item
	}
	for source, ranges := range deleted {
		item := diff.result[source]
		item.deleted = mergeinfo.MergeRangelists(item.deleted, ranges)
		diff.result[source] = item
	}
}

func nodeMergeinfo(ctx context.Context, root fs.Root, nodePath string) (mergeinfo.Mergeinfo, error) {
	if root == nil {
		return nil, nil
	}
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil || kind == svn.NodeNone {
		return nil, errctx.Wrap("check mergeinfo path", err)
	}
	props, err := root.NodeProps(ctx, nodePath)
	if err != nil {
		return nil, errctx.Wrap("read mergeinfo properties", err)
	}
	raw, found := props["svn:mergeinfo"]
	if !found {
		return nil, nil
	}
	info, err := mergeinfo.Parse(string(raw))
	return info, errctx.Wrap("parse node mergeinfo", err)
}

// GetDeletedRev finds the first revision that deleted or replaced nodePath in the range.
// It returns svn.InvalidRevnum if no such change is found.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_deleted_rev.
func (repository *Repository) GetDeletedRev(ctx context.Context, nodePath string, peg, end svn.Revnum) (svn.Revnum, error) {
	if !peg.IsValid() || !end.IsValid() {
		return svn.InvalidRevnum, svn.ErrFSNoSuchRevision
	}
	if peg > end {
		peg, end = end, peg
	}
	_, exists, err := repository.pathAtRevision(ctx, nodePath, peg)
	if err != nil || !exists {
		return svn.InvalidRevnum, err
	}
	if gone, err := repository.deletedAt(ctx, nodePath, peg, end); err != nil || !gone {
		return svn.InvalidRevnum, err
	}
	for lo := peg; end-lo > 1; {
		mid := lo + (end-lo)/2
		gone, err := repository.deletedAt(ctx, nodePath, peg, mid)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if gone {
			end = mid
		} else {
			lo = mid
		}
	}
	return end, nil
}

func (repository *Repository) pathAtRevision(ctx context.Context, name string, rev svn.Revnum) (fs.Root, bool, error) {
	root, err := repository.fs.RevisionRoot(ctx, rev)
	if err != nil {
		return nil, false, errctx.Wrap("open path history revision", err)
	}
	kind, err := root.CheckPath(ctx, name)
	return root, kind != svn.NodeNone, errctx.Wrap("check historical path", err)
}

// At the same path, a new origin or a later copy (even of itself)
// means the original node has been replaced.
func (repository *Repository) deletedAt(ctx context.Context, nodePath string, peg, rev svn.Revnum) (bool, error) {
	root, exists, err := repository.pathAtRevision(ctx, nodePath, rev)
	if err != nil || !exists {
		return true, err
	}
	_, copied, err := root.ClosestCopy(ctx, nodePath)
	if err != nil || copied > peg {
		return true, errctx.Wrap("check for replacement by copy", err)
	}
	origin, err := root.NodeOrigin(ctx, nodePath)
	return origin > peg, errctx.Wrap("check replacement origin", err)
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos__prev_location
func (repository *Repository) previousLocation(ctx context.Context, root fs.Root, name string) (svn.Revnum, fs.HistoryEntry, error) {
	copyPath, appeared, err := root.ClosestCopy(ctx, name)
	if err != nil || !appeared.IsValid() {
		return svn.InvalidRevnum, fs.HistoryEntry{}, errctx.Wrap("find previous location copy", err)
	}
	// ClosestCopy can report a parent directory copied before this child was added.
	origin, err := root.NodeOrigin(ctx, name)
	if err != nil || origin >= appeared {
		return svn.InvalidRevnum, fs.HistoryEntry{}, errctx.Wrap("read node origin before copy", err)
	}
	return repository.copyLocation(ctx, name, copyPath, appeared)
}

func (repository *Repository) copyLocation(ctx context.Context, name, copyPath string, appeared svn.Revnum) (svn.Revnum, fs.HistoryEntry, error) {
	dst, err := repository.fs.RevisionRoot(ctx, appeared)
	if err != nil {
		return svn.InvalidRevnum, fs.HistoryEntry{}, errctx.Wrap("open copy destination revision", err)
	}
	changes, err := dst.PathsChanged(ctx)
	if err != nil {
		return svn.InvalidRevnum, fs.HistoryEntry{}, errctx.Wrap("look up copy source", err)
	}
	change, ok := changes[copyPath]
	if !ok {
		change = changes[clean(copyPath)]
	}
	if change.CopyFromPath == "" || !change.CopyFromRev.IsValid() || change.CopyFromRev >= appeared {
		return svn.InvalidRevnum, fs.HistoryEntry{}, fmt.Errorf("%w: invalid copy source for %s@%d", svn.ErrFSCorrupt, copyPath, appeared)
	}
	source := path.Join("/", change.CopyFromPath, strings.TrimPrefix(name, copyPath))
	return appeared, fs.HistoryEntry{Path: source, Revision: change.CopyFromRev}, nil
}

// GetLocations traces nodePath at peg through copies to the requested revisions.
// Revisions outside its visible history are omitted.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_trace_node_locations
func (repository *Repository) GetLocations(ctx context.Context, nodePath string, peg svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	root, peg, err := repository.Root(ctx, peg)
	if err != nil {
		return nil, err
	}
	name := "/" + clean(nodePath)
	if requireReadableErr := repository.requireReadable(ctx, name); requireReadableErr != nil {
		return nil, requireReadableErr
	}
	pending := slices.Clone(revisions)
	slices.Sort(pending)
	slices.Reverse(pending)
	root, pending, err = repository.youngestDescendant(ctx, root, name, peg, pending)
	if err != nil {
		return nil, err
	}
	if requireReadableErr := repository.requireReadable(ctx, name); requireReadableErr != nil {
		return nil, requireReadableErr
	}
	return repository.traceLocations(ctx, root, name, pending)
}

// Start at the youngest requested descendant of the peg, if any.
func (repository *Repository) youngestDescendant(ctx context.Context, root fs.Root, name string, peg svn.Revnum, pending []svn.Revnum) (fs.Root, []svn.Revnum, error) {
	for len(pending) > 0 && pending[0] > peg {
		future, err := repository.fs.RevisionRoot(ctx, pending[0])
		if err != nil {
			return nil, nil, errctx.Wrap("open candidate descendant", err)
		}
		history, err := future.NodeHistory(ctx, name, true)
		if err != nil {
			return nil, nil, errctx.Wrap("trace candidate history", err)
		}
		i := slices.IndexFunc(history, func(entry fs.HistoryEntry) bool { return entry.Revision <= peg })
		if i >= 0 && history[i].Path == name {
			root = future
		}
		if root.Revision() > peg {
			break
		}
		pending = pending[1:]
	}
	return root, pending, nil
}

func (repository *Repository) traceLocations(ctx context.Context, root fs.Root, name string, pending []svn.Revnum) (map[svn.Revnum]string, error) {
	result := make(map[svn.Revnum]string)
	for len(pending) > 0 {
		appeared, prev, err := repository.previousLocation(ctx, root, name)
		if err != nil {
			return nil, err
		}
		if !appeared.IsValid() {
			break
		}
		pending = recordCopyLocations(result, pending, name, appeared, prev.Revision)
		name = prev.Path
		ok, err := repository.readable(ctx, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return result, nil
		}
		root, err = repository.fs.RevisionRoot(ctx, prev.Revision)
		if err != nil {
			return nil, errctx.Wrap("open previous location", err)
		}
	}
	return repository.traceNodeID(ctx, root, name, pending, result)
}

// Record revisions on the copy and skip the gap back to its source.
func recordCopyLocations(result map[svn.Revnum]string, pending []svn.Revnum, name string, appeared, source svn.Revnum) []svn.Revnum {
	for len(pending) > 0 && pending[0] >= appeared {
		result[pending[0]] = name
		pending = pending[1:]
	}
	for len(pending) > 0 && pending[0] > source {
		pending = pending[1:]
	}
	return pending
}

func (repository *Repository) traceNodeID(ctx context.Context, root fs.Root, name string, pending []svn.Revnum, result map[svn.Revnum]string) (map[svn.Revnum]string, error) {
	id, err := root.NodeID(ctx, name)
	if err != nil {
		return nil, errctx.Wrap("read location node ID", err)
	}
	for _, rev := range pending {
		candidate, exists, err := repository.pathAtRevision(ctx, name, rev)
		if err != nil {
			return nil, err
		}
		if !exists {
			break
		}
		other, err := candidate.NodeID(ctx, name)
		if err != nil {
			return nil, errctx.Wrap("read candidate location node ID", err)
		}
		if other != id {
			break
		}
		result[rev] = name
	}
	return result, nil
}

// GetLocationSegments reports contiguous path ranges from start back to end.
// Gaps between a copy and its source are reported with an empty path.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_node_location_segments
func (repository *Repository) GetLocationSegments(ctx context.Context, nodePath string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	root, peg, err := repository.Root(ctx, peg)
	if err != nil {
		return err
	}
	start, end = resolve(start, peg), resolve(end, 0)
	if start > peg || end > start {
		return fmt.Errorf("%w: range %d:%d at peg %d", svn.ErrFSNoSuchRevision, start, end, peg)
	}
	send := func(name string, lo, hi svn.Revnum) error {
		lo, hi = max(lo, end), min(hi, start)
		if lo > hi {
			return nil
		}
		return handler(ra.LocationSegment{Path: clean(name), RangeStart: lo, RangeEnd: hi})
	}
	name := "/" + clean(nodePath)
	if err := repository.requireReadable(ctx, name); err != nil {
		return err
	}
	for root.Revision() >= end {
		ok, err := repository.readable(ctx, name)
		if err != nil || !ok {
			return err
		}
		prev, err := repository.sendLocationSegment(ctx, root, name, send)
		if err != nil || !prev.Revision.IsValid() {
			return err
		}
		name = prev.Path
		root, err = repository.fs.RevisionRoot(ctx, prev.Revision)
		if err != nil {
			return errctx.Wrap("open previous segment revision", err)
		}
	}
	return nil
}

func (repository *Repository) sendLocationSegment(ctx context.Context, root fs.Root, name string, send func(string, svn.Revnum, svn.Revnum) error) (fs.HistoryEntry, error) {
	appeared, prev, err := repository.previousLocation(ctx, root, name)
	if err != nil {
		return fs.HistoryEntry{}, err
	}
	if !appeared.IsValid() {
		origin, originErr := root.NodeOrigin(ctx, name)
		if originErr != nil {
			return fs.HistoryEntry{}, errctx.Wrap("find first location segment", originErr)
		}
		return fs.HistoryEntry{Revision: svn.InvalidRevnum}, send(name, origin, root.Revision())
	}
	if err = send(name, appeared, root.Revision()); err != nil {
		return fs.HistoryEntry{}, err
	}
	return prev, send("", prev.Revision+1, appeared-1)
}

// GetInheritedProps lists nonempty ancestor properties from the root down, excluding nodePath.
func (repository *Repository) GetInheritedProps(ctx context.Context, nodePath string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	root, _, err := repository.Root(ctx, revision)
	if err != nil {
		return nil, err
	}
	result := make([]ra.InheritedProps, 0)
	// libsvn_repos/fs-wrap.c:1070 stops before taking the dirname of root.
	nodePath = clean(nodePath)
	if nodePath == "" {
		return result, nil
	}
	parts := strings.Split(nodePath, "/")
	for index := 0; index < len(parts); index++ {
		ancestor := strings.Join(parts[:index], "/")
		props, err := root.NodeProps(ctx, ancestor)
		if err != nil {
			return nil, errctx.Wrap("read ancestor properties", err)
		}
		if len(props) != 0 {
			result = append(result, ra.InheritedProps{Path: ancestor, Props: props})
		}
	}
	return result, nil
}

// FSFS tree.c: get_mergeinfo_for_path_internal calls svn_mergeinfo_inheritable2
// and svn_fs__append_to_merged_froms only when inheriting from an ancestor.
func adjustMergeinfo(info mergeinfo.Mergeinfo, suffix string) mergeinfo.Mergeinfo {
	result := make(mergeinfo.Mergeinfo)
	for source, ranges := range mergeinfo.InheritableMergeinfo(info) {
		result[path.Join(source, suffix)] = ranges
	}
	return result
}

// GetMergeinfo returns mergeinfo for paths under the requested inheritance rules.
// If descendants is true, it also includes explicit mergeinfo below each target.
func (repository *Repository) GetMergeinfo(ctx context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	root, _, err := repository.Root(ctx, revision)
	if err != nil {
		return nil, err
	}
	result := make(map[string]mergeinfo.Mergeinfo)
	for _, nodePath := range paths {
		target := clean(nodePath)
		info, lookupErr := mergeinfoForPath(ctx, root, target, inheritance)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if info != nil {
			result[nodePath] = info
		}
		if descendants {
			catalog, err := root.Mergeinfo(ctx, target, true)
			if err != nil {
				return nil, errctx.Wrap("read descendant mergeinfo", err)
			}
			// Root.Mergeinfo includes the target; only children are explicit here.
			delete(catalog, target)
			maps.Copy(result, catalog)
		}
	}
	return result, nil
}

func mergeinfoForPath(ctx context.Context, root fs.Root, target string, inheritance mergeinfo.Inheritance) (mergeinfo.Mergeinfo, error) {
	for current := target; ; current = clean(path.Dir("/" + current)) {
		props, err := root.NodeProps(ctx, current)
		if err != nil {
			return nil, errctx.Wrap("read mergeinfo ancestor properties", err)
		}
		raw, ok := props["svn:mergeinfo"]
		if ok && (current != target || inheritance != mergeinfo.InheritanceNearestAncestor) {
			return parsePathMergeinfo(raw, current, target)
		}
		if inheritance == mergeinfo.InheritanceExplicit || current == "" {
			return nil, nil
		}
	}
}

func parsePathMergeinfo(raw []byte, current, target string) (mergeinfo.Mergeinfo, error) {
	info, err := mergeinfo.Parse(string(raw))
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil // FSFS issue #3896: invalid mergeinfo masks ancestors.
	}
	if err != nil {
		return nil, errctx.Wrap("parse path mergeinfo", err)
	}
	if current != target {
		info = adjustMergeinfo(info, strings.TrimPrefix(target, current))
	}
	return info, nil
}

func revisionDate(props svn.Props) (time.Time, error) {
	value := strings.TrimSpace(string(props["svn:date"]))
	if value == "" {
		return time.Time{}, nil
	}
	date, err := svn.ParseDate(value)
	return date, errctx.Wrap("parse revision date", err)
}

func resolve(value, fallback svn.Revnum) svn.Revnum {
	if value.IsValid() {
		return value
	}
	return fallback
}

func clean(value string) string {
	return strings.Trim(strings.TrimPrefix(path.Clean("/"+value), "/"), "/")
}

func filterProps(properties svn.Props, names []string) svn.Props {
	if names == nil {
		return properties.Clone()
	}
	result := make(svn.Props)
	for _, name := range names {
		if value, ok := properties[name]; ok {
			result[name] = append([]byte(nil), value...)
		}
	}
	return result
}

func svnChanges(changes map[string]fs.PathChange) []svn.ChangedPath {
	result := make([]svn.ChangedPath, 0, len(changes))
	for _, change := range changes {
		action := svn.LogModified
		switch change.Kind {
		case fs.ChangeAdd:
			action = svn.LogAdded
		case fs.ChangeDelete:
			action = svn.LogDeleted
		case fs.ChangeReplace:
			action = svn.LogReplaced
		case fs.ChangeModify, fs.ChangeReset:
			// Both use the default modification action.
		}
		result = append(result, svn.ChangedPath{Path: change.Path, Action: action, CopyfromPath: change.CopyFromPath, CopyfromRev: change.CopyFromRev, NodeKind: change.NodeKind, TextModified: tristate(change.TextModified), PropsModified: tristate(change.PropsModified)})
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Path < result[right].Path })
	return result
}

func tristate(value bool) svn.Tristate {
	if value {
		return svn.TristateTrue
	}
	return svn.TristateFalse
}

// ReadFile returns the complete contents of a file in root.
func ReadFile(ctx context.Context, root fs.Root, nodePath string) ([]byte, error) {
	var data bytes.Buffer
	if err := root.FileContents(ctx, nodePath, &data); err != nil {
		return nil, errctx.Wrap("read repository file", err)
	}
	return data.Bytes(), nil
}

// CopyFile streams the contents of a file in root to writer.
func CopyFile(ctx context.Context, root fs.Root, nodePath string, writer io.Writer) error {
	return root.FileContents(ctx, nodePath, writer) //nolint:wrapcheck // Preserve errors returned by the caller's writer.
}
