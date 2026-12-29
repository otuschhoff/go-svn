package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

type spySourceRoot struct {
	fileContentsCalls atomic.Int32
}

func (s *spySourceRoot) Revision() svn.Revnum { return 1 }
func (s *spySourceRoot) CheckPath(context.Context, string) (svn.NodeKind, error) {
	return svn.NodeFile, nil
}
func (s *spySourceRoot) NodeProps(context.Context, string) (svn.Props, error) { return nil, nil }
func (s *spySourceRoot) DirEntries(context.Context, string) ([]fsapi.DirEntry, error) {
	return nil, nil
}

func (s *spySourceRoot) FileContents(_ context.Context, _ string, _ io.Writer) error {
	s.fileContentsCalls.Add(1)
	return nil
}
func (s *spySourceRoot) FileLength(context.Context, string) (int64, error) { return 0, nil }
func (s *spySourceRoot) FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (s *spySourceRoot) GetFileDelta(context.Context, fsapi.Root, string, string) (delta.WindowReader, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (s *spySourceRoot) PathsChanged(context.Context) (map[string]fsapi.PathChange, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}
func (s *spySourceRoot) NodeID(context.Context, string) (string, error) { return "", nil }
func (s *spySourceRoot) NodeCreatedRevision(context.Context, string) (svn.Revnum, error) {
	return 1, nil
}
func (s *spySourceRoot) NodeCreatedPath(context.Context, string) (string, error) { return "/", nil }
func (s *spySourceRoot) NodeOrigin(context.Context, string) (svn.Revnum, error)  { return 1, nil }
func (s *spySourceRoot) ClosestCopy(context.Context, string) (string, svn.Revnum, error) {
	return "", svn.InvalidRevnum, nil
}

func (s *spySourceRoot) NodeHistory(context.Context, string, bool) ([]fsapi.HistoryEntry, error) {
	return nil, nil
}

func (s *spySourceRoot) Mergeinfo(context.Context, string, bool) (map[string]mergeinfo.Mergeinfo, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func TestPathValidUTF8AndControlByteRejectionOnWriteAndLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with valid UTF-8, space, and backslash filenames (Apache basic_tests.py 38).
	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	for _, validPath := range []string{
		"/trunk/ümlaut-日本語.txt",
		"/trunk/with space.txt",
		`/trunk/c:\hi`,
	} {
		if mkErr := r1.MakeFile(ctx, validPath); mkErr != nil {
			t.Fatalf("MakeFile(%q) = %v, want nil", validPath, mkErr)
		}
		if txErr := r1.ApplyText(ctx, validPath, bytes.NewReader([]byte("ok\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}

	// Apache Subversion 1.15.0 libsvn_fs/fs-loader.c:path_valid rejects invalid
	// UTF-8 and ASCII control bytes (0x00..0x1f, 0x7f) on MakeDir, MakeFile,
	// Copy destination, and Lock — preventing newline noderev/changes injection.
	invalidNewPaths := []string{
		"/trunk/evil\ncount: 99",
		"/trunk/evil\nid: 0.0.r0/2/..",
		"/trunk/evil\rname",
		"/trunk/tab\tname",
		"/trunk/ctrl\x01name",
		"/trunk/ctrl\x1fname",
		"/trunk/del\x7fname",
		"/trunk/nul\x00name",
		"/trunk/bad-\xff-utf8",
		"/../escape",
	}
	for _, bad := range invalidNewPaths {
		if mkErr := r1.MakeFile(ctx, bad); !errors.Is(mkErr, svn.ErrFSPathSyntax) {
			t.Fatalf("MakeFile(%q) = %v, want ErrFSPathSyntax", bad, mkErr)
		}
		if dirErr := r1.MakeDir(ctx, bad); !errors.Is(dirErr, svn.ErrFSPathSyntax) {
			t.Fatalf("MakeDir(%q) = %v, want ErrFSPathSyntax", bad, dirErr)
		}
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Verify Copy destination, Copy "../" source traversal, and Lock/LockBatch.
	t2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = t2.Abort(ctx) }()
	r2, err := t2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range invalidNewPaths {
		if cpErr := r2.Copy(ctx, 1, "/trunk/with space.txt", bad); !errors.Is(cpErr, svn.ErrFSPathSyntax) {
			t.Fatalf("Copy(dst=%q) = %v, want ErrFSPathSyntax", bad, cpErr)
		}
		if _, lockErr := fsys.Lock(ctx, bad, fsaccess.NewLockToken(), "alice", "", time.Time{}, false); !errors.Is(lockErr, svn.ErrFSPathSyntax) {
			t.Fatalf("Lock(%q) = %v, want ErrFSPathSyntax", bad, lockErr)
		}
	}
	if cpErr := r2.Copy(ctx, 1, "../trunk", "/trunk/copied"); !errors.Is(cpErr, svn.ErrFSPathSyntax) {
		t.Fatalf("Copy(src=../trunk) = %v, want ErrFSPathSyntax", cpErr)
	}
	if cpErr := r2.Copy(ctx, 1, "trunk//with space.txt", "/trunk/copied.txt"); cpErr != nil {
		t.Fatalf("Copy(uncleaned relative src) = %v", cpErr)
	}

	// Historical pre-1.2 paths with '\t' remain checkable on read (SVN Issue #1954),
	// returning NodeNone rather than ErrFSPathSyntax, while NUL and ".." fail.
	rev1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if kind, chkErr := rev1.CheckPath(ctx, "/historical\tpath.txt"); chkErr != nil || kind != svn.NodeNone {
		t.Fatalf("CheckPath(historical tab) = (%v, %v), want (NodeNone, nil)", kind, chkErr)
	}
	if _, chkErr := rev1.CheckPath(ctx, "/bad\x00path"); !errors.Is(chkErr, svn.ErrFSPathSyntax) {
		t.Fatalf("CheckPath(NUL) = %v, want ErrFSPathSyntax", chkErr)
	}

	// GetFileDelta validates sourcePath upfront before spawning pipeFileContents.
	spy := &spySourceRoot{}
	if _, deltaErr := rev1.GetFileDelta(ctx, spy, "bad\x00src", "/trunk/with space.txt"); !errors.Is(deltaErr, svn.ErrFSPathSyntax) {
		t.Fatalf("GetFileDelta(NUL sourcePath) = %v, want ErrFSPathSyntax", deltaErr)
	}
	if calls := spy.fileContentsCalls.Load(); calls != 0 {
		t.Fatalf("spy.FileContents called %d times on invalid sourcePath, want 0", calls)
	}

	// revisionFile.recordData guards negative, >= end, and near-MaxInt64 offsets without overflow.
	tmpFile, err := os.CreateTemp(t.TempDir(), "rev-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tmpFile.Close() }()
	rf := &revisionFile{reader: tmpFile, size: 16, end: math.MaxInt64}
	for _, badOff := range []int64{-1, math.MaxInt64, math.MaxInt64 - 4} {
		if _, recErr := rf.recordData(ctx, badOff); recErr == nil {
			t.Fatalf("recordData(offset=%d) = nil, want error", badOff)
		}
	}
}
