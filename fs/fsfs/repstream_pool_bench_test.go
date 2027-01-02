package fsfs

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func BenchmarkRepStreamDeltaChainRead(b *testing.B) {
	ctx := b.Context()
	repoDir := filepath.Join(b.TempDir(), "bench-repstream")
	// Disable Fulltexts cache so every FileContents call exercises baseStream delta decoding.
	cache := NewCache(CacheConfig{Size: 16, TxDeltas: true, Fulltexts: false, NodeProps: true})
	created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatalf("Create: %v", err)
	}
	testutil.Close(b, created)

	fsys, err := OpenWithCache(ctx, repoDir, cache)
	if err != nil {
		b.Fatalf("OpenWithCache: %v", err)
	}
	b.Cleanup(func() { testutil.Close(b, fsys) })

	payload := bytes.Repeat([]byte("subversion-delta-window-benchmark-line-0123456789abcdef\n"), 1200) // ~67 KiB
	for rev := range 6 {
		tx, bErr := fsys.BeginTxn(ctx, fsys.MinUnpackedRevision())
		if rev > 0 {
			head, yErr := fsys.YoungestRevision(ctx)
			if yErr != nil {
				b.Fatalf("YoungestRevision: %v", yErr)
			}
			tx, bErr = fsys.BeginTxn(ctx, head)
		}
		if bErr != nil {
			b.Fatalf("BeginTxn(%d): %v", rev, bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			b.Fatalf("Root(%d): %v", rev, rErr)
		}
		if rev == 0 {
			if mErr := root.MakeFile(ctx, "/data.bin"); mErr != nil {
				b.Fatalf("MakeFile: %v", mErr)
			}
		}
		// Mutate payload slightly each revision to build a multi-level delta chain.
		payload[rev*128] = byte('A' + rev)
		if aErr := root.ApplyText(ctx, "/data.bin", bytes.NewReader(payload)); aErr != nil {
			b.Fatalf("ApplyText(%d): %v", rev, aErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			b.Fatalf("Commit(%d): %v", rev, cErr)
		}
	}

	head, err := fsys.YoungestRevision(ctx)
	if err != nil {
		b.Fatalf("YoungestRevision: %v", err)
	}
	revRoot, err := fsys.RevisionRoot(ctx, head)
	if err != nil {
		b.Fatalf("RevisionRoot: %v", err)
	}
	// Warm header/L2P/delta caches once before measuring steady-state baseStream decoding.
	if err = revRoot.FileContents(ctx, "/data.bin", io.Discard); err != nil {
		b.Fatalf("warmup FileContents: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for b.Loop() {
		if err := revRoot.FileContents(ctx, "/data.bin", io.Discard); err != nil {
			b.Fatalf("FileContents: %v", err)
		}
	}
}
