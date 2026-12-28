package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilTreeCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilTreeCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilTreeCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilTreeCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilTreeCtx) Value(key any) any           { return c.parent.Value(key) }

type typedNilFuncTreeCtx func() context.Context

func (f typedNilFuncTreeCtx) Deadline() (time.Time, bool) { return f().Deadline() }
func (f typedNilFuncTreeCtx) Done() <-chan struct{}       { return f().Done() }
func (f typedNilFuncTreeCtx) Err() error                  { return f().Err() }
func (f typedNilFuncTreeCtx) Value(key any) any           { return f().Value(key) }

func TestRootAndLockNilTypedNilAndChecksumKindGuards(t *testing.T) {
	t.Parallel()
	var nilFS *FS
	var nilRoot *Root
	var nilCtx context.Context
	var typedNil *typedNilTreeCtx
	var typedNilCtx context.Context = typedNil
	var typedNilWriter *bytes.Buffer
	var writerIface io.Writer = typedNilWriter
	var typedNilSource *Root
	var sourceIface fsapi.Root = typedNilSource

	// Nil *FS lock methods return ErrIncorrectParams without panicking.
	if _, err := nilFS.GetLock(nilCtx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.GetLock = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.Lock(nilCtx, "/a", "tok", "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.Lock = %v, want ErrIncorrectParams", err)
	}
	if err := nilFS.Unlock(nilCtx, "/a", "tok", false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.Unlock = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.GetLocks(nilCtx, "/", svn.DepthInfinity); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.GetLocks = %v, want ErrIncorrectParams", err)
	}

	// Nil *Root methods return ErrIncorrectParams without panicking.
	if _, err := nilRoot.CheckPath(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CheckPath = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.NodeProps(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeProps = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.DirEntries(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.DirEntries = %v, want ErrIncorrectParams", err)
	}
	if err := nilRoot.SortDirEntries(nilCtx, "/", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.SortDirEntries = %v, want ErrIncorrectParams", err)
	}
	if err := nilRoot.FileContents(nilCtx, "/a", &bytes.Buffer{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.FileContents = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.FileLength(nilCtx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.FileLength = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.FileChecksum(nilCtx, "/a", svn.ChecksumMD5); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.FileChecksum = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.PathsChanged(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.PathsChanged = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.NodeOrigin(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeOrigin = %v, want ErrIncorrectParams", err)
	}
	if _, _, err := nilRoot.ClosestCopy(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.ClosestCopy = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.NodeHistory(nilCtx, "/", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeHistory = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.Mergeinfo(nilCtx, "/", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.Mergeinfo = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilRoot.GetFileDelta(nilCtx, nil, "", "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.GetFileDelta = %v, want ErrIncorrectParams", err)
	}

	// Valid repository with an empty file (node.Text == nil) and populated file.
	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(t.Context(), dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	tx, err := f.BeginTxn(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(t.Context(), "/empty.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(t.Context(), "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(t.Context(), "/hello.txt", bytes.NewReader([]byte("hello\n"))); err != nil {
		t.Fatal(err)
	}
	if err = tr.ChangeNodeProp(t.Context(), "/hello.txt", "custom:k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}

	r1Iface, err := f.RevisionRoot(typedNilCtx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(typed-nil ctx) = %v", err)
	}
	r1 := r1Iface.(*Root)

	// NodeProps, DirEntries, and SortDirEntries normalize typed-nil ctx before
	// loading stored properties or directory representations through caches.
	props, err := r1.NodeProps(typedNilCtx, "/hello.txt")
	if err != nil || string(props["custom:k"]) != "v" {
		t.Fatalf("NodeProps(typed-nil ctx) = (%+v, %v), want custom:k=v", props, err)
	}
	entries, err := r1.DirEntries(typedNilCtx, "/")
	if err != nil || len(entries) != 2 {
		t.Fatalf("DirEntries(typed-nil ctx) = (%+v, %v), want 2 entries", entries, err)
	}
	names := []string{"hello.txt", "empty.txt"}
	if err = r1.SortDirEntries(typedNilCtx, "/", names); err != nil {
		t.Fatalf("SortDirEntries(typed-nil ctx) = %v", err)
	}
	var typedNilFn typedNilFuncTreeCtx
	var typedNilFuncCtx context.Context = typedNilFn
	if _, err = f.RevisionRoot(typedNilFuncCtx, 1); err != nil {
		t.Fatalf("RevisionRoot(typed-nil func ctx) = %v", err)
	}
	if _, err = r1.NodeProps(typedNilFuncCtx, "/hello.txt"); err != nil {
		t.Fatalf("NodeProps(typed-nil func ctx) = %v", err)
	}
	if _, err = f.GetLock(typedNilFuncCtx, "/hello.txt"); err != nil {
		t.Fatalf("GetLock(typed-nil func ctx) = %v", err)
	}

	// Typed-nil io.Writer in FileContents returns ErrIncorrectParams.
	if err = r1.FileContents(typedNilCtx, "/hello.txt", writerIface); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("FileContents(typed-nil writer) = %v, want ErrIncorrectParams", err)
	}

	// Empty file with invalid ChecksumKind returns ErrBadChecksumKind consistently.
	if _, err = r1.FileChecksum(typedNilCtx, "/empty.txt", svn.ChecksumKind(99)); !errors.Is(err, svn.ErrBadChecksumKind) {
		t.Fatalf("FileChecksum(empty, bad kind) = %v, want ErrBadChecksumKind", err)
	}

	// Typed-nil source fs.Root in GetFileDelta is treated as nil (empty source) instead of panicking.
	wr, err := r1.GetFileDelta(typedNilCtx, sourceIface, "", "/hello.txt")
	if err != nil {
		t.Fatalf("GetFileDelta(typed-nil source) = %v", err)
	}
	if closer, ok := wr.(io.Closer); ok {
		_ = closer.Close()
	}

	// Lock / GetLocks nil ctx, DepthExclude, and control-char token validation.
	if _, err = f.GetLocks(nilCtx, "/", svn.DepthExclude); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("GetLocks(DepthExclude) = %v, want ErrIncorrectParams", err)
	}
	for _, badTok := range []string{"tok\n1", "tok\x001", "tok\x7f1"} {
		if _, err = f.Lock(typedNilCtx, "/hello.txt", badTok, "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Lock(bad token %q) = %v, want ErrIncorrectParams", badTok, err)
		}
	}
	lk, err := f.Lock(nilCtx, "/hello.txt", "opaquelocktoken:valid-1", "alice", "note", time.Time{}, false)
	if err != nil || lk == nil {
		t.Fatalf("Lock(nil ctx) = (%+v, %v)", lk, err)
	}
	if gotLk, getErr := f.GetLock(nilCtx, "/hello.txt"); getErr != nil || gotLk == nil {
		t.Fatalf("GetLock(nil ctx) = (%+v, %v)", gotLk, getErr)
	}
	if lks, listErr := f.GetLocks(nilCtx, "/", svn.DepthInfinity); listErr != nil || len(lks) != 1 {
		t.Fatalf("GetLocks(nil ctx) = (%v, %v)", lks, listErr)
	}
	if err = f.Unlock(nilCtx, "/hello.txt", lk.Token, false); err != nil {
		t.Fatalf("Unlock(nil ctx) = %v", err)
	}

	// Concurrent cold-cache readNode calls coalesce and return isolated NodeRevision pointers.
	coldFS, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, coldFS) })
	coldRootIface, err := coldFS.RevisionRoot(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	coldRoot := coldRootIface.(*Root)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			n, nErr := coldRoot.NodeRevisionAt(t.Context(), "/hello.txt")
			if nErr != nil || n.Text == nil {
				t.Errorf("NodeRevisionAt = (%+v, %v)", n, nErr)
				return
			}
			// Mutate returned pointer to verify cached entry is never aliased.
			n.Text.MD5 = "mutated"
		})
	}
	wg.Wait()
	freshNode, err := coldRoot.NodeRevisionAt(t.Context(), "/hello.txt")
	if err != nil || freshNode.Text == nil || freshNode.Text.MD5 == "mutated" {
		t.Fatalf("cached NodeRevision pointer leaked mutation: %+v, err=%v", freshNode.Text, err)
	}
}

func TestParseNodeRevisionRejectsTruncatedHeaders(t *testing.T) {
	t.Parallel()
	for _, truncated := range [][]byte{
		nil,
		[]byte("id: 0.0.r0/2\ntype: dir\ncount: 0\ncpath: /"),
		[]byte("id: 0.0.r0/2\ntype: dir\ncount: 0\ncpath: /\n"),
	} {
		if _, err := parseNodeRevision(truncated); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseNodeRevision(%q) = %v, want ErrFSCorrupt", truncated, err)
		}
	}
	valid := []byte("id: 0.0.r0/2\r\ntype: dir\r\ncount: 0\r\ncpath: /\r\n\r\n")
	if node, err := parseNodeRevision(valid); err != nil || node.CreatedPath != "/" {
		t.Fatalf("parseNodeRevision(valid CRLF) = (%+v, %v)", node, err)
	}
}
