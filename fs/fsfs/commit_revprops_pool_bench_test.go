package fsfs

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkCommitBuildDirectory64(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })
	r0, err := fsys.revisionRoot(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	parent := newTxnNode(r0, "/", r0.root)
	parent.childrenReady = true
	parent.children = make(map[string]*txnNode, 64)
	for i := range 64 {
		name := "file-" + strconv.Itoa(i) + ".go"
		child := newTxnNode(r0, "/"+name, NodeRevision{
			ID:   ID{Node: strconv.Itoa(i) + "-1", Copy: "0", Revision: 1, Item: int64(i + 3)},
			Kind: svn.NodeFile,
		})
		parent.children[name] = child
	}
	tx := &Transaction{filesystem: fsys, name: "0-1", base: 0}

	b.ReportAllocs()
	for b.Loop() {
		builder := &commitBuilder{
			transaction: tx,
			revision:    2,
			nextItem:    3,
			nodes:       make(map[*txnNode]*commitNode),
		}
		rep, bErr := builder.buildDirectory(ctx, parent)
		if bErr != nil || rep == nil {
			b.Fatalf("buildDirectory = (%+v, %v)", rep, bErr)
		}
	}
}

func BenchmarkTxnPutDir64(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })
	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = txIface.Abort(ctx) })
	tx := txIface.(*Transaction)
	r0, err := fsys.revisionRoot(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	parent := newTxnNode(r0, "/", r0.root)
	parent.dirty = true
	parent.childrenReady = true
	parent.children = make(map[string]*txnNode, 64)
	for i := range 64 {
		name := "file-" + strconv.Itoa(i) + ".go"
		parent.children[name] = newTxnNode(r0, "/"+name, NodeRevision{
			ID:   ID{Node: strconv.Itoa(i) + "-1", Copy: "0", Revision: 1, Item: int64(i + 3)},
			Kind: svn.NodeFile,
		})
	}

	b.ReportAllocs()
	for b.Loop() {
		parent.childrenWritten = false
		if pErr := tx.putNode(parent, false); pErr != nil {
			b.Fatal(pErr)
		}
	}
}
