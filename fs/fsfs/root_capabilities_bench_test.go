package fsfs

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkCompareNodeVsNodeRevisionAt(b *testing.B) {
	ctx := b.Context()
	f, err := Create(ctx, filepath.Join(b.TempDir(), "repo"), CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	tx1, err := f.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/file.txt"); err != nil {
		b.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/file.txt", bytes.NewReader([]byte("hello\n"))); err != nil {
		b.Fatal(err)
	}
	if err = r1Tx.ChangeNodeProp(ctx, "/file.txt", "svn:eol-style", []byte("LF")); err != nil {
		b.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	tx2, err := f.BeginTxn(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/file.txt", "/copy.txt"); err != nil {
		b.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	r1Iface, err := f.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	r2Iface, err := f.RevisionRoot(ctx, 2)
	if err != nil {
		b.Fatal(err)
	}
	r1, r2 := r1Iface.(*Root), r2Iface.(*Root)
	// Warm caches.
	if _, _, _, err = r1.CompareNode(ctx, "/file.txt", r2, "/copy.txt", true); err != nil {
		b.Fatal(err)
	}

	b.Run("LegacyTwoNodeRevisionAt", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			a, errA := r1.NodeRevisionAt(ctx, "/file.txt")
			c, errC := r2.NodeRevisionAt(ctx, "/copy.txt")
			if errA != nil || errC != nil || a.ID.Node != c.ID.Node || a.Kind != svn.NodeFile {
				b.Fatalf("NodeRevisionAt = (%v, %v)", errA, errC)
			}
		}
	})

	b.Run("CompareNodeZeroClone", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			related, unchanged, matched, cmpErr := r1.CompareNode(ctx, "/file.txt", r2, "/copy.txt", true)
			if cmpErr != nil || !matched || !related || !unchanged {
				b.Fatalf("CompareNode = (%v, %v, %v, %v)", related, unchanged, matched, cmpErr)
			}
		}
	})
}
