package fsfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkFSFSHotPaths(b *testing.B) {
	ctx := b.Context()
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	f, err := Create(ctx, filepath.Join(b.TempDir(), "repo"), CreateOptions{})
	check(err)
	defer testutil.Close(b, f)
	f.config.L2PPageSize = 8
	data := bytes.Repeat([]byte("abcd"), 65536)
	for rev := range svn.Revnum(3) {
		tx, beginTxnErr := f.BeginTxn(ctx, rev)
		check(beginTxnErr)
		root, beginTxnErr := tx.Root(ctx)
		check(beginTxnErr)
		if rev == 0 {
			for i := range 128 {
				check(root.MakeFile(ctx, fmt.Sprintf("/file%d", i)))
			}
		}
		data[0] = byte(rev)
		check(root.ApplyText(ctx, "/file0", bytes.NewReader(data)))
		_, beginTxnErr = tx.Commit(ctx, nil, false)
		check(beginTxnErr)
	}
	source, err := f.RevisionRoot(ctx, 2)
	check(err)
	target, err := f.RevisionRoot(ctx, 3)
	check(err)
	b.Run("Expand", func(b *testing.B) {
		for b.Loop() {
			check(target.FileContents(ctx, "/file0", io.Discard))
		}
	})
	b.Run("Delta", func(b *testing.B) {
		for b.Loop() {
			stream, getFileDeltaErr := target.GetFileDelta(ctx, source, "/file0", "/file0")
			check(getFileDeltaErr)
			for {
				_, getFileDeltaErr = stream.NextWindow()
				if errors.Is(getFileDeltaErr, io.EOF) {
					break
				}
				check(getFileDeltaErr)
			}
		}
	})
	b.Run("TxnHash", func(b *testing.B) {
		name := filepath.Join(b.TempDir(), "props")
		props := svn.Props{"a": []byte("v")}
		for b.Loop() {
			check(writeTxnHash(name, props))
		}
	})
	tx, err := f.BeginTxn(ctx, 3)
	check(err)
	defer abortTestTxn(b, tx)
	t := tx.(*Transaction)
	b.Run("LookupMiss", func(b *testing.B) {
		candidate := repCandidate{rep: &Representation{SHA1: "absent"}}
		for b.Loop() {
			check(t.withLock(ctx, func() error { _, err := t.sharedRep(ctx, candidate, nil); return err }))
		}
	})
	b.Run("Children", func(b *testing.B) {
		for b.Loop() {
			node := *t.root.node
			check(node.loadChildren(ctx))
		}
	})
	b.Run("Window", func(b *testing.B) {
		h, err := t.root.ApplyTextDelta(ctx, "/file0", nil)
		check(err)
		w := &delta.Window{SourceLength: 1, TargetLength: 1, Ops: []delta.Op{{Kind: delta.OpSource, Length: 1}}}
		for b.Loop() {
			check(h.Window(w))
		}
		check(h.Close())
	})
	b.Run("Merge", func(b *testing.B) {
		other, err := f.BeginTxn(b.Context(), 0)
		check(err)
		defer abortTestTxn(b, other)
		local := other.(*Transaction)
		for i := range 1024 {
			local.changes[fmt.Sprintf("/local%d", i)] = fs.PathChange{Kind: fs.ChangeAdd}
		}
		original := local.root.node
		for b.Loop() {
			local.base, local.root.node = 0, original
			check(local.mergeYoungest(b.Context(), 1))
		}
	})
}
