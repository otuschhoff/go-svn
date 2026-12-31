package fsfs

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkNodeOriginDepth64Revisions(b *testing.B) {
	ctx := b.Context()
	f, err := Create(ctx, filepath.Join(b.TempDir(), "repo"), CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	const totalRevs = 64
	for rev := range totalRevs {
		tx, bErr := f.BeginTxn(ctx, svn.Revnum(rev))
		if bErr != nil {
			b.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			b.Fatal(rErr)
		}
		if rev == 0 {
			if err = tr.MakeFile(ctx, "/hot.txt"); err != nil {
				b.Fatal(err)
			}
		}
		if err = tr.ApplyText(ctx, "/hot.txt", bytes.NewReader(fmt.Appendf(nil, "rev-%d\n", rev+1))); err != nil {
			b.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			b.Fatal(err)
		}
	}

	headIface, err := f.RevisionRoot(ctx, totalRevs)
	if err != nil {
		b.Fatal(err)
	}
	head := headIface.(*Root)

	b.Run("LegacyPredecessorWalk", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			node, nErr := head.nodeAt(ctx, "/hot.txt")
			if nErr != nil {
				b.Fatal(nErr)
			}
			seen := make(map[ID]struct{})
			for node.Predecessor != nil {
				node, nErr = head.filesystem.readPredecessor(ctx, node.ID.Revision, *node.Predecessor, seen)
				if nErr != nil {
					b.Fatal(nErr)
				}
			}
			if node.ID.Revision != 1 {
				b.Fatalf("origin = %d, want 1", node.ID.Revision)
			}
		}
	})

	b.Run("O1NodeOrigin", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			origin, oErr := head.NodeOrigin(ctx, "/hot.txt")
			if oErr != nil || origin != 1 {
				b.Fatalf("NodeOrigin = (%d, %v), want (1, nil)", origin, oErr)
			}
		}
	})
}
