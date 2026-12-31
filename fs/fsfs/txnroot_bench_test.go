package fsfs

import (
	"path/filepath"
	"strings"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkTxnRootFileChecksumStored(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/hello.txt"); err != nil {
		b.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/hello.txt", strings.NewReader("hello world\n")); err != nil {
		b.Fatal(err)
	}

	inspector := root.(fsapi.TxnRootInspector)
	b.ReportAllocs()
	for b.Loop() {
		sum, cErr := inspector.FileChecksum(ctx, "/hello.txt", svn.ChecksumSHA1)
		if cErr != nil || sum == nil {
			b.Fatalf("FileChecksum = (%v, %v)", sum, cErr)
		}
	}
}

func BenchmarkTxnRootPutRemoveChangeDeep(b *testing.B) {
	tx := &Transaction{changes: make(map[string]fsapi.PathChange, 4)}
	tr := &TxnRoot{transaction: tx, descendantCounts: make(map[string]int, 8)}
	const deepPath = "/trunk/services/auth/internal/token/validator/rules.go"
	ch := fsapi.PathChange{Path: deepPath, Kind: fsapi.ChangeModify}

	b.ReportAllocs()
	for b.Loop() {
		tr.putChange(deepPath, ch)
		tr.removeChange(deepPath)
	}
}
