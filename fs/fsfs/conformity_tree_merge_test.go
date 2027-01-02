package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// --- changes_trailer_history_conformity_test.go ---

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

// --- inherited_mergeinfo_conformity_test.go ---

func formatCatalogStrings(cat mergeinfo.Catalog) map[string]string {
	if len(cat) == 0 {
		return nil
	}
	out := make(map[string]string, len(cat))
	for k, info := range cat {
		out[k] = mergeinfo.String(info)
	}
	return out
}

func TestMergeinfoForPathsModesAdjustmentIssue3896AndLinearFallbackConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver and invalid inheritance enum return ErrIncorrectParams.
	var nilRoot *Root
	if _, err := nilRoot.MergeinfoForPaths(ctx, []string{"/"}, mergeinfo.InheritanceExplicit, false, true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.MergeinfoForPaths = %v, want ErrIncorrectParams", err)
	}

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/old", "/copy", "/noninh", "/noninh/sub", "/masked", "/masked/child", "/masked/child/grand", "/masked/sibling"} {
		if err = txRoot.MakeDir(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/old/f", "/copy/f"} {
		if err = txRoot.MakeFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		if err = txRoot.ApplyText(ctx, f, bytes.NewReader([]byte("x\n"))); err != nil {
			t.Fatal(err)
		}
	}
	for p, raw := range map[string]string{
		"/":                   "/src:1,2*",
		"/copy":               "/other:3-4,5*",
		"/copy/f":             "/file:6",
		"/noninh":             "/trunk:9*",
		"/masked":             "/valid:1-3",
		"/masked/child":       "not-valid-mergeinfo",
		"/masked/child/grand": "/grand:7",
		"/masked/sibling":     "/sib:8",
	} {
		if err = txRoot.ChangeNodeProp(ctx, p, svnprops.Mergeinfo, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	snapIface, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	snap := snapIface.(*Root)

	if _, badInhErr := snap.MergeinfoForPaths(ctx, []string{"/"}, mergeinfo.Inheritance(99), false, true); !errors.Is(badInhErr, svn.ErrIncorrectParams) {
		t.Fatalf("MergeinfoForPaths(invalid inheritance) = %v, want ErrIncorrectParams", badInhErr)
	}
	if _, nulErr := snap.MergeinfoForPaths(ctx, []string{"/bad\x00path"}, mergeinfo.InheritanceExplicit, false, true); !errors.Is(nulErr, svn.ErrFSPathSyntax) {
		t.Fatalf("MergeinfoForPaths(NUL path) = %v, want ErrFSPathSyntax", nulErr)
	}
	if _, nfErr := snap.MergeinfoForPaths(ctx, []string{"/does-not-exist"}, mergeinfo.InheritanceInherited, false, true); !errors.Is(nfErr, svn.ErrFSNotFound) {
		t.Fatalf("MergeinfoForPaths(missing path) = %v, want ErrFSNotFound", nfErr)
	}

	// 2. Explicit, Inherited, NearestAncestor + adjustInherited true/false + descendants.
	for _, tc := range []struct {
		name        string
		path        string
		mode        mergeinfo.Inheritance
		descendants bool
		adjust      bool
		want        map[string]string
	}{
		{"explicit_miss", "old/f", mergeinfo.InheritanceExplicit, false, true, nil},
		{"explicit_with_desc", "copy", mergeinfo.InheritanceExplicit, true, true, map[string]string{"copy": "/other:3-4,5*", "copy/f": "/file:6"}},
		{"inherited_adjusted", "old/f", mergeinfo.InheritanceInherited, false, true, map[string]string{"old/f": "/src/old/f:1"}},
		{"inherited_unadjusted", "old/f", mergeinfo.InheritanceInherited, false, false, map[string]string{"old/f": "/src:1,2*"}},
		{"inherited_self", "copy", mergeinfo.InheritanceInherited, false, true, map[string]string{"copy": "/other:3-4,5*"}},
		{"nearest_ancestor_file", "copy/f", mergeinfo.InheritanceNearestAncestor, false, true, map[string]string{"copy/f": "/other/f:3-4"}},
		{"nearest_ancestor_with_desc", "copy", mergeinfo.InheritanceNearestAncestor, true, true, map[string]string{"copy": "/src/copy:1", "copy/f": "/file:6"}},
		{"non_inheritable_only_ancestor", "noninh/sub", mergeinfo.InheritanceInherited, false, true, map[string]string{"noninh/sub": ""}},
		{"issue_3896_masks_ancestor", "masked/child", mergeinfo.InheritanceInherited, false, true, nil},
		{"issue_3896_descendants_skip_malformed_and_keep_siblings_and_grandchildren", "masked", mergeinfo.InheritanceExplicit, true, true, map[string]string{
			"masked":             "/valid:1-3",
			"masked/child/grand": "/grand:7",
			"masked/sibling":     "/sib:8",
		}},
	} {
		cat, mErr := snap.MergeinfoForPaths(ctx, []string{tc.path}, tc.mode, tc.descendants, tc.adjust)
		if mErr != nil {
			t.Fatalf("%s: %v", tc.name, mErr)
		}
		got := formatCatalogStrings(cat)
		if !maps.Equal(got, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Legacy Root.Mergeinfo contract still surfaces ErrMergeinfoParseError on malformed descendants.
	if _, legacyErr := snap.Mergeinfo(ctx, "/masked", true); !errors.Is(legacyErr, svn.ErrMergeinfoParseError) {
		t.Fatalf("legacy Root.Mergeinfo(/masked, true) = %v, want ErrMergeinfoParseError", legacyErr)
	}

	// Nearest-ancestor walk skips loading target properties while still populating targetNode.
	nearestSt, err := snap.walkMergeinfoAncestry(ctx, "/copy/f", mergeinfo.InheritanceNearestAncestor, true)
	if err != nil {
		t.Fatal(err)
	}
	if nearestSt.hasTarget || nearestSt.targetRaw != nil || nearestSt.targetNode.Kind != svn.NodeFile || !nearestSt.hasNearest || nearestSt.nearestPath != "/copy" {
		t.Fatalf("walkMergeinfoAncestry(NearestAncestor, /copy/f) = %+v, want target props skipped and targetNode/nearest populated", nearestSt)
	}

	// 3. Linear upgraded repository (LayoutLinear without minfo-cnt/minfo-here)
	// resolves inherited mergeinfo accurately via !trustCounts fallback.
	linDir := filepath.Join(t.TempDir(), "linear")
	linFS, err := Create(ctx, linDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	ltx, err := linFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr, err := ltx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeDir(ctx, "/branch"); err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeDir(ctx, "/branch/sub"); err != nil {
		t.Fatal(err)
	}
	if err = lr.ChangeNodeProp(ctx, "/branch", svnprops.Mergeinfo, []byte("/trunk:1-2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, linFS)

	linRoot, err := os.OpenRoot(linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linRoot.Close() })
	if err = linRoot.Chmod("db/format", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = linRoot.WriteFile("db/format", []byte("8\nlayout linear\naddressing physical\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upFS, err := Open(ctx, linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, upFS) })
	upR1, err := upFS.revisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	upCat, err := upR1.MergeinfoForPaths(ctx, []string{"/branch/sub"}, mergeinfo.InheritanceInherited, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := formatCatalogStrings(upCat); !maps.Equal(got, map[string]string{"branch/sub": "/trunk/sub:1-2"}) {
		t.Fatalf("upgraded linear MergeinfoForPaths = %v", got)
	}

	// Explicit mode on LayoutLinear does not load ancestor property representations.
	corruptRootCopy := *upR1
	corruptRootCopy.root.Properties = &Representation{Revision: 99, Item: 99, Length: 99, ExpandedSize: 99}
	expCat, err := corruptRootCopy.MergeinfoForPaths(ctx, []string{"/branch"}, mergeinfo.InheritanceExplicit, false, true)
	if err != nil {
		t.Fatalf("linear InheritanceExplicit with unreadable root props = %v, want nil", err)
	}
	if got := formatCatalogStrings(expCat); !maps.Equal(got, map[string]string{"branch": "/trunk:1-2"}) {
		t.Fatalf("linear InheritanceExplicit(/branch) = %v", got)
	}
}

// --- merge_fold_txn_conformity_test.go ---

func TestMergeApacheFileAndDirStructureConflictConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	// Seed r1 with /f.txt and /dir/existing.txt.
	seed, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := seed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = sr.ApplyText(ctx, "/f.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeFile(ctx, "/dir/existing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = sr.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("e1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// 1a. Orthogonal file text + property edits merge cleanly, while concurrent
	// file replacement vs property edit conflicts at '/f.txt'.
	localPropTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	localPropRoot, err := localPropTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = localPropRoot.ChangeNodeProp(ctx, "/f.txt", "my:prop", []byte("val")); err != nil {
		t.Fatal(err)
	}

	upTextTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	upTextRoot, err := upTextTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upTextRoot.ApplyText(ctx, "/f.txt", strings.NewReader("v2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = upTextTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev3, err := localPropTxn.Commit(ctx, nil, false)
	if err != nil || rev3 != 3 {
		t.Fatalf("orthogonal file prop + text Commit = (%d, %v), want (3, nil)", rev3, err)
	}

	// 1b. Concurrent file replacement (Delete+MakeFile) vs upstream modification conflicts at '/f.txt'.
	localReplaceTxn, err := f.BeginTxn(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = localReplaceTxn.Abort(ctx) }()
	localReplaceRoot, err := localReplaceTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = localReplaceRoot.Delete(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = localReplaceRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}

	upPropTxn, err := f.BeginTxn(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	upPropRoot, err := upPropTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upPropRoot.ChangeNodeProp(ctx, "/f.txt", "up:prop", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if _, err = upPropTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = localReplaceTxn.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) || !strings.Contains(err.Error(), "'/f.txt'") {
		t.Fatalf("concurrent file replace vs prop Commit = %v, want ErrFSConflict at '/f.txt'", err)
	}

	// 2a. Directory propchange vs upstream in-place child content edit SUCCEEDS
	// (Apache compare_dir_structure == FALSE because /dir/existing.txt keeps its node+copy ID).
	dirPropOKTxn, err := f.BeginTxn(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	dirPropOKRoot, err := dirPropOKTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropOKRoot.ChangeNodeProp(ctx, "/dir", "dir:ok", []byte("yes")); err != nil {
		t.Fatal(err)
	}

	upChildModTxn, err := f.BeginTxn(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	upChildModRoot, err := upChildModTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upChildModRoot.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("e2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = upChildModTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev6, err := dirPropOKTxn.Commit(ctx, nil, false)
	if err != nil || rev6 != 6 {
		t.Fatalf("dir propchange + upstream child content edit = (%d, %v), want (6, nil)", rev6, err)
	}

	// 2b. Directory propchange vs upstream child addition CONFLICTS at '/dir' (Issues #418, #2751).
	dirPropBadTxn, err := f.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dirPropBadTxn.Abort(ctx) }()
	dirPropBadRoot, err := dirPropBadTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropBadRoot.ChangeNodeProp(ctx, "/dir", "dir:bad", []byte("no")); err != nil {
		t.Fatal(err)
	}

	upChildAddTxn, err := f.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	upChildAddRoot, err := upChildAddTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upChildAddRoot.MakeFile(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = upChildAddTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = dirPropBadTxn.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) || !strings.Contains(err.Error(), "'/dir'") {
		t.Fatalf("dir propchange vs upstream child add Commit = %v, want ErrFSConflict at '/dir'", err)
	}

	// 2c. Directory propchange when an intermediate revision adds /dir/tmp and
	// a later revision deletes /dir/tmp SUCCEEDS because HEAD's child structure
	// matches the base revision (Apache tree.c:merge compares ancestor vs HEAD).
	dirPropTransientTxn, err := f.BeginTxn(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	dirPropTransientRoot, err := dirPropTransientTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropTransientRoot.ChangeNodeProp(ctx, "/dir", "dir:transient-ok", []byte("1")); err != nil {
		t.Fatal(err)
	}
	addTmpTxn, err := f.BeginTxn(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	addTmpRoot, err := addTmpTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = addTmpRoot.MakeFile(ctx, "/dir/tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = addTmpTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	delTmpTxn, err := f.BeginTxn(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	delTmpRoot, err := delTmpTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = delTmpRoot.Delete(ctx, "/dir/tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = delTmpTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev10, err := dirPropTransientTxn.Commit(ctx, nil, false)
	if err != nil || rev10 != 10 {
		t.Fatalf("dir propchange after transient add+delete Commit = (%d, %v), want (10, nil)", rev10, err)
	}

	// 2d. Empty transaction opened at r1 rebases cleanly onto HEAD (r10) and commits r11.
	emptyTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = emptyTxn.ChangeProperty(ctx, "svn:log", []byte("empty rebase")); err != nil {
		t.Fatal(err)
	}
	rev11, err := emptyTxn.Commit(ctx, nil, false)
	if err != nil || rev11 != 11 {
		t.Fatalf("empty txn rebase Commit = (%d, %v), want (11, nil)", rev11, err)
	}
	r11, err := f.RevisionRoot(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r11.CheckPath(ctx, "/dir/added.txt"); cErr != nil || kind != svn.NodeFile {
		t.Fatalf("r11 CheckPath(/dir/added.txt) = (%v, %v), want (NodeFile, nil)", kind, cErr)
	}

	// 2e. Mid-merge cancellation after upstream both deletes an existing child
	// (/dir/added.txt) and adds a new child (/dir/new-up.txt) while local txn
	// adds /dir/local-retry.txt AND modifies a later sibling /zz-sub/leaf.txt
	// leaves the transaction untouched so a retry Commit with a live ctx succeeds.
	setupZTxn, err := f.BeginTxn(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	szRoot, err := setupZTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = szRoot.MakeDir(ctx, "/zz-sub"); err != nil {
		t.Fatal(err)
	}
	if err = szRoot.MakeFile(ctx, "/zz-sub/leaf.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = setupZTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	retryTxn, err := f.BeginTxn(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	retryRoot, err := retryTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = retryRoot.MakeFile(ctx, "/dir/local-retry.txt"); err != nil {
		t.Fatal(err)
	}
	if err = retryRoot.ApplyText(ctx, "/zz-sub/leaf.txt", strings.NewReader("local-z\n")); err != nil {
		t.Fatal(err)
	}

	upDelAddTxn, err := f.BeginTxn(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	upDelAddRoot, err := upDelAddTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.Delete(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.MakeFile(ctx, "/dir/new-up.txt"); err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.MakeFile(ctx, "/zz-sub/up-sibling.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = upDelAddTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Simulate mergeTxnNode failing/canceling in /zz-sub AFTER /dir's deletions
	// and additions have already been processed by mergeTxnChildren.
	latest13, err := f.revisionRootChecked(ctx, 13)
	if err != nil {
		t.Fatal(err)
	}
	stepCtx := &nthErrContext{Context: ctx, failAt: 5}
	if mErr := mergeTxnNode(stepCtx, retryTxn.(*Transaction).root.node, latest13, latest13.root, "/", 0); !errors.Is(mErr, context.Canceled) {
		t.Fatalf("canceled mergeTxnNode = %v, want context.Canceled", mErr)
	}
	canceledSubCtx, cancelSub := context.WithCancel(ctx)
	cancelSub()
	if subErr := mergeTxnNode(canceledSubCtx, retryTxn.(*Transaction).root.node.children["zz-sub"], latest13, latest13.root, "/zz-sub", 1); !errors.Is(subErr, context.Canceled) {
		t.Fatalf("canceled subdir mergeTxnNode = %v, want context.Canceled", subErr)
	}

	// Retrying Commit with a live context succeeds without false ErrFSConflict
	// on /dir/added.txt (deleted upstream) or /dir/new-up.txt (added upstream).
	rev14, err := retryTxn.Commit(ctx, nil, false)
	if err != nil || rev14 != 14 {
		t.Fatalf("retry Commit after canceled merge = (%d, %v), want (14, nil)", rev14, err)
	}
	r14, err := f.RevisionRoot(ctx, 14)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r14.CheckPath(ctx, "/dir/added.txt"); cErr != nil || kind != svn.NodeNone {
		t.Fatalf("r14 /dir/added.txt = (%v, %v), want (NodeNone, nil)", kind, cErr)
	}
	for _, present := range []string{"/dir/new-up.txt", "/dir/local-retry.txt", "/zz-sub/up-sibling.txt"} {
		if kind, cErr := r14.CheckPath(ctx, present); cErr != nil || kind != svn.NodeFile {
			t.Fatalf("r14 %s = (%v, %v), want (NodeFile, nil)", present, kind, cErr)
		}
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, vErr := svnCommand(t, svnadmin, "verify", "-q", repoDir).CombinedOutput(); vErr != nil {
			t.Fatalf("svnadmin verify after merges: %v\n%s", vErr, out)
		}
	}
}

func TestFoldChangeOrderingResetReplaceAndTxnSequenceBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Apache fold_change / process_changes conformity.
	newRoot := func() *TxnRoot {
		return &TxnRoot{transaction: &Transaction{
			changes:   make(map[string]fsapi.PathChange),
			legacyIDs: map[string]string{"/reset-me": "1.0.t0-1"},
		}}
	}

	// Non-add change following delete is rejected as ErrFSCorrupt.
	tr1 := newRoot()
	if err := tr1.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeDelete, NodeKind: svn.NodeFile}); err != nil {
		t.Fatal(err)
	}
	if err := tr1.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeModify, NodeKind: svn.NodeFile, TextModified: true}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("modify after delete = %v, want ErrFSCorrupt", err)
	}

	// Add on preexisting non-deleted path is rejected as ErrFSCorrupt.
	for _, prior := range []fsapi.ChangeKind{fsapi.ChangeAdd, fsapi.ChangeModify, fsapi.ChangeReplace} {
		tr := newRoot()
		if err := tr.recordChange(fsapi.PathChange{Path: "/p", Kind: prior, NodeKind: svn.NodeFile}); err != nil {
			t.Fatal(err)
		}
		if err := tr.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile}); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("add after %s = %v, want ErrFSCorrupt", prior, err)
		}
	}

	// Replacing a directory with a file prunes prior descendant changes, and
	// ChangeReset drops changes, deletions, and legacyIDs.
	tr2 := newRoot()
	for _, ch := range []fsapi.PathChange{
		{Path: "/dir/sub", Kind: fsapi.ChangeModify, NodeKind: svn.NodeFile, TextModified: true},
		{Path: "/dir", Kind: fsapi.ChangeReplace, NodeKind: svn.NodeFile, TextModified: true},
		{Path: "/reset-me", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile},
		{Path: "/reset-me", Kind: fsapi.ChangeReset, NodeKind: svn.NodeFile},
	} {
		if err := tr2.recordChange(ch); err != nil {
			t.Fatal(err)
		}
	}
	if _, leaked := tr2.transaction.changes["/dir/sub"]; leaked {
		t.Fatalf("expected ChangeReplace(NodeFile) on /dir to prune /dir/sub: %+v", tr2.transaction.changes)
	}
	if _, exists := tr2.transaction.changes["/reset-me"]; exists {
		t.Fatalf("expected ChangeReset to remove /reset-me: %+v", tr2.transaction.changes)
	}
	if _, exists := tr2.transaction.legacyIDs["/reset-me"]; exists {
		t.Fatalf("expected ChangeReset to remove legacyIDs[/reset-me]: %+v", tr2.transaction.legacyIDs)
	}

	// parseChanges (root == nil) also folds ChangeReset instead of emitting a reset entry.
	parsed, err := parseChanges([]byte("0.0.r1/1 add-file true false /tmp\n\n0.0.r1/1 reset-file false false /tmp\n\n\n"))
	if err != nil || len(parsed) != 0 {
		t.Fatalf("parseChanges(add + reset) = (%v, %v), want empty map", parsed, err)
	}

	// 2. Transaction nextNode/nextCopy sequence overflow guards and OpenTxn checks:
	// both MaxInt64 and MaxInt64-1 are rejected before incrementing so a committed
	// next-ids or mutable copy ID never reaches MaxInt64.
	for _, ceiling := range []int64{math.MaxInt64 - 1, math.MaxInt64} {
		overflowTxn := &Transaction{nextNode: ceiling, nextCopy: ceiling}
		if _, nErr := overflowTxn.nextTempNodeID(); !errors.Is(nErr, svn.ErrFSCorrupt) {
			t.Fatalf("nextTempNodeID(%d) = %v, want ErrFSCorrupt", ceiling, nErr)
		}
		if _, cErr := overflowTxn.nextTempCopyID(); !errors.Is(cErr, svn.ErrFSCorrupt) {
			t.Fatalf("nextTempCopyID(%d) = %v, want ErrFSCorrupt", ceiling, cErr)
		}
	}

	// OpenTxn rejects mutable node with copyfrom but missing pred, and rejects
	// mutable copy IDs at MaxInt64-1 that would push nextCopy to MaxInt64.
	repoDir := filepath.Join(t.TempDir(), "opentxn-repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	seed, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := seed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeDir(ctx, "/src"); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/badcopy"); err != nil {
		t.Fatal(err)
	}

	rawTxn := txn.(*Transaction)
	badChildNode := rawTxn.root.node.children["badcopy"]
	badNodePath := rawTxn.nodePath(badChildNode)
	badRecord := "id: " + rawTxn.txnNodeID(badChildNode) + "\ntype: dir\ncount: 0\ntext: -1\ncpath: /badcopy\ncopyfrom: 1 /src\n\n"
	if err = os.WriteFile(badNodePath, []byte(badRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, oErr := f.OpenTxn(ctx, txn.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(copyfrom without pred) = %v, want ErrFSCorrupt", oErr)
	}

	// restoreNodeMetadata rejects _<MaxInt64-1> mutable copy IDs.
	maxMinusOneBase36 := "_" + strconv.FormatInt(math.MaxInt64-1, txnSequenceBase)
	metaErr := rawTxn.restoreNodeMetadata(&txnNode{}, &NodeRevision{
		ID:          ID{Node: "0", Copy: maxMinusOneBase36, Revision: svn.InvalidRevnum},
		Predecessor: &ID{Node: "0", Copy: "0", Revision: 1, Item: 2},
	})
	if !errors.Is(metaErr, svn.ErrFSCorrupt) {
		t.Fatalf("restoreNodeMetadata(copy=%s) = %v, want ErrFSCorrupt", maxMinusOneBase36, metaErr)
	}
}

type nthErrContext struct {
	context.Context //nolint:containedctx // deterministic step-counting cancellation test helper
	calls           int
	failAt          int
}

func (c *nthErrContext) Err() error {
	c.calls++
	if c.calls >= c.failAt {
		return context.Canceled
	}
	return c.Context.Err()
}

// --- merge_lockgate_conformity_test.go ---

func TestDeepMergeTxnNodeAutoMergeKindConflictDepthAndLockGateCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. Deep 16-level concurrent auto-merge preserves both sibling edits,
	// drops stale cached base properties when upstream updates a directory prop,
	// and passes FS.Verify.
	txSeed, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	rSeed, err := txSeed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur := ""
	for d := range 16 {
		cur += "/level" + strconv.Itoa(d)
		if err = rSeed.MakeDir(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	for _, leaf := range []string{cur + "/left.txt", cur + "/right.txt", cur + "/del.txt"} {
		if err = rSeed.MakeFile(ctx, leaf); err != nil {
			t.Fatal(err)
		}
		if err = rSeed.ApplyText(ctx, leaf, bytes.NewReader([]byte("seed\n"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txSeed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txLeft, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rLeft, err := txLeft.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Preload properties on cur before upstream modifies cur's property so
	// mergeTxnNode exercises the !node.propsModified cache invalidation path.
	if _, err = rLeft.NodeProps(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if err = rLeft.ApplyText(ctx, cur+"/left.txt", bytes.NewReader([]byte("left-edit\n"))); err != nil {
		t.Fatal(err)
	}

	txRight, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rRight, err := txRight.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rRight.ApplyText(ctx, cur+"/right.txt", bytes.NewReader([]byte("right-edit\n"))); err != nil {
		t.Fatal(err)
	}
	if err = rRight.Delete(ctx, cur+"/del.txt"); err != nil {
		t.Fatal(err)
	}
	if err = rRight.ChangeNodeProp(ctx, cur, "svn:ignore", []byte("*.bak\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = txRight.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	revLeft, err := txLeft.Commit(ctx, nil, false)
	if err != nil || revLeft != 3 {
		t.Fatalf("txLeft.Commit = (%d, %v), want (3, nil)", revLeft, err)
	}
	if err = fsys.Verify(ctx, 0, 3); err != nil {
		t.Fatalf("Verify(0..3): %v", err)
	}

	snap3, err := fsys.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	props3, err := snap3.NodeProps(ctx, cur)
	if err != nil || string(props3["svn:ignore"]) != "*.bak\n" {
		t.Fatalf("merged dir props = (%v, %v)", props3, err)
	}
	if kind, kErr := snap3.CheckPath(ctx, cur+"/del.txt"); kErr != nil || kind != svn.NodeNone {
		t.Fatalf("deleted sibling = (%v, %v), want NodeNone", kind, kErr)
	}
	for _, wantLeaf := range []struct {
		path string
		body string
	}{
		{cur + "/left.txt", "left-edit\n"},
		{cur + "/right.txt", "right-edit\n"},
	} {
		var buf bytes.Buffer
		if fErr := snap3.FileContents(ctx, wantLeaf.path, &buf); fErr != nil || buf.String() != wantLeaf.body {
			t.Fatalf("FileContents(%s) = (%q, %v), want %q", wantLeaf.path, buf.String(), fErr, wantLeaf.body)
		}
	}

	// 2. mergeTxnNode rejects kind mismatch with ErrFSConflict and excessive depth with ErrFSCorrupt.
	s3 := snap3.(*Root)
	if kErr := mergeTxnNode(ctx, &txnNode{kind: svn.NodeFile}, s3, s3.root, "/", 0); !errors.Is(kErr, svn.ErrFSConflict) {
		t.Fatalf("mergeTxnNode(kind mismatch) = %v, want ErrFSConflict", kErr)
	}
	if dErr := mergeTxnNode(ctx, &txnNode{kind: svn.NodeDir}, s3, s3.root, "/", maxTxnTreeDepth+1); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("mergeTxnNode(maxTxnTreeDepth+1) = %v, want ErrFSCorrupt", dErr)
	}

	// 3. Shared lockGate ref counting removes the repository's write-lock gate once idle.
	lockKey, err := repoLockKey(fsys.Path(), "write-lock")
	if err != nil {
		t.Fatal(err)
	}
	gatesMu.Lock()
	_, leaked := lockGates[lockKey]
	gatesMu.Unlock()
	if leaked {
		t.Fatalf("expected lockGates[%q] to be removed after idle release", lockKey)
	}
}

// --- node_origin_conformity_test.go ---

func TestNodeOriginO1NewStyleAndLegacyNodeOriginsCacheConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 repository: NodeOrigin resolves "/" -> 0 and "<counter>-<rev>"
	// in O(1) across modifications and copies without walking predecessors.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	for rev := range 5 {
		tx, bErr := f8.BeginTxn(ctx, svn.Revnum(rev))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		switch rev {
		case 0:
			if err = tr.MakeDir(ctx, "/trunk"); err != nil {
				t.Fatal(err)
			}
			if err = tr.MakeFile(ctx, "/trunk/a.txt"); err != nil {
				t.Fatal(err)
			}
		case 3:
			if err = tr.Copy(ctx, 3, "/trunk", "/branch"); err != nil {
				t.Fatal(err)
			}
		}
		target := "/trunk/a.txt"
		if rev == 4 {
			target = "/branch/a.txt"
		}
		if err = tr.ApplyText(ctx, target, bytes.NewReader([]byte("x\n"))); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	r5, err := f8.RevisionRoot(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if origRoot, rErr := r5.NodeOrigin(ctx, "/"); rErr != nil || origRoot != 0 {
		t.Fatalf("NodeOrigin(/) = (%d, %v), want (0, nil)", origRoot, rErr)
	}
	if origBranch, bErr := r5.NodeOrigin(ctx, "/branch/a.txt"); bErr != nil || origBranch != 1 {
		t.Fatalf("NodeOrigin(/branch/a.txt) = (%d, %v), want (1, nil)", origBranch, bErr)
	}

	// Corrupt new-style node IDs (future origin > node.ID.Revision, zero,
	// non-numeric, empty counter, or int64 overflow) are rejected by NodeOrigin.
	for _, badNodeID := range []string{"0-6", "0-0", "0-abc", "-1", " -1", "0-99999999999999999999999"} {
		corruptRoot := *r5.(*Root)
		corruptRoot.root.ID = ID{Node: badNodeID, Copy: "0", Revision: 5, Item: 2}
		if _, nErr := corruptRoot.NodeOrigin(ctx, "/"); !errors.Is(nErr, svn.ErrFSCorrupt) || !strings.Contains(nErr.Error(), "invalid node-ID origin revision") {
			t.Fatalf("NodeOrigin(bad ID %q) = %v, want ErrFSCorrupt('invalid node-ID origin revision')", badNodeID, nErr)
		}
	}

	// readPredecessor rejects equal/future predecessor revisions independently.
	if _, badErr := r5.(*Root).filesystem.readPredecessor(ctx, 2, ID{Node: "0-1", Copy: "0", Revision: 2, Item: 4}, make(map[ID]struct{})); !errors.Is(badErr, svn.ErrFSCorrupt) {
		t.Fatalf("readPredecessor(same/future rev) = %v, want ErrFSCorrupt", badErr)
	}

	// 2. Legacy format 2 repository: NodeOrigin populates Apache-compatible
	// db/node-origins/<shard> hashfiles, reuses them across fresh *FS opens,
	// detects conflicting on-disk origin records, and tolerates read-only dirs.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	// Create 40 files in r1 so global base-36 node IDs span both 1-char ("1".."z")
	// and 2-char ("10"..) shards, then copy and modify in r2..r3.
	tx1, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		p := "/f-" + strconv.Itoa(i) + ".txt"
		if err = r1Tx.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = r1Tx.ApplyText(ctx, p, bytes.NewReader([]byte("seed\n"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := f2.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/f-0.txt", "/copied-0.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/f-38.txt", "/copied-38.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx3, err := f2.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r3Tx, err := tx3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3Tx.ApplyText(ctx, "/copied-38.txt", bytes.NewReader([]byte("updated\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx3.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	f2R3, err := f2.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/copied-0.txt", "/copied-38.txt"} {
		orig, oErr := f2R3.NodeOrigin(ctx, target)
		if oErr != nil || orig != 1 {
			t.Fatalf("legacy NodeOrigin(%s) = (%d, %v), want (1, nil)", target, orig, oErr)
		}
	}

	// Verify Apache shard layout: 1-char node IDs ("0"–"z", e.g. f-0.txt) map to
	// db/node-origins/0 (fs_fs.c:path_node_origin), while 2-char node IDs ("10"–"1z",
	// e.g. f-38.txt) map to db/node-origins/1 without colliding!
	n0, err := f2R3.(*Root).NodeRevisionAt(ctx, "/copied-0.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon0, shard0, ok0 := legacyNodeOriginShard(n0.ID.Node)
	if !ok0 || len(canon0) != 1 || shard0 != "0" {
		t.Fatalf("legacyNodeOriginShard(%q) = (%q, %q, %v), want 1-char ID in shard '0'", n0.ID.Node, canon0, shard0, ok0)
	}

	n38, err := f2R3.(*Root).NodeRevisionAt(ctx, "/copied-38.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon38, shard38, ok := legacyNodeOriginShard(n38.ID.Node)
	if !ok || len(canon38) < 2 || shard38 != canon38[:len(canon38)-1] {
		t.Fatalf("legacyNodeOriginShard(%q) = (%q, %q, %v)", n38.ID.Node, canon38, shard38, ok)
	}
	shardFile := filepath.Join(f2Dir, "db", "node-origins", shard38)
	repoOSRoot, err := os.OpenRoot(f2Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoOSRoot.Close() })

	rawShard0, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", "0"))
	if err != nil {
		t.Fatalf("expected persisted db/node-origins/0 for 1-char ID %q: %v", canon0, err)
	}
	parsedShard0, err := hashfile.Read(bytes.NewReader(rawShard0))
	if err != nil || !strings.HasPrefix(string(parsedShard0[canon0]), n0.ID.Node+".") {
		t.Fatalf("unexpected db/node-origins/0 contents: (%v, %v)", parsedShard0, err)
	}

	rawShard, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", shard38))
	if err != nil {
		t.Fatalf("expected persisted db/node-origins/%s: %v", shard38, err)
	}
	parsedShard, err := hashfile.Read(bytes.NewReader(rawShard))
	if err != nil || !strings.HasPrefix(string(parsedShard[canon38]), n38.ID.Node+".") {
		t.Fatalf("unexpected db/node-origins/%s contents: (%v, %v)", shard38, parsedShard, err)
	}
	if _, collided := parsedShard[canon0]; collided {
		t.Fatalf("1-char ID %q must not be written into 2-char shard db/node-origins/%s: %v", canon0, shard38, parsedShard)
	}

	// Subversion 1.9+ util.c compatibility: if an external svn 1.9+ binary wrote
	// a 1-char key into db/node-origins/<c> when db/node-origins/0 is absent,
	// readLegacyNodeOriginOnDisk still finds it without re-walking history.
	n1, err := f2R3.(*Root).NodeRevisionAt(ctx, "/f-1.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon1, _, ok1 := legacyNodeOriginShard(n1.ID.Node)
	if !ok1 || len(canon1) != 1 || canon1 == "0" {
		t.Fatalf("expected non-zero 1-char ID for /f-1.txt, got %q", n1.ID.Node)
	}
	var svn19Buf bytes.Buffer
	if err = hashfile.Write(&svn19Buf, svn.Props{canon1: []byte(n1.ID.String())}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f2Dir, "db", "node-origins", canon1), svn19Buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	gotRev, gotFound, err := readLegacyNodeOriginOnDisk(filepath.Join(f2Dir, "db", "node-origins"), "0", canon1, n1.ID)
	if err != nil || !gotFound || gotRev != 1 {
		t.Fatalf("readLegacyNodeOriginOnDisk(svn 1.9+ shard %q) = (%d, %v, %v), want (1, true, nil)", canon1, gotRev, gotFound, err)
	}

	// Reopening with a fresh Cache reads directly from db/node-origins/<shard>.
	reopened, err := Open(ctx, f2Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	reR3, err := reopened.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if orig, oErr := reR3.NodeOrigin(ctx, "/copied-38.txt"); oErr != nil || orig != 1 {
		t.Fatalf("reopened legacy NodeOrigin = (%d, %v), want (1, nil)", orig, oErr)
	}

	// Conflicting existing entry in db/node-origins/<shard> is rejected with ErrFSCorrupt.
	if pErr := persistNodeOriginToFile(shardFile, canon38, n38.ID.Node+".0.r2/999"); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "conflicting value") {
		t.Fatalf("persistNodeOriginToFile(conflict) = %v, want ErrFSCorrupt('conflicting value')", pErr)
	}

	// Non-permission storage failure (e.g. shardPath is a directory -> EISDIR) is propagated, NOT swallowed!
	badDirShard := filepath.Join(f2Dir, "db", "node-origins", "isdir")
	if err = os.MkdirAll(badDirShard, 0o755); err != nil {
		t.Fatal(err)
	}
	if ioErr := persistNodeOriginToFile(badDirShard, "isdir0", "isdir0.0.r1/10"); ioErr == nil {
		t.Fatal("expected non-permission storage error on directory shardPath to propagate")
	}

	// Concurrent NodeOrigin calls across separate *FS handles for distinct legacy
	// IDs sharing shard "1" ("10", "11", "12", "13" -> f-34..f-37) preserve ALL entries!
	if err = os.RemoveAll(filepath.Join(f2Dir, "db", "node-origins")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for idx := 34; idx <= 39; idx++ {
		targetPath := "/f-" + strconv.Itoa(idx) + ".txt"
		wg.Go(func() {
			handle, oErr := Open(ctx, f2Dir)
			if oErr != nil {
				t.Errorf("Open: %v", oErr)
				return
			}
			defer func() { _ = handle.Close() }()
			root, rErr := handle.RevisionRoot(ctx, 3)
			if rErr != nil {
				t.Errorf("RevisionRoot: %v", rErr)
				return
			}
			if orig, nErr := root.NodeOrigin(ctx, targetPath); nErr != nil || orig != 1 {
				t.Errorf("concurrent NodeOrigin(%s) = (%d, %v), want (1, nil)", targetPath, orig, nErr)
			}
		})
	}
	wg.Wait()

	mergedRaw, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", "1"))
	if err != nil {
		t.Fatal(err)
	}
	mergedMap, err := hashfile.Read(bytes.NewReader(mergedRaw))
	if err != nil {
		t.Fatal(err)
	}
	for idx := 34; idx <= 39; idx++ {
		nr, nErr := f2R3.(*Root).NodeRevisionAt(ctx, "/f-"+strconv.Itoa(idx)+".txt")
		if nErr != nil {
			t.Fatal(nErr)
		}
		canon, shard, _ := legacyNodeOriginShard(nr.ID.Node)
		if shard == "1" && len(mergedMap[canon]) == 0 {
			t.Fatalf("concurrent shard '1' write lost entry %q (got keys %v)", canon, mergedMap)
		}
	}

	// 3. Legacy lineage with > 1,024 copy hops (1,030 sequential copies on a cold
	// cache) succeeds without false cyclic-copy rejection because revisions strictly decrease.
	chainDir := filepath.Join(t.TempDir(), "copy-chain")
	chainFS, err := Create(ctx, chainDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, chainFS) })

	const copyHops = 1030
	ctx0, err := chainFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	cr0, err := ctx0.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = cr0.MakeFile(ctx, "/hop-0"); err != nil {
		t.Fatal(err)
	}
	if _, err = ctx0.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	for hop := 1; hop <= copyHops; hop++ {
		tx, bErr := chainFS.BeginTxn(ctx, svn.Revnum(hop))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		prev := "/hop-" + strconv.Itoa(hop-1)
		next := "/hop-" + strconv.Itoa(hop)
		if err = tr.Copy(ctx, svn.Revnum(hop), prev, next); err != nil {
			t.Fatal(err)
		}
		if err = tr.Delete(ctx, prev); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	coldChainFS, err := Open(ctx, chainDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, coldChainFS) })
	chainHead, err := coldChainFS.RevisionRoot(ctx, copyHops+1)
	if err != nil {
		t.Fatal(err)
	}
	chainOrigin, err := chainHead.NodeOrigin(ctx, "/hop-"+strconv.Itoa(copyHops))
	if err != nil || chainOrigin != 1 {
		t.Fatalf("NodeOrigin(%d copy hops) = (%d, %v), want (1, nil)", copyHops, chainOrigin, err)
	}

	// 4. Cold-cache stepOriginCopySource resolves CopyFromRev/CopyFromPath directly
	// from copyRoot.nodeAt(copyPath) in O(depth) WITHOUT reading the copy revision's
	// changed-paths block (verified by corrupting r2's changed-paths payload while
	// keeping r2's noderevs and physical trailer intact).
	noChangesDir := filepath.Join(t.TempDir(), "no-changes-scan")
	ncFS, err := Create(ctx, noChangesDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	txA, err := ncFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	rATx, err := txA.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rATx.MakeFile(ctx, "/orig.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txA.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	txB, err := ncFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rBTx, err := txB.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rBTx.Copy(ctx, 1, "/orig.txt", "/copy.txt"); err != nil {
		t.Fatal(err)
	}
	if err = rBTx.MakeFile(ctx, "/unrelated.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txB.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, ncFS)

	// Corrupt the changed-paths section in db/revs/2 (at changesOffset) while
	// preserving all noderevs and the final "<root-offset> <changes-offset>\n" line.
	rev2Rel := filepath.Join("db", "revs", "2")
	ncOSRoot, err := os.OpenRoot(noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ncOSRoot.Close() })
	rev2Bytes, err := ncOSRoot.ReadFile(rev2Rel)
	if err != nil {
		t.Fatal(err)
	}
	trimmedRev2 := bytes.TrimSuffix(rev2Bytes, []byte("\n"))
	trailerIdx := bytes.LastIndexByte(trimmedRev2, '\n') + 1
	_, chOffBytes, _ := bytes.Cut(trimmedRev2[trailerIdx:], []byte(" "))
	chOff, okOff := parseNonNegInt64(chOffBytes)
	if !okOff || chOff <= 0 || int(chOff)+5 >= trailerIdx {
		t.Fatalf("unexpected r2 trailer %q", trimmedRev2[trailerIdx:])
	}
	copy(rev2Bytes[chOff:int(chOff)+5], "\x00BAD!")
	if err = ncOSRoot.Chmod(rev2Rel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = ncOSRoot.WriteFile(rev2Rel, rev2Bytes, 0o444); err != nil {
		t.Fatal(err)
	}

	coldNC, err := Open(ctx, noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, coldNC) })
	ncR2, err := coldNC.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm reading changed-paths on r2 WOULD fail with ErrFSCorrupt...
	if _, pErr := ncR2.PathsChanged(ctx); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("expected corrupted r2 PathsChanged to fail with ErrFSCorrupt, got %v", pErr)
	}
	// ...yet cold-cache NodeOrigin(/copy.txt) and NodeHistory(/copy.txt, true)
	// succeed in O(depth) via copyNode.CopyFromRev/CopyFromPath without reading changes!
	ncOrigin, err := ncR2.NodeOrigin(ctx, "/copy.txt")
	if err != nil || ncOrigin != 1 {
		t.Fatalf("cold NodeOrigin(/copy.txt) with corrupted r2 changes = (%d, %v), want (1, nil)", ncOrigin, err)
	}
	ncHist, err := ncR2.NodeHistory(ctx, "/copy.txt", true)
	if err != nil || len(ncHist) != 2 || ncHist[1].Path != "/orig.txt" {
		t.Fatalf("NodeHistory(/copy.txt, true) with corrupted r2 changes = (%v, %v)", ncHist, err)
	}

	// 5. Self-referencing copyfrom header ("copyfrom: 2 /orig.txt" on /copy.txt@2,
	// same byte length as "copyfrom: 1 /orig.txt") is rejected with ErrFSCorrupt
	// by BOTH NodeHistory(..., true) and cold NodeOrigin without recursing infinitely.
	testutil.Close(t, coldNC)
	selfCopyBytes := bytes.Replace(rev2Bytes, []byte("copyfrom: 1 /orig.txt\n"), []byte("copyfrom: 2 /orig.txt\n"), 1)
	if bytes.Equal(selfCopyBytes, rev2Bytes) {
		t.Fatal("expected to patch copyfrom: 1 /orig.txt in r2 noderev")
	}
	if err = ncOSRoot.Chmod(rev2Rel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = ncOSRoot.WriteFile(rev2Rel, selfCopyBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(filepath.Join(noChangesDir, "db", "node-origins")); err != nil {
		t.Fatal(err)
	}
	selfCopyFS, err := Open(ctx, noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, selfCopyFS) })
	scR2, err := selfCopyFS.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, hErr := scR2.NodeHistory(ctx, "/copy.txt", true); !errors.Is(hErr, svn.ErrFSCorrupt) || !strings.Contains(hErr.Error(), "invalid copy source") {
		t.Fatalf("NodeHistory(self-referencing copyfrom) = %v, want ErrFSCorrupt('invalid copy source')", hErr)
	}
	if _, oErr := scR2.NodeOrigin(ctx, "/copy.txt"); !errors.Is(oErr, svn.ErrFSCorrupt) || !strings.Contains(oErr.Error(), "invalid copy source") {
		t.Fatalf("NodeOrigin(self-referencing copyfrom) = %v, want ErrFSCorrupt('invalid copy source')", oErr)
	}
}

// --- optimal_dir_order_conformity_test.go ---

func TestOptimalDirOrderPhysicalVsLogicalAndGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver, nil/canceled context, path validation, missing/file target.
	var nilRoot *Root
	if err := nilRoot.OptimalDirOrder(ctx, "/", []string{"b", "a"}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.OptimalDirOrder = %v, want ErrIncorrectParams", err)
	}

	// 2. Physical addressing (format 6): newer revisions come first, and within
	// the same revision entries sort by ascending byte offset (compare_dir_entries_format6).
	physDir := filepath.Join(t.TempDir(), "phys")
	physFS, err := Create(ctx, physDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, physFS) })

	tx1, err := physFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/dir", "/dir/zeta", "/dir/alpha"} {
		if name == "/dir" {
			err = r1Tx.MakeDir(ctx, name)
		} else {
			err = r1Tx.MakeFile(ctx, name)
			if err == nil {
				err = r1Tx.ApplyText(ctx, name, bytes.NewReader([]byte(name)))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := physFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.MakeFile(ctx, "/dir/middle"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.ApplyText(ctx, "/dir/middle", bytes.NewReader([]byte("r2"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	physR2Iface, err := physFS.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	physR2 := physR2Iface.(*Root)

	// Determine exact physical Item order for alpha vs zeta in r1, while middle (r2) must come first.
	nAlpha, err := physR2.NodeRevisionAt(ctx, "/dir/alpha")
	if err != nil {
		t.Fatal(err)
	}
	nZeta, err := physR2.NodeRevisionAt(ctx, "/dir/zeta")
	if err != nil {
		t.Fatal(err)
	}
	wantR1First, wantR1Second := "alpha", "zeta"
	if nZeta.ID.Item < nAlpha.ID.Item {
		wantR1First, wantR1Second = "zeta", "alpha"
	}

	physNames := []string{"zeta", "alpha", "middle"}
	var nilCtx context.Context
	if err = physR2.OptimalDirOrder(nilCtx, "/dir", physNames); err != nil {
		t.Fatal(err)
	}
	if want := []string{"middle", wantR1First, wantR1Second}; !slices.Equal(physNames, want) {
		t.Fatalf("physical OptimalDirOrder = %v, want %v", physNames, want)
	}

	// Tie-break on absent names is deterministic (lexicographical).
	unknowns := []string{"ghost-b", "ghost-a"}
	if err = physR2.OptimalDirOrder(ctx, "/dir", unknowns); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(unknowns, []string{"ghost-a", "ghost-b"}) {
		t.Fatalf("unknown tie-break = %v, want [ghost-a ghost-b]", unknowns)
	}

	// File and missing path validation holds even when len(names) <= 1.
	if err = physR2.OptimalDirOrder(ctx, "/dir/middle", []string{"only"}); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("OptimalDirOrder(file) = %v, want ErrFSNotDirectory", err)
	}
	if err = physR2.OptimalDirOrder(ctx, "/missing", nil); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OptimalDirOrder(missing) = %v, want ErrFSNotFound", err)
	}
	if err = physR2.OptimalDirOrder(ctx, "/../escape", []string{"a", "b"}); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("OptimalDirOrder(escape) = %v, want ErrFSPathSyntax", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err = physR2.OptimalDirOrder(canceledCtx, "/dir", []string{"b", "a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OptimalDirOrder(canceled) = %v, want context.Canceled", err)
	}

	// 3. Logical addressing (format 8): OptimalDirOrder sorts lexicographically
	// (compare_dir_entries_format7) regardless of creation revision, and
	// NodeRevisionAt("/") still defensively clones cached root pointers.
	logDir := filepath.Join(t.TempDir(), "log")
	logFS, err := Create(ctx, logDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, logFS) })

	for rev, p := range []string{"/zeta", "/alpha", "/middle"} {
		tx, bErr := logFS.BeginTxn(ctx, svn.Revnum(rev))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err = tr.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	logR3Iface, err := logFS.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	logR3 := logR3Iface.(*Root)
	logNames := []string{"zeta", "middle", "alpha"}
	if err = logR3.OptimalDirOrder(ctx, "/", logNames); err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "middle", "zeta"}; !slices.Equal(logNames, want) {
		t.Fatalf("logical OptimalDirOrder = %v, want %v", logNames, want)
	}

	rootNR, err := logR3.NodeRevisionAt(ctx, "/")
	if err != nil || rootNR.Text == nil {
		t.Fatalf("NodeRevisionAt(/) = (%+v, %v)", rootNR, err)
	}
	origMD5 := rootNR.Text.MD5
	rootNR.Text.MD5 = "mutated"
	logR3Again, err := logFS.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	freshRootNR, err := logR3Again.(*Root).NodeRevisionAt(ctx, "/")
	if err != nil || freshRootNR.Text.MD5 != origMD5 {
		t.Fatalf("cached root NodeRevision leaked caller mutation: got %q, want %q (err=%v)", freshRootNR.Text.MD5, origMD5, err)
	}
}

// --- paths_changed_cache_conformity_test.go ---

func TestPathsChangedCacheIsolationLegacyResolutionAndNodeHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 repository: cached PathsChanged isolates caller map mutations,
	// coalesces concurrent readers, and powers NodeHistory across copies without
	// allocating intermediate PathChange maps on warm cache hits.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	tx1, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/trunk/app.go"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/trunk/app.go", bytes.NewReader([]byte("v1\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := f8.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/trunk", "/branch"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r2Iface, err := f8.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r2 := r2Iface.(*Root)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, pErr := r2.PathsChanged(ctx)
			if pErr != nil {
				t.Errorf("PathsChanged(r2) = %v", pErr)
				return
			}
			ch, ok := got["/branch"]
			if !ok || ch.CopyFromPath != "/trunk" || ch.CopyFromRev != 1 {
				t.Errorf("unexpected /branch PathChange: %+v (ok=%v)", ch, ok)
				return
			}
			// Mutate caller's returned map to verify cached slice is never aliased.
			delete(got, "/branch")
			got["/injected"] = fsapi.PathChange{Path: "/injected", Kind: fsapi.ChangeAdd}
		})
	}
	wg.Wait()

	after, err := r2.PathsChanged(ctx)
	if err != nil || len(after) != 1 || after["/branch"].CopyFromPath != "/trunk" {
		t.Fatalf("PathsChanged after caller map mutations = (%v, %v)", after, err)
	}
	if f8.changes.entryCount() == 0 {
		t.Fatal("expected Cache.changes to retain r2 changed-paths slice")
	}

	hist, err := r2.NodeHistory(ctx, "/branch/app.go", true)
	if err != nil || len(hist) != 2 || hist[0].Path != "/branch/app.go" || hist[1].Path != "/trunk/app.go" {
		t.Fatalf("NodeHistory(/branch/app.go, crossCopies=true) = (%v, %v)", hist, err)
	}

	// SortDirEntries on a file returns ErrFSNotDirectory including the target path.
	if sErr := r2.SortDirEntries(ctx, "/branch/app.go", []string{"b", "a"}); !errors.Is(sErr, svn.ErrFSNotDirectory) {
		t.Fatalf("SortDirEntries(file) = %v, want ErrFSNotDirectory", sErr)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := r2.PathsChanged(canceledCtx); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("PathsChanged(canceled) = %v, want context.Canceled", cErr)
	}

	// 2. Legacy format 2 repository (where on-disk changes omit node-kind suffixes):
	// cached PathsChanged preserves resolved NodeDir/NodeFile kinds across hits.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	ltx1, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr1, err := ltx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = lr1.MakeFile(ctx, "/dir/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = lr1.ApplyText(ctx, "/dir/f.txt", bytes.NewReader([]byte("legacy\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	ltx2, err := f2.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	lr2, err := ltx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr2.Delete(ctx, "/dir/f.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	f2R1, err := f2.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	f2R2, err := f2.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c1, err1 := f2R1.PathsChanged(ctx)
		if err1 != nil || c1["/dir"].NodeKind != svn.NodeDir || c1["/dir/f.txt"].NodeKind != svn.NodeFile {
			t.Fatalf("legacy r1 PathsChanged = (%v, %v)", c1, err1)
		}
		c2, err2 := f2R2.PathsChanged(ctx)
		if err2 != nil || c2["/dir/f.txt"].NodeKind != svn.NodeFile || c2["/dir/f.txt"].Kind != fsapi.ChangeDelete {
			t.Fatalf("legacy r2 PathsChanged = (%v, %v)", c2, err2)
		}
	}
}

// --- root_capabilities_conformity_test.go ---

func TestRootCopiedFromCompareNodeAndStoredFileInfoConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver and canceled context guards.
	var nilRoot *Root
	if _, _, err := nilRoot.CopiedFrom(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CopiedFrom = %v, want ErrIncorrectParams", err)
	}
	if _, _, _, err := nilRoot.CompareNode(ctx, "/a", nilRoot, "/a", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CompareNode = %v, want ErrIncorrectParams", err)
	}
	if _, _, _, _, err := nilRoot.StoredFileInfo(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.StoredFileInfo = %v, want ErrIncorrectParams", err)
	}

	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	// r1: /empty.txt, /src.txt ("payload\n" + prop), /unrelated.txt ("payload\n" — shares rep storage via rep-cache!).
	tx1, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/empty.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/src.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/src.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ChangeNodeProp(ctx, "/src.txt", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/unrelated.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/unrelated.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r2: copy /src.txt -> /copied.txt (preserves Text+Properties representation keys & uniquifiers),
	// and re-write /src.txt with identical bytes (shares rep-cache Item/Rev but gets a NEW uniquifier!).
	tx2, err := f8.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/src.txt", "/copied.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.ApplyText(ctx, "/src.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r1Iface, err := f8.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Iface, err := f8.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := r1Iface.(*Root), r2Iface.(*Root)

	// 2. CopiedFrom returns (1, "/src.txt") on /copied.txt and (InvalidRevnum, "") on non-copied /src.txt.
	cfRev, cfPath, err := r2.CopiedFrom(ctx, "/copied.txt")
	if err != nil || cfRev != 1 || cfPath != "/src.txt" {
		t.Fatalf("CopiedFrom(/copied.txt) = (%d, %q, %v), want (1, /src.txt, nil)", cfRev, cfPath, err)
	}
	cfRev, cfPath, err = r1.CopiedFrom(ctx, "/src.txt")
	if err != nil || cfRev != svn.InvalidRevnum || cfPath != "" {
		t.Fatalf("CopiedFrom(/src.txt) = (%d, %q, %v), want (-1, '', nil)", cfRev, cfPath, err)
	}
	if _, _, err = r2.CopiedFrom(ctx, "/missing"); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("CopiedFrom(/missing) = %v, want ErrFSNotFound", err)
	}

	// 3. CompareNode distinguishes identical noderev, copied-unchanged rep keys,
	// rep-shared rewrite (distinct Uniquifier -> unchanged=false!), unrelated nodes,
	// checkRepKeys=false, and foreign *FS instances (matched=false).
	rel, unch, matched, err := r1.CompareNode(ctx, "/empty.txt", r2, "/empty.txt", false)
	if err != nil || !matched || !rel || !unch {
		t.Fatalf("CompareNode(identical noderev) = (%v, %v, %v, %v)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/copied.txt", true)
	if err != nil || !matched || !rel || !unch {
		t.Fatalf("CompareNode(copied unchanged) = (%v, %v, %v, %v), want (true, true, true, nil)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/copied.txt", false)
	if err != nil || !matched || !rel || unch {
		t.Fatalf("CompareNode(copied checkRepKeys=false) = (%v, %v, %v, %v), want (true, false, true, nil)", rel, unch, matched, err)
	}
	// Re-applying identical bytes to /src.txt in r2 allocates a distinct Uniquifier -> unchanged must be false!
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/src.txt", true)
	if err != nil || !matched || !rel || unch {
		t.Fatalf("CompareNode(rep-shared rewrite with new uniquifier) = (%v, %v, %v, %v), want (true, false, true, nil)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r1, "/unrelated.txt", true)
	if err != nil || !matched || rel || unch {
		t.Fatalf("CompareNode(unrelated) = (%v, %v, %v, %v), want (false, false, true, nil)", rel, unch, matched, err)
	}

	otherFS, err := Create(ctx, filepath.Join(t.TempDir(), "other"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, otherFS) })
	otherR0, err := otherFS.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, matched, err = r1.CompareNode(ctx, "/", otherR0, "/", true)
	if err != nil || matched {
		t.Fatalf("CompareNode(different *FS) = (matched=%v, err=%v), want (false, nil)", matched, err)
	}

	// 4. StoredFileInfo handles empty files, format-8 stored MD5+SHA1+size, directory rejection,
	// and format-2 files (MD5 only, no SHA1 -> complete=false).
	md5Sum, sha1Sum, size, complete, err := r1.StoredFileInfo(ctx, "/empty.txt")
	if err != nil || !complete || size != 0 || md5Sum == nil || sha1Sum == nil || !bytes.Equal(md5Sum.Digest, svn.EmptyMD5.Digest) || !bytes.Equal(sha1Sum.Digest, svn.EmptySHA1.Digest) {
		t.Fatalf("StoredFileInfo(/empty.txt) = (%v, %v, %d, %v, %v)", md5Sum, sha1Sum, size, complete, err)
	}
	// Mutating returned empty-file digest slices must never alias svn.EmptyMD5 / svn.EmptySHA1.
	md5Sum.Digest[0] ^= 0xff
	sha1Sum.Digest[0] ^= 0xff
	md5Again, sha1Again, _, _, err := r1.StoredFileInfo(ctx, "/empty.txt")
	if err != nil || md5Again.Digest[0] == md5Sum.Digest[0] || sha1Again.Digest[0] == sha1Sum.Digest[0] {
		t.Fatalf("StoredFileInfo(/empty.txt) aliased global empty digest backing array: (%v, %v, %v)", md5Again, sha1Again, err)
	}
	md5Sum, sha1Sum, size, complete, err = r1.StoredFileInfo(ctx, "/src.txt")
	if err != nil || !complete || size != 8 || md5Sum == nil || sha1Sum == nil {
		t.Fatalf("StoredFileInfo(/src.txt) = (%v, %v, %d, %v, %v)", md5Sum, sha1Sum, size, complete, err)
	}
	if _, _, _, _, err = r1.StoredFileInfo(ctx, "/"); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("StoredFileInfo(/) = %v, want ErrFSNotFile", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, _, err = r1.StoredFileInfo(canceledCtx, "/src.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StoredFileInfo(canceled) = %v, want context.Canceled", err)
	}

	f2, err := Create(ctx, filepath.Join(t.TempDir(), "f2"), CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })
	ltx, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr, err := ltx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeFile(ctx, "/legacy.txt"); err != nil {
		t.Fatal(err)
	}
	if err = lr.ApplyText(ctx, "/legacy.txt", bytes.NewReader([]byte("v1\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	f2R1, err := f2.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, _, size, complete, err = f2R1.(*Root).StoredFileInfo(ctx, "/legacy.txt")
	if err != nil || complete || size != -1 {
		t.Fatalf("format-2 StoredFileInfo = (size=%d, complete=%v, err=%v), want (-1, false, nil)", size, complete, err)
	}
}

// --- tree_history_conformity_test.go ---

func TestClosestCopyAndNodeHistorySemantics(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// r1: /trunk/a/b/file.txt and /trunk/a/b/replace.txt
	txn1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/trunk", "/trunk/a", "/trunk/a/b"} {
		if mkErr := r1.MakeDir(ctx, d); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	for _, f := range []string{"/trunk/a/b/file.txt", "/trunk/a/b/replace.txt"} {
		if mkErr := r1.MakeFile(ctx, f); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := r1.ApplyText(ctx, f, bytes.NewReader([]byte("r1\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r2: copy /trunk -> /b1 AND add brand-new /b1/a/b/added_in_copy.txt in same commit.
	txn2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.Copy(ctx, 1, "/trunk", "/b1"); err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/b1/a/b/added_in_copy.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/b1/a/b/added_in_copy.txt", bytes.NewReader([]byte("new\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r3: copy /b1 -> /b2 (nested branch), edit /b2/a/b/file.txt, and replace /b2/a/b/replace.txt without copyfrom.
	txn3, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r3, err := txn3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3.Copy(ctx, 2, "/b1", "/b2"); err != nil {
		t.Fatal(err)
	}
	if err = r3.ApplyText(ctx, "/b2/a/b/file.txt", bytes.NewReader([]byte("r3\n"))); err != nil {
		t.Fatal(err)
	}
	if err = r3.Delete(ctx, "/b2/a/b/replace.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r3.MakeFile(ctx, "/b2/a/b/replace.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r3.ApplyText(ctx, "/b2/a/b/replace.txt", bytes.NewReader([]byte("fresh\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = txn3.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	rev2, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Child created fresh inside the copy commit was NOT copied (tree.c:was_copied).
	if p, cRev, cErr := rev2.ClosestCopy(ctx, "/b1/a/b/added_in_copy.txt"); cErr != nil || cRev.IsValid() || p != "" {
		t.Fatalf("ClosestCopy(added_in_copy) = (%q, %d, %v), want ('', -1, nil)", p, cRev, cErr)
	}

	rev3, err := fsys.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if p, cRev, cErr := rev3.ClosestCopy(ctx, "/"); cErr != nil || cRev.IsValid() || p != "" {
		t.Fatalf("ClosestCopy(/) = (%q, %d, %v), want ('', -1, nil)", p, cRev, cErr)
	}
	if p, cRev, cErr := rev3.ClosestCopy(ctx, "/b2/a/b/file.txt"); cErr != nil || cRev != 3 || p != "/b2" {
		t.Fatalf("ClosestCopy(nested branch file) = (%q, %d, %v), want ('/b2', 3, nil)", p, cRev, cErr)
	}
	// Fresh replacement in r3 broke lineage from /b1 -> wasCopied is false.
	if p, cRev, cErr := rev3.ClosestCopy(ctx, "/b2/a/b/replace.txt"); cErr != nil || cRev.IsValid() || p != "" {
		t.Fatalf("ClosestCopy(replaced without copyfrom) = (%q, %d, %v), want ('', -1, nil)", p, cRev, cErr)
	}

	histCross, err := rev3.NodeHistory(ctx, "/b2/a/b/file.txt", true)
	if err != nil {
		t.Fatalf("NodeHistory(cross=true) = %v", err)
	}
	wantCross := []fsapi.HistoryEntry{
		{Path: "/b2/a/b/file.txt", Revision: 3},
		{Path: "/b1/a/b/file.txt", Revision: 2},
		{Path: "/trunk/a/b/file.txt", Revision: 1},
	}
	if len(histCross) != len(wantCross) {
		t.Fatalf("NodeHistory(cross=true) = %+v, want %+v", histCross, wantCross)
	}
	for i := range wantCross {
		if histCross[i] != wantCross[i] {
			t.Fatalf("histCross[%d] = %+v, want %+v", i, histCross[i], wantCross[i])
		}
	}

	histStop, err := rev3.NodeHistory(ctx, "/b2/a/b/file.txt", false)
	if err != nil || len(histStop) != 1 || histStop[0] != wantCross[0] {
		t.Fatalf("NodeHistory(cross=false) = (%+v, %v), want [%+v]", histStop, err, wantCross[0])
	}
}

func TestClosestCopySameCommitNestedCopies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// r1: create /trunk (no /trunk/sub) and /other/file.txt
	txn1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/trunk", "/other"} {
		if mkErr := r1.MakeDir(ctx, d); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	if err = r1.MakeFile(ctx, "/trunk/readme.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/trunk/readme.txt", bytes.NewReader([]byte("trunk\n"))); err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/other/file.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/other/file.txt", bytes.NewReader([]byte("other\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r2: single commit copies /trunk -> /branch AND /other -> /branch/sub.
	// Both copyroots have CopyRootRev == 2; the deeper /branch/sub must win.
	txn2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.Copy(ctx, 1, "/trunk", "/branch"); err != nil {
		t.Fatal(err)
	}
	if err = r2.Copy(ctx, 1, "/other", "/branch/sub"); err != nil {
		t.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r3: later outer copy /branch -> /branch2 must still win over older r2 inner copy.
	txn3, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r3, err := txn3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3.Copy(ctx, 2, "/branch", "/branch2"); err != nil {
		t.Fatal(err)
	}
	if _, err = txn3.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	rev2, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if p, cRev, cErr := rev2.ClosestCopy(ctx, "/branch/sub/file.txt"); cErr != nil || cRev != 2 || p != "/branch/sub" {
		t.Fatalf("ClosestCopy(same-commit nested copy) = (%q, %d, %v), want ('/branch/sub', 2, nil)", p, cRev, cErr)
	}
	if p, cRev, cErr := rev2.ClosestCopy(ctx, "/branch/readme.txt"); cErr != nil || cRev != 2 || p != "/branch" {
		t.Fatalf("ClosestCopy(outer copy child) = (%q, %d, %v), want ('/branch', 2, nil)", p, cRev, cErr)
	}
	hist, err := rev2.NodeHistory(ctx, "/branch/sub/file.txt", true)
	if err != nil {
		t.Fatalf("NodeHistory(same-commit nested copy) = %v", err)
	}
	wantHist := []fsapi.HistoryEntry{
		{Path: "/branch/sub/file.txt", Revision: 2},
		{Path: "/other/file.txt", Revision: 1},
	}
	if len(hist) != len(wantHist) || hist[0] != wantHist[0] || hist[1] != wantHist[1] {
		t.Fatalf("NodeHistory(same-commit nested copy) = %+v, want %+v", hist, wantHist)
	}

	rev3, err := fsys.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if p, cRev, cErr := rev3.ClosestCopy(ctx, "/branch2/sub/file.txt"); cErr != nil || cRev != 3 || p != "/branch2" {
		t.Fatalf("ClosestCopy(newer outer copy) = (%q, %d, %v), want ('/branch2', 3, nil)", p, cRev, cErr)
	}
}

func TestFileChecksumWildcardAllZeroStoredDigests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	payload := []byte("wildcard-stored-zero-digest-payload\n")
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	md5Hex := hex.EncodeToString(wantMD5[:])
	sha1Hex := hex.EncodeToString(wantSHA1[:])
	const (
		zeroMD5  = "00000000000000000000000000000000"
		zeroSHA1 = "0000000000000000000000000000000000000000"
	)

	makePatchedRepo := func(t *testing.T, patch func([]byte) []byte) *FS {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "repo")
		fsys, err := Create(ctx, dir, CreateOptions{Format: 6, ShardSize: 4})
		if err != nil {
			t.Fatal(err)
		}
		txn, err := fsys.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := txn.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
			t.Fatal(err)
		}
		if err = tr.ApplyText(ctx, "/f.txt", bytes.NewReader(payload)); err != nil {
			t.Fatal(err)
		}
		if _, err = txn.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
		testutil.Close(t, fsys)

		repoRoot, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := repoRoot.ReadFile("db/revs/0/1")
		if err != nil {
			testutil.Close(t, repoRoot)
			t.Fatal(err)
		}
		if err = repoRoot.Chmod("db/revs/0/1", 0o600); err != nil {
			testutil.Close(t, repoRoot)
			t.Fatal(err)
		}
		if err = repoRoot.WriteFile("db/revs/0/1", patch(raw), 0o600); err != nil {
			testutil.Close(t, repoRoot)
			t.Fatal(err)
		}
		testutil.Close(t, repoRoot)
		reopened, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { testutil.Close(t, reopened) })
		return reopened
	}

	// Both MD5 and SHA1 stored as all-zero wildcards: FileChecksum must stream and
	// return real digests without failing with ErrChecksumMismatch.
	bothZero := makePatchedRepo(t, func(raw []byte) []byte {
		out := bytes.ReplaceAll(raw, []byte(md5Hex), []byte(zeroMD5))
		return bytes.ReplaceAll(out, []byte(sha1Hex), []byte(zeroSHA1))
	})
	rootBoth, err := bothZero.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	gotMD5, err := rootBoth.FileChecksum(ctx, "/f.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("FileChecksum(both-zero, MD5) = (%v, %v), want %s", gotMD5, err, md5Hex)
	}
	gotSHA1, err := rootBoth.FileChecksum(ctx, "/f.txt", svn.ChecksumSHA1)
	if err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("FileChecksum(both-zero, SHA1) = (%v, %v), want %s", gotSHA1, err, sha1Hex)
	}

	// Wildcard MD5 paired with a mismatched non-zero SHA1 must still verify the
	// known SHA1 and fail with ErrChecksumMismatch.
	badSHA1 := "1" + zeroSHA1[1:]
	md5ZeroBadSHA1 := makePatchedRepo(t, func(raw []byte) []byte {
		out := bytes.ReplaceAll(raw, []byte(md5Hex), []byte(zeroMD5))
		return bytes.ReplaceAll(out, []byte(sha1Hex), []byte(badSHA1))
	})
	rootBad, err := md5ZeroBadSHA1.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rootBad.FileChecksum(ctx, "/f.txt", svn.ChecksumMD5); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("FileChecksum(wildcard MD5 + corrupt SHA1) = %v, want ErrChecksumMismatch", err)
	}
}

func TestHistorySinceCopyHugeCountBoundsAndNilRootGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("wildcard-md5-content")
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	rawRoot, err := fsys.revisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt MaxInt64, MinInt64, or huge Count must not overflow int64+1 or panic/OOM.
	for _, hugeCount := range []int64{math.MaxInt64, math.MaxInt64 - 1, 1 << 50, -5, math.MinInt64} {
		synthetic := NodeRevision{
			ID:          ID{Node: "0", Copy: "0", Revision: 1, Item: 2},
			Kind:        svn.NodeDir,
			Count:       hugeCount,
			CreatedPath: "/",
		}
		entries, histErr := rawRoot.historySinceCopy(ctx, synthetic, svn.InvalidRevnum, make(map[ID]struct{}))
		if histErr != nil || len(entries) != 1 {
			t.Fatalf("historySinceCopy(count=%d) = (%d, %v), want (1, nil)", hugeCount, len(entries), histErr)
		}
	}

	// Cached root NodeRevision isolation: mutating NodeRevisionAt("/") must not
	// poison either the same *Root snapshot or subsequent RevisionRoot calls.
	nr, err := rawRoot.NodeRevisionAt(ctx, "/")
	if err != nil || nr.Text == nil {
		t.Fatalf("NodeRevisionAt(/) = (%+v, %v)", nr, err)
	}
	origMD5 := nr.Text.MD5
	nr.Text.MD5 = "mutated"
	sameRootAgain, err := rawRoot.NodeRevisionAt(ctx, "/")
	if err != nil || sameRootAgain.Text == nil || sameRootAgain.Text.MD5 != origMD5 {
		t.Fatalf("same-snapshot NodeRevisionAt(/) was aliased: got=%+v, want MD5=%q, err=%v", sameRootAgain, origMD5, err)
	}
	freshRoot, err := fsys.revisionRoot(ctx, 1)
	if err != nil || freshRoot.root.Text == nil || freshRoot.root.Text.MD5 != origMD5 {
		t.Fatalf("cached root NodeRevision was mutated: %+v, err=%v", freshRoot, err)
	}

	// FileChecksum and isAllZeroDigest verification across MD5, SHA1, and FNV1a32.
	for _, zeroHex := range []string{
		"00000000000000000000000000000000",
		"0000000000000000000000000000000000000000",
	} {
		if !isAllZeroDigest(zeroHex) {
			t.Fatalf("expected isAllZeroDigest(%q) = true", zeroHex)
		}
	}
	for _, nonZero := range []string{"", "00000000000000000000000000000001", "d41d8cd98f00b204e9800998ecf8427e"} {
		if isAllZeroDigest(nonZero) {
			t.Fatalf("expected isAllZeroDigest(%q) = false", nonZero)
		}
	}
	wantMD5 := md5.Sum(payload)
	gotMD5, err := rawRoot.FileChecksum(ctx, "/f.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("FileChecksum(MD5) = (%v, %v), want %x", gotMD5, err, wantMD5)
	}
	wantSHA1 := sha1.Sum(payload)
	gotSHA1, err := rawRoot.FileChecksum(ctx, "/f.txt", svn.ChecksumSHA1)
	if err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("FileChecksum(SHA1) = (%v, %v), want %x", gotSHA1, err, wantSHA1)
	}

	// Nil *Root receiver guards across all exported methods.
	var nilRoot *Root
	if nilRoot.Revision() != svn.InvalidRevnum {
		t.Fatalf("nilRoot.Revision() = %d", nilRoot.Revision())
	}
	if _, err = nilRoot.CheckPath(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CheckPath = %v", err)
	}
	if _, err = nilRoot.NodeProps(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeProps = %v", err)
	}
	if _, err = nilRoot.DirEntries(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.DirEntries = %v", err)
	}
	if err = nilRoot.SortDirEntries(ctx, "/", []string{"a"}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.SortDirEntries = %v", err)
	}
	if _, err = nilRoot.FileLength(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.FileLength = %v", err)
	}
	if _, err = nilRoot.NodeCreatedRevision(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeCreatedRevision = %v", err)
	}
	if _, err = nilRoot.NodeID(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeID = %v", err)
	}
	if _, err = nilRoot.NodeCreatedPath(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeCreatedPath = %v", err)
	}
	if _, err = nilRoot.NodeOrigin(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeOrigin = %v", err)
	}
	if _, _, err = nilRoot.ClosestCopy(ctx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.ClosestCopy = %v", err)
	}
	if _, err = nilRoot.NodeHistory(ctx, "/", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.NodeHistory = %v", err)
	}
	if _, err = nilRoot.Mergeinfo(ctx, "/", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.Mergeinfo = %v", err)
	}
}

// --- tree_mergeinfo_pool_conformity_test.go ---

func TestOpenTxnDeltaTargetFileCollisionRetryAndFallback(t *testing.T) {
	dir := t.TempDir()
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dirRoot.Close() })

	// 1. Single occupied delta-<seq> slot retries cleanly without touching stale file.
	firstRel := "delta-" + strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase)
	if err = dirRoot.WriteFile(firstRel, []byte("stale-delta"), 0o600); err != nil {
		t.Fatal(err)
	}
	f1, p1, err := openTxnStageTempFile(dir, "delta-")
	if err != nil {
		t.Fatal(err)
	}
	_ = f1.Close()
	_ = os.Remove(p1)
	if got, rErr := dirRoot.ReadFile(firstRel); rErr != nil || string(got) != "stale-delta" {
		t.Fatalf("single stale delta file = (%q, %v), want preserved \"stale-delta\"", got, rErr)
	}

	// 2. Exhausting maxTxnTempRetries falls back to randomUUID() without touching stale files.
	nextSeq := txnHashTmpSeq.Load() + 1
	staleRels := make([]string, 0, maxTxnTempRetries)
	for i := range maxTxnTempRetries {
		rel := "delta-" + strconv.FormatUint(nextSeq+uint64(i), txnSequenceBase)
		if err = dirRoot.WriteFile(rel, []byte("stale-batch"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleRels = append(staleRels, rel)
	}
	f2, p2, err := openTxnStageTempFile(dir, "delta-")
	if err != nil {
		t.Fatal(err)
	}
	_ = f2.Close()
	_ = os.Remove(p2)
	for _, rel := range staleRels {
		if got, rErr := dirRoot.ReadFile(rel); rErr != nil || string(got) != "stale-batch" {
			t.Fatalf("stale delta %s = (%q, %v), want preserved \"stale-batch\"", rel, got, rErr)
		}
	}
}

func TestMergeinfoDAGPruningLinearUpgradeFallbackAndTxnFileLengthConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Sharded format 8 Mergeinfo & MergeinfoFiltered prune zero-mergeinfo
	// subtrees while discovering descendants under unreadable ancestors and
	// skipping unreadable nodes with malformed svn:mergeinfo.
	repoDir := filepath.Join(t.TempDir(), "sharded")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	concreteTxRoot := txRoot.(*TxnRoot)
	var nilTxRoot *TxnRoot
	if _, lErr := nilTxRoot.FileLength(ctx, "/x"); !errors.Is(lErr, svn.ErrIncorrectParams) {
		t.Fatalf("nil TxnRoot.FileLength = %v, want ErrIncorrectParams", lErr)
	}

	for _, d := range []string{"/trunk", "/branches", "/branches/secret", "/branches/secret/open"} {
		if err = txRoot.MakeDir(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, lErr := concreteTxRoot.FileLength(ctx, "/trunk"); !errors.Is(lErr, svn.ErrFSNotFile) {
		t.Fatalf("TxnRoot.FileLength(dir) = %v, want ErrFSNotFile", lErr)
	}
	if err = txRoot.MakeFile(ctx, "/trunk/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if n, lErr := concreteTxRoot.FileLength(ctx, "/trunk/hello.txt"); lErr != nil || n != 0 {
		t.Fatalf("TxnRoot.FileLength(empty new file) = (%d, %v), want (0, nil)", n, lErr)
	}
	if err = txRoot.ApplyText(ctx, "/trunk/hello.txt", bytes.NewReader([]byte("hello world\n"))); err != nil {
		t.Fatal(err)
	}
	if n, lErr := concreteTxRoot.FileLength(ctx, "/trunk/hello.txt"); lErr != nil || n != 12 {
		t.Fatalf("TxnRoot.FileLength(written file) = (%d, %v), want (12, nil)", n, lErr)
	}

	// Put malformed mergeinfo on unreadable /branches/secret and valid mergeinfo
	// on readable /branches/secret/open so MergeinfoFiltered verifies both
	// unreadable-node omission and descendant discovery beneath unreadable dirs.
	if err = txRoot.ChangeNodeProp(ctx, "/branches/secret", svnprops.Mergeinfo, []byte("not-valid-mergeinfo")); err != nil {
		t.Fatal(err)
	}
	if err = txRoot.ChangeNodeProp(ctx, "/branches/secret/open", svnprops.Mergeinfo, []byte("/trunk:1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	emptyMinfo, err := r1.Mergeinfo(ctx, "/trunk", true)
	if err != nil || len(emptyMinfo) != 0 {
		t.Fatalf("Mergeinfo(/trunk) = (%v, %v), want empty", emptyMinfo, err)
	}
	filtered, err := r1.(*Root).MergeinfoFiltered(ctx, "/", true, func(_ context.Context, rel string) (bool, error) {
		return rel != "branches/secret", nil
	})
	if err != nil || len(filtered) != 1 || len(filtered["branches/secret/open"]) != 1 {
		t.Fatalf("MergeinfoFiltered(/) = (%v, %v), want only branches/secret/open", filtered, err)
	}

	// Unmodified base file in r2 transaction reports base FileLength cleanly.
	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx2.Abort(ctx) })
	txRoot2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, lErr := txRoot2.(*TxnRoot).FileLength(ctx, "/trunk/hello.txt"); lErr != nil || n != 12 {
		t.Fatalf("TxnRoot.FileLength(inherited base file) = (%d, %v), want (12, nil)", n, lErr)
	}

	// 2. Pre-1.5 format 2 repository upgraded in-place to format 8 (LayoutLinear)
	// lacks minfo-cnt/minfo-here on pre-upgrade noderevs; Mergeinfo must fall back
	// to scanning and still return the pre-upgrade svn:mergeinfo.
	linDir := filepath.Join(t.TempDir(), "linear-upgraded")
	linFS, err := Create(ctx, linDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	ltx, err := linFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lroot, err := ltx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lroot.MakeDir(ctx, "/branch"); err != nil {
		t.Fatal(err)
	}
	if err = lroot.ChangeNodeProp(ctx, "/branch", svnprops.Mergeinfo, []byte("/trunk:1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, linFS)

	// Simulate svnadmin upgrade from format 2 -> format 8 (preserves layout linear + addressing physical).
	linRoot, err := os.OpenRoot(linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linRoot.Close() })
	if err = linRoot.Chmod("db/format", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = linRoot.WriteFile("db/format", []byte("8\nlayout linear\naddressing physical\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upgradedFS, err := Open(ctx, linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, upgradedFS) })
	upR1, err := upgradedFS.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	upMinfo, err := upR1.Mergeinfo(ctx, "/", true)
	if err != nil || len(upMinfo["branch"]) != 1 {
		t.Fatalf("upgraded linear Mergeinfo(/) = (%v, %v), want branch mergeinfo", upMinfo, err)
	}

	// 3. Depth and inconsistent minfo-cnt/minfo-here guards reject corrupt DAGs with ErrFSCorrupt.
	if dErr := r1.(*Root).collectMergeinfoDAG(ctx, "/", NodeRevision{MergeinfoCount: 1}, true, true, false, nil, make(map[string]mergeinfo.Mergeinfo), maxTxnTreeDepth+1); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("collectMergeinfoDAG(maxTxnTreeDepth+1) = %v, want ErrFSCorrupt", dErr)
	}
	if cErr := r1.(*Root).collectMergeinfoDAG(ctx, "/", NodeRevision{Kind: svn.NodeDir, MergeinfoHere: true, MergeinfoCount: 0}, true, true, false, nil, make(map[string]mergeinfo.Mergeinfo), 0); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("collectMergeinfoDAG(MergeinfoHere with count 0) = %v, want ErrFSCorrupt", cErr)
	}
	if cErr := r1.(*Root).collectMergeinfoDAG(ctx, "/f", NodeRevision{Kind: svn.NodeFile, MergeinfoHere: false, MergeinfoCount: 1}, true, true, false, nil, make(map[string]mergeinfo.Mergeinfo), 0); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("collectMergeinfoDAG(file without MergeinfoHere but count 1) = %v, want ErrFSCorrupt", cErr)
	}
	if cErr := r1.(*Root).collectMergeinfoDAG(ctx, "/f", NodeRevision{Kind: svn.NodeFile, MergeinfoHere: true, MergeinfoCount: 2}, true, true, false, nil, make(map[string]mergeinfo.Mergeinfo), 0); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("collectMergeinfoDAG(file with MergeinfoHere and count 2) = %v, want ErrFSCorrupt", cErr)
	}
	// Recursive child validation catches child with MergeinfoHere && MergeinfoCount == 0
	// AND catches parent remaining != 0 when children sum to less than parent's count.
	if _, sErr := checkChildMergeinfoStep(NodeRevision{Kind: svn.NodeDir, MergeinfoHere: true, MergeinfoCount: 0}, true, 1); !errors.Is(sErr, svn.ErrFSCorrupt) {
		t.Fatalf("checkChildMergeinfoStep(child MergeinfoHere with count 0) = %v, want ErrFSCorrupt", sErr)
	}
	if _, sErr := checkChildMergeinfoStep(NodeRevision{Kind: svn.NodeFile, MergeinfoHere: true, MergeinfoCount: 2}, true, 2); !errors.Is(sErr, svn.ErrFSCorrupt) {
		t.Fatalf("checkChildMergeinfoStep(file MergeinfoHere with count 2) = %v, want ErrFSCorrupt", sErr)
	}
	// Parent claiming remaining=5 on empty /trunk directory returns ErrFSCorrupt.
	trunkNode, err := r1.(*Root).nodeAt(ctx, "/trunk")
	if err != nil {
		t.Fatal(err)
	}
	if cErr := r1.(*Root).collectChildrenMergeinfo(ctx, "/trunk", trunkNode, true, false, 5, nil, make(map[string]mergeinfo.Mergeinfo), 0); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("collectChildrenMergeinfo(inflated parent count) = %v, want ErrFSCorrupt", cErr)
	}

	// 4. directoryValues rejects empty, ".", "..", slash-containing, and NUL-containing
	// child names on disk with ErrFSCorrupt before any ID traversal.
	for _, badName := range []string{"", ".", "..", "a/b", "../sibling", "bad\x00name"} {
		if _, dErr := directoryValues(svn.Props{badName: []byte("file 0-1.0.r1/3")}, ""); !errors.Is(dErr, svn.ErrFSCorrupt) {
			t.Fatalf("directoryValues(%q) = %v, want ErrFSCorrupt", badName, dErr)
		}
	}
}

// --- tree_root_conformity_test.go ---

type shortAcceptWriter struct {
	limit int
}

func (w *shortAcceptWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return min(w.limit, len(p)-1), nil
}

func TestRootFileContentsShortWriteOnCachedAndUncachedPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	const smallBody = "cached fulltext payload\n"
	largeBody := bytes.Repeat([]byte("L"), maxCachedFulltextBytes+1024)

	for _, f := range []struct {
		path string
		body []byte
	}{
		{path: "/small.txt", body: []byte(smallBody)},
		{path: "/large.txt", body: largeBody},
	} {
		if err = txRoot.MakeFile(ctx, f.path); err != nil {
			t.Fatalf("MakeFile(%s): %v", f.path, err)
		}
		if err = txRoot.ApplyText(ctx, f.path, bytes.NewReader(f.body)); err != nil {
			t.Fatalf("ApplyText(%s): %v", f.path, err)
		}
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	root, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}

	// First call populates Cache.texts and checks short write; second call hits Cache.texts directly.
	for i := range 2 {
		if err = root.FileContents(ctx, "/small.txt", &shortAcceptWriter{limit: 4}); !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("small FileContents attempt %d = %v, want io.ErrShortWrite", i, err)
		}
	}
	if err = root.FileContents(ctx, "/large.txt", &shortAcceptWriter{limit: 16}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("large FileContents = %v, want io.ErrShortWrite", err)
	}
}

func TestRootFileChecksumConcurrentPooledDigests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Format 2 omits SHA-1 from on-disk representations, exercising the streaming
	// pooled SHA-1 and FNV-1a paths in (*Root).FileChecksum.
	repoDir := filepath.Join(t.TempDir(), "f2")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format=2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	payload := []byte("format-2 checksum payload for pooled hasher verification\n")
	if err = txRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/f.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	root, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}

	wantMD5 := svn.Sum(svn.ChecksumMD5, payload)
	wantSHA1 := svn.Sum(svn.ChecksumSHA1, payload)
	wantFNV := svn.Sum(svn.ChecksumFNV1a32, payload)

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for range 4 {
		wg.Go(func() {
			for _, tc := range []struct {
				kind svn.ChecksumKind
				want svn.Checksum
			}{
				{kind: svn.ChecksumMD5, want: wantMD5},
				{kind: svn.ChecksumSHA1, want: wantSHA1},
				{kind: svn.ChecksumFNV1a32, want: wantFNV},
			} {
				got, cErr := root.FileChecksum(ctx, "/f.txt", tc.kind)
				if cErr != nil {
					errCh <- cErr
					return
				}
				if got == nil || !bytes.Equal(got.Digest, tc.want.Digest) {
					errCh <- errors.New("checksum mismatch for " + tc.kind.String())
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent FileChecksum: %v", cErr)
	}
}

func TestDirectoryValuesCorruptIDAndSortDirEntriesFastPath(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Malformed committed directory entry ID must report ErrFSCorrupt (not ErrFSGeneral).
	corruptHash := []byte("K 5\nhello\nV 11\nfile bad-id\nEND\n")
	if _, err := parseDirectoryEntries(corruptHash); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("parseDirectoryEntries(corrupt ID) = %v, want ErrFSCorrupt", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeDir(ctx, "/sub"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/sub/a.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	rIface, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}
	r := rIface.(*Root)

	if err = r.SortDirEntries(ctx, "/sub", nil); err != nil {
		t.Fatalf("SortDirEntries(nil): %v", err)
	}
	single := []string{"a.txt"}
	if err = r.SortDirEntries(ctx, "/sub", single); err != nil || single[0] != "a.txt" {
		t.Fatalf("SortDirEntries(single) = (%v, %v)", single, err)
	}
	if err = r.SortDirEntries(ctx, "/sub/a.txt", []string{"x"}); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("SortDirEntries(file) = %v, want ErrFSNotDirectory", err)
	}
	if err = r.SortDirEntries(ctx, "/missing", nil); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("SortDirEntries(missing) = %v, want ErrFSNotFound", err)
	}
}

func TestNodeOriginsConfinementAndRevisionRootCreatedPathValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Symlinked db/node-origins/<shard> escaping <repo>/db must be rejected.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format=2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	tx, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/origin.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/origin.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	if writeErr := outsideRoot.WriteFile("stolen-origins", []byte("END\n"), 0o600); writeErr != nil {
		_ = outsideRoot.Close()
		t.Fatalf("WriteFile(stolen-origins): %v", writeErr)
	}
	_ = outsideRoot.Close()

	shard0 := filepath.Join(f2Dir, "db", "node-origins", "0")
	_ = os.Remove(shard0)
	verifyNodeOriginsSymlinkConfinement(ctx, t, f2, f2Dir, outsideDir, shard0, rev)

	// 2. Revision root whose CreatedPath != "/" must fail RevisionRoot with ErrFSCorrupt.
	badRootRepo := filepath.Join(t.TempDir(), "badroot")
	badFS, err := Create(ctx, badRootRepo, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(badroot): %v", err)
	}
	testutil.Close(t, badFS)

	dbRoot, err := os.OpenRoot(filepath.Join(badRootRepo, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(badroot/db): %v", err)
	}
	r0Bytes, err := dbRoot.ReadFile(filepath.Join("revs", "0"))
	if err != nil {
		_ = dbRoot.Close()
		t.Fatalf("ReadFile(revs/0): %v", err)
	}
	// Replace "cpath: /\n" with "cpath: /x\n" and recompute the physical trailer changesOffset.
	corrupted := bytes.Replace(r0Bytes, []byte("cpath: /\n"), []byte("cpath: /x\n"), 1)
	if nlIdx := bytes.Index(corrupted, []byte("\n\n\n")); nlIdx > 0 {
		changesOff := nlIdx + 2
		rootOffIdx := bytes.Index(corrupted, []byte("id: 0.0.r0/"))
		corrupted = corrupted[:changesOff+1]
		corrupted = append(corrupted, strconv.Itoa(rootOffIdx)...)
		corrupted = append(corrupted, ' ')
		corrupted = append(corrupted, strconv.Itoa(changesOff)...)
		corrupted = append(corrupted, '\n')
	}
	if err = os.Chmod(filepath.Join(badRootRepo, "db", "revs", "0"), 0o600); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("Chmod(revs/0): %v", err)
	}
	if err = dbRoot.WriteFile(filepath.Join("revs", "0"), corrupted, 0o600); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("WriteFile(revs/0): %v", err)
	}
	_ = dbRoot.Close()

	reopened, err := Open(ctx, badRootRepo)
	if err != nil {
		t.Fatalf("Open(badroot): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	if _, err = reopened.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(cpath=/x) = %v, want ErrFSCorrupt", err)
	}

	// 3. Updating an existing 0o600 node-origins shard preserves 0o600 even when db/current is 0o644.
	if runtime.GOOS == "windows" {
		return
	}
	permDir := filepath.Join(t.TempDir(), "perm-db")
	if err = os.MkdirAll(filepath.Join(permDir, "node-origins"), 0o750); err != nil {
		t.Fatalf("MkdirAll(perm-db): %v", err)
	}
	permRoot, pErr := os.OpenRoot(permDir)
	if pErr != nil {
		t.Fatalf("OpenRoot(permDir): %v", pErr)
	}
	if err = permRoot.WriteFile("current", []byte("1\n"), 0o644); err != nil {
		_ = permRoot.Close()
		t.Fatalf("WriteFile(current): %v", err)
	}
	if err = permRoot.WriteFile(filepath.Join("node-origins", "0"), []byte("END\n"), 0o600); err != nil {
		_ = permRoot.Close()
		t.Fatalf("WriteFile(node-origins/0): %v", err)
	}
	_ = permRoot.Close()
	shardFile := filepath.Join(permDir, "node-origins", "0")
	if err = os.Chmod(shardFile, 0o600); err != nil {
		t.Fatalf("Chmod(0600): %v", err)
	}
	if err = persistNodeOriginToFile(shardFile, "1", "1.0.r1/10"); err != nil {
		t.Fatalf("persistNodeOriginToFile(0600 shard): %v", err)
	}
	st, err := os.Stat(shardFile)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("updated shard mode = %o (err=%v), want 0600", st.Mode().Perm(), err)
	}
}

func verifyNodeOriginsSymlinkConfinement(
	ctx context.Context,
	t *testing.T,
	f2 *FS,
	f2Dir, outsideDir, shard0 string,
	rev svn.Revnum,
) {
	t.Helper()
	if symErr := os.Symlink(filepath.Join(outsideDir, "stolen-origins"), shard0); symErr != nil {
		return
	}
	r1, err := f2.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}
	if _, originErr := r1.NodeOrigin(ctx, "/origin.txt"); originErr == nil {
		t.Fatal("NodeOrigin succeeded with symlinked db/node-origins/0 escaping <repo>/db")
	}
	_ = os.Remove(shard0)

	originsDir := filepath.Join(f2Dir, "db", "node-origins")
	if err = os.RemoveAll(originsDir); err != nil {
		t.Fatalf("RemoveAll(node-origins): %v", err)
	}
	if err = os.Symlink(outsideDir, originsDir); err != nil {
		t.Fatalf("Symlink(node-origins -> outsideDir): %v", err)
	}
	if persistErr := persistNodeOriginToFile(filepath.Join(originsDir, "0"), "1", "1.0.r1/10"); persistErr == nil {
		t.Fatal("persistNodeOriginToFile succeeded with symlinked db/node-origins escaping <repo>/db")
	}
	if _, statOutside := os.Stat(filepath.Join(outsideDir, "0")); !errors.Is(statOutside, os.ErrNotExist) {
		t.Fatalf("outsideDir/0 created through symlinked db/node-origins: err=%v", statOutside)
	}
}
