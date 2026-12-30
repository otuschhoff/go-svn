package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TestCommitSlabDirEncodingSharedPropsAndRevpropUpdateConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. Commit a directory mixing newly added files/dirs and shared property
	// representations across multiple nodes in the same transaction (verifying
	// pooled buildProperties / container prop-sharing clone safety).
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		fp := "/dir/file-" + strconv.Itoa(i) + ".txt"
		if err = r1.MakeFile(ctx, fp); err != nil {
			t.Fatal(err)
		}
		// Identical properties on even files exercise intra-txn b.props sharing;
		// distinct properties on odd files ensure pooled buffers never alias.
		propVal := "native"
		if i%2 == 1 {
			propVal = "LF-" + strconv.Itoa(i)
		}
		if err = r1.ChangeNodeProp(ctx, fp, "svn:eol-style", []byte(propVal)); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, fp, bytes.NewReader([]byte("line-"+strconv.Itoa(i)+"\n"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// 2. Second commit modifies one child inside /dir (exercising mixed immutable
	// base IDs + dirty .t<txn> IDs in putNode and buildDirectory) and reopens via OpenTxn.
	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/dir/extra.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ChangeNodeProp(ctx, "/dir/file-0.txt", "svn:eol-style", []byte("CRLF")); err != nil {
		t.Fatal(err)
	}
	resumed, err := fsys.OpenTxn(ctx, tx2.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = resumed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Verify FSFS logical indexes, all directory entries, and distinct/shared properties.
	if err = fsys.Verify(ctx, 0, 2); err != nil {
		t.Fatalf("Verify(0..2): %v", err)
	}
	snap, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := snap.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 13 {
		t.Fatalf("DirEntries(/dir) = (%d, %v), want 13", len(entries), err)
	}
	for i := range 12 {
		fp := "/dir/file-" + strconv.Itoa(i) + ".txt"
		props, pErr := snap.NodeProps(ctx, fp)
		if pErr != nil {
			t.Fatal(pErr)
		}
		want := "native"
		if i == 0 {
			want = "CRLF"
		} else if i%2 == 1 {
			want = "LF-" + strconv.Itoa(i)
		}
		if got := string(props["svn:eol-style"]); got != want {
			t.Fatalf("NodeProps(%s) svn:eol-style = %q, want %q", fp, got, want)
		}
	}

	// 3. ChangeRevisionProp on loose revprop uses pooled scratch buffer cleanly.
	if err = fsys.ChangeRevisionProp(ctx, 2, "svn:log", []byte("updated log message"), nil, true); err != nil {
		t.Fatal(err)
	}
	revProps, err := fsys.RevisionProps(ctx, 2)
	if err != nil || string(revProps["svn:log"]) != "updated log message" {
		t.Fatalf("RevisionProps(2) = (%v, %v)", revProps, err)
	}

	// 4. detachTxnScratchBytes clones small buffers for pool reuse and transfers
	// oversized (> maxPooledTxnHashCap) backing arrays without copying.
	small := acquireTxnScratchBuf()
	small.WriteString("hello")
	smallRaw := small.Bytes()
	smallDetached := detachTxnScratchBytes(small)
	if string(smallDetached) != "hello" || &smallDetached[0] == &smallRaw[0] {
		t.Fatal("expected small detachTxnScratchBytes to clone before returning buf to pool")
	}

	large := acquireTxnScratchBuf()
	large.Write(bytes.Repeat([]byte("x"), maxPooledTxnHashCap+128))
	largeFirst := &large.Bytes()[0]
	largeDetached := detachTxnScratchBytes(large)
	if len(largeDetached) != maxPooledTxnHashCap+128 || &largeDetached[0] != largeFirst || cap(largeDetached) != len(largeDetached) {
		t.Fatal("expected oversized detachTxnScratchBytes to transfer clipped slice without copying")
	}
}
