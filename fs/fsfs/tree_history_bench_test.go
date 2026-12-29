package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func setupDeepCopiedHistoryRepo(b *testing.B) *FS {
	b.Helper()
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	// r1: create a 10-level deep directory hierarchy /trunk/d1/d2/.../d8/leaf.txt
	txn1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	cur := "/trunk"
	if err = r1.MakeDir(ctx, cur); err != nil {
		b.Fatal(err)
	}
	for i := 1; i <= 8; i++ {
		cur += "/d" + strconv.Itoa(i)
		if err = r1.MakeDir(ctx, cur); err != nil {
			b.Fatal(err)
		}
	}
	leafTrunk := cur + "/leaf.txt"
	if err = r1.MakeFile(ctx, leafTrunk); err != nil {
		b.Fatal(err)
	}
	if err = r1.ApplyText(ctx, leafTrunk, bytes.NewReader([]byte("v1\n"))); err != nil {
		b.Fatal(err)
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	// r2: branch /trunk -> /branches/rel1
	txn2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r2.MakeDir(ctx, "/branches"); err != nil {
		b.Fatal(err)
	}
	if err = r2.Copy(ctx, 1, "/trunk", "/branches/rel1"); err != nil {
		b.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	// r3: edit deep leaf under /branches/rel1
	txn3, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		b.Fatal(err)
	}
	r3, err := txn3.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	leafBranch := "/branches/rel1/d1/d2/d3/d4/d5/d6/d7/d8/leaf.txt"
	if err = r3.ApplyText(ctx, leafBranch, bytes.NewReader([]byte("v2\n"))); err != nil {
		b.Fatal(err)
	}
	if _, err = txn3.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}
	return fsys
}

func BenchmarkRevisionRootHot(b *testing.B) {
	fsys := setupDeepCopiedHistoryRepo(b)
	ctx := b.Context()
	if _, err := fsys.RevisionRoot(ctx, 3); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		root, err := fsys.RevisionRoot(ctx, 3)
		if err != nil {
			b.Fatal(err)
		}
		_ = root
	}
}

func BenchmarkClosestCopyDeep(b *testing.B) {
	fsys := setupDeepCopiedHistoryRepo(b)
	ctx := b.Context()
	root, err := fsys.RevisionRoot(ctx, 3)
	if err != nil {
		b.Fatal(err)
	}
	const deepPath = "/branches/rel1/d1/d2/d3/d4/d5/d6/d7/d8/leaf.txt"
	if _, _, err = root.ClosestCopy(ctx, deepPath); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		p, rev, copyErr := root.ClosestCopy(ctx, deepPath)
		if copyErr != nil || rev != 2 || p != "/branches/rel1" {
			b.Fatalf("ClosestCopy = (%q, %d, %v)", p, rev, copyErr)
		}
	}
}

func BenchmarkNodeHistoryCrossCopyDeep(b *testing.B) {
	fsys := setupDeepCopiedHistoryRepo(b)
	ctx := b.Context()
	root, err := fsys.RevisionRoot(ctx, 3)
	if err != nil {
		b.Fatal(err)
	}
	const deepPath = "/branches/rel1/d1/d2/d3/d4/d5/d6/d7/d8/leaf.txt"
	if _, err = root.NodeHistory(ctx, deepPath, true); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		hist, histErr := root.NodeHistory(ctx, deepPath, true)
		if histErr != nil || len(hist) != 3 {
			b.Fatalf("NodeHistory = (%d, %v)", len(hist), histErr)
		}
	}
}

func BenchmarkVerifyLogicalRevisions(b *testing.B) {
	fsys := setupDeepCopiedHistoryRepo(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if err := fsys.Verify(ctx, 0, 3); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeRevpropPackCompressed(b *testing.B) {
	values := make([][]byte, 16)
	for i := range values {
		var buf bytes.Buffer
		if err := hashfile.Write(&buf, svn.Props{
			"svn:author": []byte("alice"),
			"svn:date":   []byte("2026-04-17T12:00:00.000000Z"),
			"svn:log":    []byte("Implement feature #" + strconv.Itoa(i) + " with detailed commit message text for revprop pack compression"),
		}); err != nil {
			b.Fatal(err)
		}
		values[i] = buf.Bytes()
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := encodeRevpropPack(1, values, true, maxPackedRevpropExpansionFactor)
		if err != nil || len(out) == 0 {
			b.Fatalf("encodeRevpropPack = (%d, %v)", len(out), err)
		}
	}
}
