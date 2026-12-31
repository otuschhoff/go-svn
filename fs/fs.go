package fs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	inlineOpenerSlots = 4

	openRankNotFound = iota + 1
	openRankUnsupported
	openRankConcrete
)

func isNilFSValue(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() { //nolint:exhaustive // only pointer/interface/func/slice/map/chan values can be nil inside a non-nil interface
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Slice, reflect.Map, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

// nonNilFSContext normalizes nil and typed-nil Context values via a helper so
// contextcheck does not flag fallback context.Background() construction in Open.
func nonNilFSContext(ctx context.Context) context.Context {
	if isNilFSValue(ctx) {
		return context.Background()
	}
	return ctx
}

// Opener attempts to open a repository at path with one filesystem backend.
// Implementations must return a non-nil [FS] when err is nil; a typed-nil [FS]
// returned alongside a nil error or an unexpected panic inside an Opener is
// converted by [Open] into [svn.ErrFSGeneral].
type Opener func(ctx context.Context, path string) (FS, error)

var registry struct { //nolint:gochecknoglobals // Backends register once at package initialization for all callers of Open.
	mu      sync.RWMutex
	openers []Opener
}

// RegisterOpener adds a backend to the end of the search order. It panics for a nil opener.
func RegisterOpener(opener Opener) {
	if opener == nil {
		panic("fs: nil opener")
	}
	registry.mu.Lock()
	registry.openers = append(registry.openers, opener)
	registry.mu.Unlock()
}

func openErrorRank(err error) int {
	switch {
	case errors.Is(err, svn.ErrFSNotFound):
		return openRankNotFound
	case errors.Is(err, svn.ErrFSUnsupportedFormat), errors.Is(err, svn.ErrFSUnknownFSType):
		return openRankUnsupported
	default:
		return openRankConcrete
	}
}

func snapshotOpeners(inline *[inlineOpenerSlots]Opener) []Opener {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	if len(registry.openers) <= len(inline) {
		return inline[:copy(inline[:], registry.openers)]
	}
	return slices.Clone(registry.openers)
}

func callOpener(ctx context.Context, opener Opener, path string) (_ FS, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = svn.NewError(svn.ErrFSGeneral, fmt.Sprintf("filesystem opener panic: %v", r))
		}
	}()
	filesystem, openErr := opener(ctx, path)
	if openErr != nil {
		if filesystem != nil && !isNilFSValue(filesystem) {
			if closer, ok := filesystem.(io.Closer); ok {
				_ = closer.Close()
			}
		}
		return nil, openErr
	}
	if filesystem != nil && isNilFSValue(filesystem) {
		return nil, svn.NewError(svn.ErrFSGeneral, "filesystem opener returned typed-nil handle")
	}
	return filesystem, nil
}

// Open tries registered backends in registration order and returns the first
// matching filesystem. Context cancellation or deadline errors abort probing
// immediately.
//
// When all backends fail, Open selects the highest-specificity error (preserving
// registration order on ties):
//  1. Concrete backend failures (such as [svn.ErrFSCorrupt], [svn.ErrBadVersionFileFormat], OS permission errors, or recovered opener panics).
//  2. Unsupported format/backend errors ([svn.ErrFSUnsupportedFormat], [svn.ErrFSUnknownFSType]).
//  3. Generic missing-backend errors ([svn.ErrFSNotFound]).
func Open(ctx context.Context, path string) (FS, error) {
	ctx = nonNilFSContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.IndexByte(path, 0) >= 0 {
		return nil, svn.NewError(svn.ErrFSPathSyntax, "invalid repository path")
	}
	var inline [inlineOpenerSlots]Opener
	registered := snapshotOpeners(&inline)
	if len(registered) == 0 {
		return nil, svn.NewError(svn.ErrFSUnsupportedFormat, "no filesystem backend registered")
	}
	var bestErr error
	bestRank := 0
	for _, opener := range registered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		filesystem, err := callOpener(ctx, opener, path)
		if err == nil {
			return filesystem, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if rank := openErrorRank(err); bestErr == nil || rank > bestRank {
			bestErr, bestRank = err, rank
		}
	}
	return nil, bestErr
}

// ChangeKind describes how a path changed in a revision or transaction.
type ChangeKind string

// Path changes include resets that cancel earlier changes to the same path.
const (
	ChangeAdd     ChangeKind = "add"
	ChangeDelete  ChangeKind = "delete"
	ChangeModify  ChangeKind = "modify"
	ChangeReplace ChangeKind = "replace"
	ChangeReset   ChangeKind = "reset"
)

