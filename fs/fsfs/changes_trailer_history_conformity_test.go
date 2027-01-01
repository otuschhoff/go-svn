package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type badCountMD5Reader struct{ n int }

func (r badCountMD5Reader) Read([]byte) (int, error) { return r.n, nil }

type singleErrScanReader struct{ err error }

func (r singleErrScanReader) Read([]byte) (int, error) { return 0, r.err }

func TestPhysicalTrailerStreamingChangesAndTerminatorConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Subversion 1.15.0 low_level.c:svn_fs_fs__parse_revision_trailer requires
	// a trailing '\n', single-space integer pair, and offsets strictly < trailerOffset.
	tmpDir := t.TempDir()
	tmpRoot, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = tmpRoot.Close() }()

	badTrailers := []struct {
		name string
		body string
	}{
		{"missing-trailing-newline", "PLAIN\nEND\nENDREP\n\n0 17"},
		{"no-preceding-newline", "0 0\n"},
		{"tab-separated-offsets", "PLAIN\nEND\nENDREP\n\n0\t17\n"},
		{"double-space-offsets", "PLAIN\nEND\nENDREP\n\n0  17\n"},
		{"leading-space-offset", "PLAIN\nEND\nENDREP\n\n 0 17\n"},
		{"trailing-space-offset", "PLAIN\nEND\nENDREP\n\n0 17 \n"},
		{"root-offset-at-trailer", "PLAIN\nEND\nENDREP\n\n18 17\n"},
		{"changes-offset-at-trailer", "PLAIN\nEND\nENDREP\n\n0 18\n"},
		{"trailer-64-bytes-incl-lf", "PLAIN\nEND\nENDREP\n\n" + strings.Repeat("0", 59) + "0 17\n"},
		{"trailer-gt-4kib-truncated-overflow", "PLAIN\nEND\nENDREP\n\n1" + strings.Repeat("0", 4096) + " 17\n"},
	}
	for _, tc := range badTrailers {
		t.Run(tc.name, func(t *testing.T) {
			if wErr := tmpRoot.WriteFile(tc.name, []byte(tc.body), 0o600); wErr != nil {
				t.Fatalf("WriteFile(%s): %v", tc.name, wErr)
			}
			f, oErr := tmpRoot.Open(tc.name)
			if oErr != nil {
				t.Fatalf("Open(%s): %v", tc.name, oErr)
			}
			defer func() { _ = f.Close() }()
			rf := &revisionFile{reader: f, size: int64(len(tc.body)), start: 0, end: int64(len(tc.body))}
			if _, _, _, tErr := rf.physicalTrailerBounds(ctx); !errors.Is(tErr, svn.ErrFSCorrupt) {
				t.Fatalf("physicalTrailerBounds(%s) = %v, want ErrFSCorrupt", tc.name, tErr)
			}
		})
	}

	// Exactly 63-byte trailer line (including trailing '\n') is accepted, matching
	// Subversion 1.15.0's 64-byte tail buffer (1 preceding '\n' + 63-byte trailer).
	valid63Body := "PLAIN\nEND\nENDREP\n\n" + strings.Repeat("0", 58) + "0 17\n"
	if wErr := tmpRoot.WriteFile("valid-63-trailer", []byte(valid63Body), 0o600); wErr != nil {
		t.Fatalf("WriteFile(valid-63-trailer): %v", wErr)
	}
	valid63File, err := tmpRoot.Open("valid-63-trailer")
	if err != nil {
		t.Fatalf("Open(valid-63-trailer): %v", err)
	}
	defer func() { _ = valid63File.Close() }()
	valid63RF := &revisionFile{reader: valid63File, size: int64(len(valid63Body)), start: 0, end: int64(len(valid63Body))}
	if rootOff, chgOff, trOff, tErr := valid63RF.physicalTrailerBounds(ctx); tErr != nil || rootOff != 0 || chgOff != 17 || trOff != 18 {
		t.Fatalf("physicalTrailerBounds(63-byte) = (%d, %d, %d, %v), want (0, 17, 18, nil)", rootOff, chgOff, trOff, tErr)
	}

	// 2. scanChanges requires the blank terminating line (low_level.c:read_change),
	// rejects a lone trailing '\r' without '\n', and preserves bare context
	// cancellation and internal *svn.Error values.
	for _, badStream := range [][]byte{
		[]byte("0.0.r1/4 add-file true false /a.txt\n1 /src.txt\n"),
		[]byte("0.0.r1/4 add-file true false /a.txt\n1 /src.txt\n\r"),
		[]byte("\r"),
	} {
		if _, sErr := scanChanges(ctx, bytes.NewReader(badStream)); !errors.Is(sErr, svn.ErrFSCorrupt) {
			t.Fatalf("scanChanges(%q) = %v, want ErrFSCorrupt", badStream, sErr)
		}
	}
	if _, sErr := scanChanges(ctx, bytes.NewReader(nil)); !errors.Is(sErr, svn.ErrFSCorrupt) {
		t.Fatalf("scanChanges(empty 0-byte item) = %v, want ErrFSCorrupt", sErr)
	}
	if _, sErr := scanChangesWithMaxLine(ctx, bytes.NewReader([]byte("\n")), 0); !errors.Is(sErr, svn.ErrIncorrectParams) {
		t.Fatalf("scanChangesWithMaxLine(maxLine=0) = %v, want ErrIncorrectParams", sErr)
	}
	domainErr := svn.NewError(svn.ErrChecksumMismatch, "inner stream checksum mismatch")
	if _, sErr := scanChanges(ctx, singleErrScanReader{err: domainErr}); sErr != domainErr { //nolint:errorlint // assert zero-alloc identity passthrough
		t.Fatalf("scanChanges(*svn.Error) = %v, want exact domainErr passthrough", sErr)
	}
	if _, sErr := scanChanges(ctx, singleErrScanReader{err: context.DeadlineExceeded}); !errors.Is(sErr, context.DeadlineExceeded) {
		t.Fatalf("scanChanges(DeadlineExceeded) = %v, want DeadlineExceeded", sErr)
	}

	// 3. Physical repository missing the blank terminator before trailer fails
	// PathsChanged with ErrFSCorrupt (matching stock svnlook 1.15.0).
	verifyPhysicalMissingBlankChangesTerminatorRejected(t)

	// 4. checkMD5 guards negative and out-of-bounds io.Reader counts without panicking.
	for _, badN := range []int{-1, fnvChecksumChunkSize + 1} {
		if mErr := checkMD5(ctx, badCountMD5Reader{n: badN}, emptyMD5Hex, "L2P"); !errors.Is(mErr, errInvalidReaderCount) {
			t.Fatalf("checkMD5(badN=%d) = %v, want errInvalidReaderCount", badN, mErr)
		}
	}
}

