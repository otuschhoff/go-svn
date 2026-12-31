package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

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
	if err = txRoot.ChangeNodeProp(ctx, "/branches/secret", props.Mergeinfo, []byte("not-valid-mergeinfo")); err != nil {
		t.Fatal(err)
	}
	if err = txRoot.ChangeNodeProp(ctx, "/branches/secret/open", props.Mergeinfo, []byte("/trunk:1\n")); err != nil {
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
	if err = lroot.ChangeNodeProp(ctx, "/branch", props.Mergeinfo, []byte("/trunk:1\n")); err != nil {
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
