package fsfs

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
