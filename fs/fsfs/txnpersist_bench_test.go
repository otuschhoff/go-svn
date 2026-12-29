package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkTxnNodeRecord(b *testing.B) {
	txn := &Transaction{name: "42-1a"}
	node := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/pkg/internal/service/handler.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:             ID{Node: "1f", Copy: "0", Revision: 41, Item: 9},
			Count:          17,
			CopyRootRev:    12,
			CopyRootPath:   "/trunk",
			MergeinfoCount: 2,
			MergeinfoHere:  true,
		},
	}
	text := &Representation{
		Revision:     41,
		Item:         8,
		Length:       1024,
		ExpandedSize: 2048,
		MD5:          "098f6bcd4621d373cade4e832627b4f6",
		SHA1:         "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		Uniquifier:   "41-z/_3",
	}
	b.ReportAllocs()
	for b.Loop() {
		rec := txn.nodeRecord(node, text, nil)
		if len(rec) == 0 {
			b.Fatal("empty record")
		}
	}
}

func BenchmarkTxnMakeFiles32(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	txn0, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	r0, err := txn0.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r0.MakeDir(ctx, "/dir"); err != nil {
		b.Fatal(err)
	}
	if _, err = txn0.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	names := make([]string, 32)
	for i := range names {
		names[i] = "/dir/f" + strconv.Itoa(i) + ".txt"
	}
	payload := []byte("hello-txn-persist\n")

	b.ReportAllocs()
	for b.Loop() {
		txn, beginErr := fsys.BeginTxn(ctx, 1)
		if beginErr != nil {
			b.Fatal(beginErr)
		}
		tr, rootErr := txn.Root(ctx)
		if rootErr != nil {
			b.Fatal(rootErr)
		}
		for _, name := range names {
			if mkErr := tr.MakeFile(ctx, name); mkErr != nil {
				b.Fatal(mkErr)
			}
			if txErr := tr.ApplyText(ctx, name, bytes.NewReader(payload)); txErr != nil {
				b.Fatal(txErr)
			}
		}
		if abortErr := txn.Abort(ctx); abortErr != nil {
			b.Fatal(abortErr)
		}
	}
}