// String returns the wire and on-disk change token.
func (k ChangeKind) String() string { return string(k) }

// Valid reports whether k is one of the five defined Subversion path-change kinds.
func (k ChangeKind) Valid() bool {
	switch k {
	case ChangeAdd, ChangeDelete, ChangeModify, ChangeReplace, ChangeReset:
		return true
	default:
		return false
	}
}

// PathChange records a change and, for copies, the source path and revision.
type PathChange struct {
	Path          string
	Kind          ChangeKind
	NodeKind      svn.NodeKind
	TextModified  bool
	PropsModified bool
	// MergeinfoModified reports a change of svn:mergeinfo. Repositories before format 7 do not record it.
	MergeinfoModified bool
	CopyFromPath      string
	CopyFromRev       svn.Revnum
}

// DirEntry identifies a directory child by its name, node kind, and optional
// opaque node-revision ID when already available in the directory listing.
type DirEntry struct {
	Name string
	Kind svn.NodeKind
	ID   string
}

// HistoryEntry locates a node at one point in its revision history.
type HistoryEntry struct {
	Path     string
	Revision svn.Revnum
}

// FS provides access to repository revisions, transactions, and locks.
// Backends holding pooled descriptors implement [io.Closer].
type FS interface { //nolint:interfacebloat // Open must expose the full public backend contract to repository callers.
	// Path returns the filesystem's repository directory path.
	Path() string
	// UUID returns the repository UUID.
	UUID(ctx context.Context) (string, error)
	// YoungestRevision returns the most recently committed revision number.
	YoungestRevision(ctx context.Context) (svn.Revnum, error)
	// BeginTxn starts a new uncommitted transaction rooted at base.
	BeginTxn(ctx context.Context, base svn.Revnum) (Txn, error)
	// RevisionProps returns a mutable copy of rev's unversioned properties.
	RevisionProps(ctx context.Context, rev svn.Revnum) (svn.Props, error)
	// ChangeRevisionProp sets name to value (or deletes it when value is nil) on rev.
	// When dontCare is false, oldValue must match the current value (nil requires absence)
	// or [svn.ErrFSPropBasevalueMismatch] is returned.
	ChangeRevisionProp(ctx context.Context, rev svn.Revnum, name string, value, oldValue []byte, dontCare bool) error
	// RevisionRoot opens an immutable tree snapshot for rev.
	RevisionRoot(ctx context.Context, rev svn.Revnum) (Root, error)
	// Lock acquires a file lock on path, replacing an existing lock only when steal is true.
	Lock(ctx context.Context, path, token, owner, comment string, expiration time.Time, steal bool) (*svn.Lock, error)
	// Unlock releases the lock on path, bypassing token/owner validation only when breakLock is true.
	Unlock(ctx context.Context, path, token string, breakLock bool) error
	// GetLock returns the active lock on path, or (nil, nil) if unlocked or expired.
	GetLock(ctx context.Context, path string) (*svn.Lock, error)
	// GetLocks returns active locks at and below path within depth, keyed by canonical path.
	GetLocks(ctx context.Context, path string, depth svn.Depth) (map[string]*svn.Lock, error)
}

// TxnOpener is implemented by filesystems that can resume a named transaction.
type TxnOpener interface {
	OpenTxn(ctx context.Context, name string) (Txn, error)
}

// BatchLockTarget describes one file to lock in a coalesced batch.
type BatchLockTarget struct {
	Path          string
	Token         string
	Revision      svn.Revnum
	CheckRevision bool
	DAVComment    bool
}

// BatchLockResult holds the per-target outcome of [BatchLocker.LockBatch].
type BatchLockResult struct {
	Lock *svn.Lock
	Err  error
}

// BatchUnlockTarget describes one path to unlock in a coalesced batch.
type BatchUnlockTarget struct {
	Path  string
	Token string
}

// BatchLocker is implemented by filesystems that execute multi-path lock and
// unlock batches under a single write lock with deduplicated ancestor-index
// updates (matching libsvn_fs_fs/lock.c:lock_body and unlock_body).
type BatchLocker interface {
	LockBatch(ctx context.Context, targets []BatchLockTarget, owner, comment string, expiration time.Time, steal bool) ([]BatchLockResult, error)
	UnlockBatch(ctx context.Context, targets []BatchUnlockTarget, breakLock bool) ([]error, error)
}

// UUIDSetter is implemented by filesystems that support replacing the
// repository UUID without altering any per-instance identifier.
type UUIDSetter interface {
	SetUUID(ctx context.Context, uuid string) error
}

