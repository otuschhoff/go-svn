package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
)

func BenchmarkBuildChangesAndApplyTextDeltaPool(b *testing.B) {
	ctx := b.Context()
	f, err := Create(ctx, filepath.Join(b.TempDir(), "repo"), CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	tx, err := f.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/dir"); err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("pooled-delta-window-payload-line\n"), 512) // ~16.8 KiB
	win := &delta.Window{
		TargetLength: len(payload),
		Ops:          []delta.Op{{Kind: delta.OpNew, Offset: 0, Length: len(payload)}},
		NewData:      payload,
	}
	for i := range 32 {
		p := "/dir/file-" + strconv.Itoa(i) + ".txt"
		if err = tr.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		h, dErr := tr.ApplyTextDelta(ctx, p, nil)
		if dErr != nil {
			b.Fatal(dErr)
		}
		if err = h.Window(win); err != nil {
			b.Fatal(err)
		}
		if err = h.Window(nil); err != nil {
			b.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	b.Run("ApplyTextDeltaReuseWindowBuf", func(b *testing.B) {
		btx, bErr := f.BeginTxn(ctx, 1)
		if bErr != nil {
			b.Fatal(bErr)
		}
		b.Cleanup(func() { _ = btx.Abort(ctx) })
		btr, rErr := btx.Root(ctx)
		if rErr != nil {
			b.Fatal(rErr)
		}
		editWin := &delta.Window{
			SourceOffset: 0,
			SourceLength: len(payload),
			TargetLength: len(payload),
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: len(payload)}},
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			h, dErr := btr.ApplyTextDelta(ctx, "/dir/file-0.txt", nil)
			if dErr != nil {
				b.Fatal(dErr)
			}
			if wErr := h.Window(editWin); wErr != nil {
				b.Fatal(wErr)
			}
			if cErr := h.Window(nil); cErr != nil {
				b.Fatal(cErr)
			}
		}
	})

	b.Run("BuildChanges32Files", func(b *testing.B) {
		btx, bErr := f.BeginTxn(ctx, 1)
		if bErr != nil {
			b.Fatal(bErr)
		}
		b.Cleanup(func() { _ = btx.Abort(ctx) })
		btr, rErr := btx.Root(ctx)
		if rErr != nil {
			b.Fatal(rErr)
		}
		for i := range 32 {
			p := "/dir/file-" + strconv.Itoa(i) + ".txt"
			if cErr := btr.ChangeNodeProp(ctx, p, "k", []byte("v")); cErr != nil {
				b.Fatal(cErr)
			}
		}
		rawTxn := btx.(*Transaction)
		cb := &commitBuilder{
			transaction: rawTxn,
			revision:    2,
			nextItem:    protoFirstDynamicItem,
			nodes:       make(map[*txnNode]*commitNode, 34),
		}
		if nErr := cb.buildNode(ctx, rawTxn.root.node); nErr != nil {
			b.Fatal(nErr)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			encoded, cErr := cb.buildChanges(ctx)
			if cErr != nil || len(encoded) == 0 {
				b.Fatalf("buildChanges = (%d, %v)", len(encoded), cErr)
			}
		}
	})
}
