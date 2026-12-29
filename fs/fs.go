package fs

import (
	"context"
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

const inlineOpenerSlots = 4

func nonNilFSContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	switch v := reflect.ValueOf(ctx); v.Kind() { //nolint:exhaustive // only pointer/interface/func/slice/map/chan values can be nil inside a non-nil interface
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Slice, reflect.Map, reflect.Chan:
		if v.IsNil() {
			return context.Background()
		}
	}
	return ctx
}

// Opener attempts to open a repository with one filesystem backend.
type Opener func(context.Context, string) (FS, error)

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

// Open tries registered backends in order and returns the first error if none succeed.
func Open(ctx context.Context, path string) (FS, error) {
	ctx = nonNilFSContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.IndexByte(path, 0) >= 0 {
		return nil, svn.NewError(svn.ErrFSPathSyntax, "invalid repository path")
	}
	var inline [inlineOpenerSlots]Opener
	registry.mu.RLock()
	var registered []Opener
	if n := len(registry.openers); n <= len(inline) {
		registered = inline[:copy(inline[:], registry.openers)]
	} else {
		registered = slices.Clone(registry.openers)
	}
	registry.mu.RUnlock()
	if len(registered) == 0 {
		return nil, svn.NewError(svn.ErrFSUnsupportedFormat, "no filesystem backend registered")
	}
	var firstErr error
	for _, opener := range registered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		filesystem, err := opener(ctx, path)
		if err == nil {
			return filesystem, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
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
type FS interface { //nolint:interfacebloat // Open must expose the full public backend contract to repository callers.
	Path() string
	UUID(context.Context) (string, error)
	YoungestRevision(context.Context) (svn.Revnum, error)
	BeginTxn(context.Context, svn.Revnum) (Txn, error)
	RevisionProps(context.Context, svn.Revnum) (svn.Props, error)
	ChangeRevisionProp(context.Context, svn.Revnum, string, []byte, []byte, bool) error
	RevisionRoot(context.Context, svn.Revnum) (Root, error)
	Lock(context.Context, string, string, string, string, time.Time, bool) (*svn.Lock, error)
	Unlock(context.Context, string, string, bool) error
	GetLock(context.Context, string) (*svn.Lock, error)
	GetLocks(context.Context, string, svn.Depth) (map[string]*svn.Lock, error)
}

// TxnOpener is implemented by filesystems that can resume a named transaction.
type TxnOpener interface {
	OpenTxn(context.Context, string) (Txn, error)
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

// Txn collects edits against a base revision until commit or abort.
type Txn interface { //nolint:interfacebloat // BeginTxn and OpenTxn return the same public transaction lifecycle and property API.
	Name() string
	BaseRevision() svn.Revnum
	Properties(context.Context) (svn.Props, error)
	ChangeProperty(context.Context, string, []byte) error
	Root(context.Context) (TxnRoot, error)
	// Commit returns a valid revision iff published, even on a later error.
	Commit(context.Context, map[string]string, bool) (svn.Revnum, error)
	Abort(context.Context) error
}

// TxnRoot is the editable tree of a transaction.
type TxnRoot interface { //nolint:interfacebloat // Txn.Root exposes reads and edits on one public transaction tree.
	CheckPath(context.Context, string) (svn.NodeKind, error)
	NodeProps(context.Context, string) (svn.Props, error)
	DirEntries(context.Context, string) ([]DirEntry, error)
	FileContents(context.Context, string, io.Writer) error
	MakeDir(context.Context, string) error
	MakeFile(context.Context, string) error
	Delete(context.Context, string) error
	Copy(context.Context, svn.Revnum, string, string) error
	ChangeNodeProp(context.Context, string, string, []byte) error
	ApplyText(context.Context, string, io.Reader) error
	ApplyTextDelta(context.Context, string, *svn.Checksum) (delta.WindowHandler, error)
}

// Root is a read-only view of a committed revision tree.
type Root interface { //nolint:interfacebloat // RevisionRoot exposes both tree reads and history on the same public snapshot.
	Revision() svn.Revnum
	CheckPath(context.Context, string) (svn.NodeKind, error)
	NodeProps(context.Context, string) (svn.Props, error)
	DirEntries(context.Context, string) ([]DirEntry, error)
	FileContents(context.Context, string, io.Writer) error
	FileLength(context.Context, string) (int64, error)
	FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	GetFileDelta(context.Context, Root, string, string) (delta.WindowReader, error)
	PathsChanged(context.Context) (map[string]PathChange, error)
	NodeID(context.Context, string) (string, error)
	NodeCreatedRevision(context.Context, string) (svn.Revnum, error)
	NodeCreatedPath(context.Context, string) (string, error)
	NodeOrigin(context.Context, string) (svn.Revnum, error)
	ClosestCopy(context.Context, string) (string, svn.Revnum, error)
	NodeHistory(context.Context, string, bool) ([]HistoryEntry, error)
	Mergeinfo(context.Context, string, bool) (map[string]mergeinfo.Mergeinfo, error)
}