// InstanceIdentifier is implemented by filesystems that maintain a unique
// per-instance identifier (such as FSFS format >= 7 db/uuid line 2) to
// distinguish independent clones sharing a repository UUID.
type InstanceIdentifier interface {
	InstanceID() string
}

// Verifier is implemented by filesystems that support on-disk structural/index
// integrity checks over an inclusive revision range start..end.
type Verifier interface {
	Verify(ctx context.Context, start, end svn.Revnum) error
}

// FilteredMergeinfoRoot is implemented by [Root] values that filter mergeinfo
// collection through a per-path read-authorization predicate before loading or
// parsing node properties (omitting unreadable nodes while still discovering
// readable descendants beneath unreadable directories).
type FilteredMergeinfoRoot interface {
	MergeinfoFiltered(ctx context.Context, path string, includeDescendants bool, readable func(ctx context.Context, path string) (bool, error)) (map[string]mergeinfo.Mergeinfo, error)
}

// InheritedMergeinfoRoot is implemented by [Root] values that resolve explicit,
// inherited, or nearest-ancestor mergeinfo across one or more target paths in a
// single backend pass (mirroring Apache Subversion's svn_fs_get_mergeinfo2).
//
// When adjustInherited is true, mergeinfo inherited from a proper ancestor has
// non-inheritable ranges stripped and the relative child suffix appended to
// each merge-source path. Returned catalog keys use the same "/"-trimmed
// canonical path form as [Root.Mergeinfo] ("" for "/", "trunk/sub" for "/trunk/sub").
type InheritedMergeinfoRoot interface {
	MergeinfoForPaths(ctx context.Context, paths []string, inheritance mergeinfo.Inheritance, includeDescendants, adjustInherited bool) (mergeinfo.Catalog, error)
}

// OptimalDirOrderRoot is implemented by [Root] values that reorder child entry
// names under path for optimal sequential backend reads (mirroring Apache
// Subversion's svn_fs_dir_optimal_order: descending revision and ascending
// physical offset on physical-addressed storage, or lexicographical name order
// on logical-addressed storage).
type OptimalDirOrderRoot interface {
	OptimalDirOrder(ctx context.Context, path string, names []string) error
}

// CopiedFromRoot is implemented by [Root] values that return the direct
// copyfrom source revision and path recorded on path's node-revision without
// loading the revision's changed-paths table (mirroring Apache Subversion's
// svn_fs_copied_from). When path has no direct copyfrom header on its
// node-revision, it returns ([svn.InvalidRevnum], "", nil).
type CopiedFromRoot interface {
	CopiedFrom(ctx context.Context, path string) (svn.Revnum, string, error)
}

// NodeComparatorRoot is implemented by [Root] values that compare path in this
// root against otherPath in other within the same filesystem instance,
// reporting whether the two nodes share node-ID lineage (related, mirroring
// svn_fs_compare_ids != -1) and whether both their properties and file text
// are unchanged (unchanged: identical node-revision ID, or when checkRepKeys
// is true on related files, identical property and text representation keys).
// When other belongs to a different backend or filesystem instance,
// CompareNode returns matched == false with a nil error so callers can fall
// back to generic [Root.NodeID] comparisons.
type NodeComparatorRoot interface {
	CompareNode(ctx context.Context, path string, other Root, otherPath string, checkRepKeys bool) (related, unchanged, matched bool, err error)
}

// StoredFileInfoRoot is implemented by [Root] values that return a file's
// stored MD5, SHA-1, and expanded byte length from a single node-revision
// lookup without reading or hashing the file payload when both digests are
// recorded on disk. When a non-empty file representation omits either MD5 or
// SHA-1 (for example in pre-1.6 FSFS formats), StoredFileInfo returns
// complete == false with a nil error so callers can compute missing digests.
type StoredFileInfoRoot interface {
	StoredFileInfo(ctx context.Context, path string) (md5Sum, sha1Sum *svn.Checksum, length int64, complete bool, err error)
}

// TxnRootInspector is implemented by [TxnRoot] values that expose file sizes,
// stored/streaming checksums, working-resource created revisions, and
// node-revision identity comparisons without requiring callers to depend on a
// concrete backend type.
type TxnRootInspector interface {
	FileLength(ctx context.Context, path string) (int64, error)
	FileChecksum(ctx context.Context, path string, kind svn.ChecksumKind) (*svn.Checksum, error)
	NodeCreatedRevision(ctx context.Context, path string) (svn.Revnum, error)
	BaseNodeUnchanged(ctx context.Context, path string, rev svn.Revnum) (bool, error)
}

