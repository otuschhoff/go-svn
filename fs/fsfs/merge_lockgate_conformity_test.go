package fsfs

import (
	"bytes"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
