package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"
)

func BenchmarkMergeTxnDirectoryDeep24(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	// Build a 24-level directory chain in r1.
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	cur := ""
	for d := range 24 {
		cur += "/d" + strconv.Itoa(d)
		if mkErr := r1.MakeDir(ctx, cur); mkErr != nil {
			b.Fatal(mkErr)
		}
	}
	leafA := cur + "/a.txt"
	leafB := cur + "/b.txt"
	for _, fp := range []string{leafA, leafB} {
		if mkErr := r1.MakeFile(ctx, fp); mkErr != nil {
			b.Fatal(mkErr)
		}
		if aErr := r1.ApplyText(ctx, fp, bytes.NewReader([]byte("v1\n"))); aErr != nil {
			b.Fatal(aErr)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	// Commit r2 modifying every directory along the 24-level chain (leafB).
	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r2.ApplyText(ctx, leafB, bytes.NewReader([]byte("v2\n"))); err != nil {
		b.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	// Prepare a transaction rooted at r1 that dirtied all 24 ancestor directories (leafA).
	txLocalIface, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = txLocalIface.Abort(ctx) })
	txRootLocal, err := txLocalIface.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = txRootLocal.ApplyText(ctx, leafA, bytes.NewReader([]byte("local\n"))); err != nil {
		b.Fatal(err)
	}
	baseSnap, err := fsys.revisionRootChecked(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	latestSnap, err := fsys.revisionRootChecked(ctx, 2)
	if err != nil {
		b.Fatal(err)
	}
	txLocal := txLocalIface.(*Transaction)

	type savedChainStep struct {
		node     *txnNode
		baseNode NodeRevision
	}
	var saved []savedChainStep
	for curNode := txLocal.root.node; curNode != nil; {
		saved = append(saved, savedChainStep{node: curNode, baseNode: curNode.baseNode})
		var next *txnNode
		for _, ch := range curNode.children {
			if ch.dirty {
				next = ch
				break
			}
		}
		curNode = next
	}

	b.ReportAllocs()
	for b.Loop() {
		for _, s := range saved {
			s.node.base = baseSnap
			s.node.baseNode = s.baseNode
		}
		if mErr := mergeTxnNode(ctx, txLocal.root.node, latestSnap, latestSnap.root, "/", 0); mErr != nil {
			b.Fatal(mErr)
		}
	}
}
