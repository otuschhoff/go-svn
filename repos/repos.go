package repos

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	revpropActionModify = "M"
	revpropActionDelete = "D"
	revpropActionAdd    = "A"
	revpropHookPre      = "pre-revprop-change"
	revpropHookPost     = "post-revprop-change"
	stackMapKeySlots    = 16
)

func sortedMapKeys[V any](m map[string]V, scratch *[stackMapKeySlots]string) []string {
	if len(m) == 0 {
		return nil
	}
	var keys []string
	if scratch != nil && len(m) <= len(scratch) {
		keys = scratch[:0]
	} else {
		keys = make([]string, 0, len(m))
	}
	for k := range m {
		keys = append(keys, k)
	}
	if len(keys) > 1 {
		slices.Sort(keys)
	}
	return keys
}

func isNilCoreArg(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can hold a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func nonNilCoreCtx(ctx context.Context) context.Context {
	if isNilCoreArg(ctx) {
		return context.Background()
	}
	return ctx
}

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
	if repository == nil || repository.user == nil {
		return ""
	}
	return *repository.user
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
		return nil, err
	}
	return &Repository{path: filesystem.Path(), fs: filesystem}, nil
}

// Open opens an existing repository using a registered filesystem backend.
func Open(ctx context.Context, repositoryPath string) (*Repository, error) {
	filesystem, err := fs.Open(ctx, repositoryPath)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	return &Repository{path: filesystem.Path(), fs: filesystem}, nil
}

// Close releases storage resources shared with views of this repository.
func (repository *Repository) Close() error {
	if repository == nil {
		return nil
	}
	if closer, ok := repository.fs.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Path returns the repository directory on disk.
func (repository *Repository) Path() string {
	if repository == nil {
		return ""
	}
	return repository.path
}

// URL returns the repository file URL, or an empty string if conversion fails.
func (repository *Repository) URL() string {
	if repository == nil || repository.path == "" {
		return ""
	}
	value, err := svnpath.DirentToFileURL(repository.path)
	if err != nil {
		return ""
	}
	return value
}

// UUID returns the repository identifier stored by the filesystem.
func (repository *Repository) UUID(ctx context.Context) (string, error) {
	if repository == nil || repository.fs == nil {
		return "", svn.ErrIncorrectParams
	}
	return repository.fs.UUID(nonNilCoreCtx(ctx))
}

// InstanceID returns the filesystem instance identifier when supported (such as
// FSFS format >= 7), or an empty string otherwise.
func (repository *Repository) InstanceID() string {
	if repository == nil || repository.fs == nil {
		return ""
	}
	if inst, ok := repository.fs.(interface{ InstanceID() string }); ok {
		return inst.InstanceID()
	}
	return ""
}

func (repository *Repository) applyLoadUUID(ctx context.Context, uuid string, action UUIDAction, youngest svn.Revnum) error {
	if action == UUIDIgnore || action == UUIDDefault && youngest != 0 {
		return nil
	}
	if filesystem, ok := repository.fs.(*fsfs.FS); ok {
		return filesystem.SetUUID(ctx, uuid)
	}
	return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support changing UUID")
}

// Youngest returns the most recently committed revision number.
func (repository *Repository) Youngest(ctx context.Context) (svn.Revnum, error) {
	if repository == nil || repository.fs == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	return repository.fs.YoungestRevision(nonNilCoreCtx(ctx))
}

// RevisionProps returns the revision properties visible to this history view.
func (repository *Repository) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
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
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	access, err := repository.revisionAccess(ctx, revision)
	if err != nil {
		return err
	}
	if access != fullAccess {
		return svn.ErrAuthzUnreadable
	}
	if err := ValidateWriteProp(name, value); err != nil {
		return err
	}
	if dontCare {
		properties, err := repository.fs.RevisionProps(ctx, revision)
		if err != nil {
			return err
		}
		oldValue = properties[name]
	}
	action := revpropActionModify
	if value == nil {
		action = revpropActionDelete
	} else if oldValue == nil {
		action = revpropActionAdd
	}
	arguments := []string{repository.path, strconv.FormatInt(int64(revision), 10), repository.Username(), name, action}
	if !repository.skipPreRevprop {
		if _, err := repository.RunHook(ctx, revpropHookPre, arguments, value); err != nil {
			return err
		}
	}
	if err := repository.fs.ChangeRevisionProp(ctx, revision, name, value, oldValue, false); err != nil {
		return err
	}
	if !repository.skipPostRevprop {
		postCtx, cancel := postHookContext(ctx)
		defer cancel()
		_, err := repository.RunHook(postCtx, revpropHookPost, arguments, oldValue)
		return err
	}
	return nil
}

// GetLock looks up the lock on nodePath.
func (repository *Repository) GetLock(ctx context.Context, nodePath string) (*svn.Lock, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	return repository.fs.GetLock(nonNilCoreCtx(ctx), nodePath)
}

// GetLocks lists locks at and below nodePath up to the requested depth.
func (repository *Repository) GetLocks(ctx context.Context, nodePath string, depth svn.Depth) (map[string]*svn.Lock, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	return repository.fs.GetLocks(nonNilCoreCtx(ctx), nodePath, depth)
}