// Txn collects edits against a base revision until commit or abort.
type Txn interface { //nolint:interfacebloat // BeginTxn and OpenTxn return the same public transaction lifecycle and property API.
	// Name returns the unique backend transaction identifier.
	Name() string
	// BaseRevision returns the revision against which the transaction was opened or merged.
	BaseRevision() svn.Revnum
	// Properties returns the transaction's uncommitted revision properties.
	Properties(ctx context.Context) (svn.Props, error)
	// ChangeProperty sets name to value, or deletes name when value is nil.
	ChangeProperty(ctx context.Context, name string, value []byte) error
	// Root returns the editable tree handle for this transaction.
	Root(ctx context.Context) (TxnRoot, error)
	// Commit publishes the transaction as a new revision, validating lockTokens
	// and releasing matched locks unless keepLocks is true. A valid returned
	// revision means publication succeeded even if post-commit sync/cleanup
	// also returns a non-nil error.
	Commit(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error)
	// Abort discards the transaction and removes its uncommitted state.
	Abort(ctx context.Context) error
}

// TxnRoot is the editable tree of a transaction.
type TxnRoot interface { //nolint:interfacebloat // Txn.Root exposes reads and edits on one public transaction tree.
	CheckPath(ctx context.Context, path string) (svn.NodeKind, error)
	NodeProps(ctx context.Context, path string) (svn.Props, error)
	DirEntries(ctx context.Context, path string) ([]DirEntry, error)
	FileContents(ctx context.Context, path string, dst io.Writer) error
	MakeDir(ctx context.Context, path string) error
	MakeFile(ctx context.Context, path string) error
	Delete(ctx context.Context, path string) error
	// Copy copies srcPath at srcRev to dstPath in the transaction, preserving history.
	Copy(ctx context.Context, srcRev svn.Revnum, srcPath, dstPath string) error
	// ChangeNodeProp sets name to value on path, or deletes name when value is nil.
	ChangeNodeProp(ctx context.Context, path, name string, value []byte) error
	// ApplyText replaces path's file contents with the stream read from src.
	ApplyText(ctx context.Context, path string, src io.Reader) error
	// ApplyTextDelta applies svndiff windows against path's current base text,
	// optionally verifying baseChecksum before staging.
	ApplyTextDelta(ctx context.Context, path string, baseChecksum *svn.Checksum) (delta.WindowHandler, error)
}

// Root is a read-only view of a committed revision tree.
// Concrete returned WindowReaders from [Root.GetFileDelta] may also implement
// [io.Closer] for early stream teardown.
type Root interface { //nolint:interfacebloat // RevisionRoot exposes both tree reads and history on the same public snapshot.
	Revision() svn.Revnum
	CheckPath(ctx context.Context, path string) (svn.NodeKind, error)
	NodeProps(ctx context.Context, path string) (svn.Props, error)
	DirEntries(ctx context.Context, path string) ([]DirEntry, error)
	FileContents(ctx context.Context, path string, dst io.Writer) error
	FileLength(ctx context.Context, path string) (int64, error)
	FileChecksum(ctx context.Context, path string, kind svn.ChecksumKind) (*svn.Checksum, error)
	// GetFileDelta streams svndiff windows transforming sourcePath in source into
	// targetPath in this root; when source is nil, windows are computed against an empty stream.
	GetFileDelta(ctx context.Context, source Root, sourcePath, targetPath string) (delta.WindowReader, error)
	PathsChanged(ctx context.Context) (map[string]PathChange, error)
	NodeID(ctx context.Context, path string) (string, error)
	NodeCreatedRevision(ctx context.Context, path string) (svn.Revnum, error)
	NodeCreatedPath(ctx context.Context, path string) (string, error)
	NodeOrigin(ctx context.Context, path string) (svn.Revnum, error)
	// ClosestCopy returns the youngest copy destination path and revision affecting
	// path, or ("", [svn.InvalidRevnum], nil) if path was never copied.
	ClosestCopy(ctx context.Context, path string) (string, svn.Revnum, error)
	// NodeHistory returns path's revision history newest-first, following copies when crossCopies is true.
	NodeHistory(ctx context.Context, path string, crossCopies bool) ([]HistoryEntry, error)
	// Mergeinfo returns explicit mergeinfo on path and, when includeDescendants is true, its subtree.
	Mergeinfo(ctx context.Context, path string, includeDescendants bool) (map[string]mergeinfo.Mergeinfo, error)
}