func verifyPhysicalMissingBlankChangesTerminatorRejected(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "phys-changes")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/f1.txt"); err != nil {
		t.Fatalf("MakeFile(f1): %v", err)
	}
	if err = r1.ApplyText(ctx, "/f1.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatalf("ApplyText(f1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2.Copy(ctx, 1, "/f1.txt", "/f2.txt"); err != nil {
		t.Fatalf("Copy(f2): %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r2): %v", err)
	}
	testutil.Close(t, fsys)

	// Delete the blank terminator '\n' right before the trailer line in r2.
	r2File := filepath.Join(repoDir, "db", "revs", "0", "2")
	if err = os.Chmod(r2File, 0o600); err != nil {
		t.Fatalf("Chmod(r2): %v", err)
	}
	orig := testutil.ReadFile(t, r2File)
	lines := bytes.Split(orig, []byte{'\n'})
	// lines[len-1] == "", lines[len-2] == "<root> <changes>", lines[len-3] == "" (blank terminator).
	if len(lines) < 4 || len(lines[len(lines)-3]) != 0 {
		t.Fatalf("unexpected r2 tail structure: %q", orig)
	}
	corrupted := bytes.Join(append(lines[:len(lines)-3], lines[len(lines)-2], []byte{}), []byte{'\n'})
	if err = os.WriteFile(r2File, corrupted, 0o444); err != nil {
		t.Fatalf("WriteFile(r2): %v", err)
	}

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	root2, err := reopened.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatalf("RevisionRoot(2): %v", err)
	}
	if _, chErr := root2.PathsChanged(ctx); !errors.Is(chErr, svn.ErrFSCorrupt) {
		t.Fatalf("PathsChanged(missing blank terminator before trailer) = %v, want ErrFSCorrupt", chErr)
	}
}

func TestClosestCopyAndNodeHistoryRejectFutureCopyRootWithoutRecursion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "future-copyroot")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/a.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2.Copy(ctx, 1, "/a.txt", "/b.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r2): %v", err)
	}

	snap1Ifc, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	snap1 := *snap1Ifc.(*Root)
	snap1.root.CopyRootRev = 2
	snap1.root.CopyRootPath = "/b.txt"

	if _, _, ccErr := snap1.ClosestCopy(ctx, "/a.txt"); !errors.Is(ccErr, svn.ErrFSCorrupt) {
		t.Fatalf("ClosestCopy(future root CopyRootRev) = %v, want ErrFSCorrupt", ccErr)
	}
	if _, hErr := snap1.NodeHistory(ctx, "/a.txt", true); !errors.Is(hErr, svn.ErrFSCorrupt) {
		t.Fatalf("NodeHistory(future root CopyRootRev) = %v, want ErrFSCorrupt", hErr)
	}
}

func TestNodeOriginsReadCanceledContext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "origin-canceled")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format 2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Pre-canceled context aborts readNodeOriginBytesFromRoot immediately.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if _, cErr := readNodeOriginBytesFromRoot(cCtx.Done(), cCtx.Err, dbRoot, filepath.Join("node-origins", "0"), "0"); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("readNodeOriginBytesFromRoot(canceled) = %v, want context.Canceled", cErr)
	}
}