// Root returns the filesystem root and resolved revision number for revision.
func (repository *Repository) Root(ctx context.Context, revision svn.Revnum) (fs.Root, svn.Revnum, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	resolved, err := repository.ResolveRevision(ctx, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	root, err := repository.fs.RevisionRoot(ctx, resolved)
	return root, resolved, err
}

// ResolveRevision checks that revision exists, treating an invalid number as HEAD.
func (repository *Repository) ResolveRevision(ctx context.Context, revision svn.Revnum) (svn.Revnum, error) {
	if repository == nil || repository.fs == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if revision.IsValid() {
		youngest, err := repository.Youngest(ctx)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		if revision > youngest {
			return svn.InvalidRevnum, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
		}
		return revision, nil
	}
	return repository.Youngest(ctx)
}

// DatedRevision finds the youngest revision at or before date, falling back to r0.
// It performs a midpoint binary search over [0, youngest] reading svn:date
// directly from the filesystem (ignoring history authz), stops immediately on
// an exact timestamp match, and returns ErrFSGeneral (E160000) for an absent
// svn:date or ErrBadDate (E125003) for a malformed svn:date on any probed
// revision — including during non-exact searches that probe a corrupt midpoint.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_dated_revision, get_time.
func (repository *Repository) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	if repository == nil || repository.fs == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	low, high := svn.Revnum(0), youngest
	for low <= high {
		if err := ctx.Err(); err != nil {
			return svn.InvalidRevnum, err
		}
		middle := low + (high-low)/2
		stamp, err := repository.fsRevisionTime(ctx, middle)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		switch {
		case stamp.Equal(date):
			// rev_hunt.c:svn_repos_dated_revision stops immediately on an exact match.
			return middle, nil
		case stamp.After(date):
			high = middle - 1
		default:
			low = middle + 1
		}
	}
	if high < 0 {
		return 0, nil
	}
	return high, nil
}

func (repository *Repository) fsRevisionTime(ctx context.Context, rev svn.Revnum) (time.Time, error) {
	// rev_hunt.c:get_time queries svn_fs_revision_prop directly so unreadable
	// revisions under WithHistoryAuthz do not hide svn:date and corrupt the search.
	// Only an absent property maps to ErrFSGeneral (E160000); a present empty or
	// malformed value propagates svn.ParseDate's ErrBadDate (E125003) unchanged.
	props, err := repository.fs.RevisionProps(ctx, rev)
	if err != nil {
		return time.Time{}, err
	}
	raw, ok := props[svnprops.Date]
	if !ok {
		return time.Time{}, svn.NewError(svn.ErrFSGeneral, fmt.Sprintf("Failed to find time on revision %d", rev))
	}
	return svn.ParseDate(strings.TrimSpace(string(raw)))
}

// Dirent returns the requested fields for nodePath, or nil for a missing node.
func (repository *Repository) Dirent(ctx context.Context, root fs.Root, nodePath string, fields svn.DirentFields) (*svn.Dirent, error) {
	if repository == nil || repository.fs == nil || isNilCoreArg(root) {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil || kind == svn.NodeNone {
		return nil, err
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
		created := entry.CreatedRev
		if !created.IsValid() {
			created, err = root.NodeCreatedRevision(ctx, nodePath)
		}
		if err == nil {
			err = repository.direntRevProps(ctx, created, fields, entry)
		}
	}
	if fields&svn.DirentKind == 0 {
		entry.Kind = svn.NodeUnknown
	}
	return entry, err
}

func (repository *Repository) direntRevProps(ctx context.Context, created svn.Revnum, fields svn.DirentFields, entry *svn.Dirent) error {
	props, err := repository.RevisionProps(ctx, created)
	if err != nil {
		return err
	}
	if fields&svn.DirentLastAuthor != 0 {
		entry.LastAuthor = string(props[svnprops.Author])
	}
	if fields&svn.DirentTime != 0 {
		entry.Time, err = revisionDate(props)
	}
	return err
}

func revisionDate(props svn.Props) (time.Time, error) {
	value := strings.TrimSpace(string(props[svnprops.Date]))
	if value == "" {
		return time.Time{}, nil
	}
	return svn.ParseDate(value)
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
	result := make(svn.Props, min(len(names), len(properties)))
	for _, name := range names {
		if value, ok := properties[name]; ok {
			result[name] = bytes.Clone(value)
		}
	}
	return result
}

const (
	maxReadFileBytes    = 256 << 20
	maxReadFilePrealloc = 1 << 20
)

type boundedReadBuffer struct {
	ctx   context.Context
	limit int
	buf   bytes.Buffer
}

func (b *boundedReadBuffer) Write(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > b.limit-b.buf.Len() {
		return 0, svn.NewError(svn.ErrMalformedFile, "repository file exceeds maximum in-memory read size")
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

// ReadFile returns the complete contents of a file in root (up to 256 MiB).
func ReadFile(ctx context.Context, root fs.Root, nodePath string) ([]byte, error) {
	if isNilCoreArg(root) {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	size, err := root.FileLength(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if size < 0 || size > maxReadFileBytes {
		return nil, svn.NewError(svn.ErrMalformedFile, "repository file exceeds maximum in-memory read size")
	}
	dst := boundedReadBuffer{ctx: ctx, limit: maxReadFileBytes}
	if size > 0 {
		dst.buf.Grow(int(min(size, maxReadFilePrealloc)))
	}
	if err := root.FileContents(ctx, nodePath, &dst); err != nil {
		return nil, err
	}
	return dst.buf.Bytes(), nil
}

// CopyFile streams the contents of a file in root to writer.
func CopyFile(ctx context.Context, root fs.Root, nodePath string, writer io.Writer) error {
	if isNilCoreArg(root) || isNilCoreArg(writer) {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return svn.ErrFSPathSyntax
	}
	return root.FileContents(nonNilCoreCtx(ctx), nodePath, writer)
}
