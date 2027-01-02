package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestL2PContiguousPagesCancelPassthroughAndHeaderAtTrailerBounds(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun on readL2PCounts.
	ctx := t.Context()

	// 1. l2pReadOrCorruptError and repReadOrCorruptError preserve context
	// cancellation and deadlines directly without wrapping or masking as ErrFSCorrupt.
	for _, cErr := range []error{context.Canceled, context.DeadlineExceeded} {
		if got := l2pReadOrCorruptError(cErr, "detail"); got != cErr { //nolint:errorlint // assert zero-alloc identity passthrough
			t.Fatalf("l2pReadOrCorruptError(%v) = %v, want exact passthrough", cErr, got)
		}
		if got := repReadOrCorruptError(cErr, "op", "detail"); got != cErr { //nolint:errorlint // assert zero-alloc identity passthrough
			t.Fatalf("repReadOrCorruptError(%v) = %v, want exact passthrough", cErr, got)
		}
	}

	// 2. readL2PCounts uses caller-supplied stack scratch (0 heap allocations)
	// for unpacked revisions and shards up to stackL2PRevCountSlots.
	countPayload := []byte{1, 1, 1} // revisions=1, pages=1, count[0]=1
	var countScratch [stackL2PRevCountSlots]uint64
	var countReader bytes.Reader
	if allocs := testing.AllocsPerRun(50, func() {
		countReader.Reset(countPayload)
		vr := varintReader{r: &countReader, limit: int64(len(countPayload))}
		counts, cErr := readL2PCounts(ctx, &vr, 1, 64, countScratch[:0])
		if cErr != nil || len(counts) != 1 || counts[0] != 1 {
			t.Fatalf("readL2PCounts = (%v, %v), want ([1], nil)", counts, cErr)
		}
	}); allocs != 0 {
		t.Fatalf("readL2PCounts allocated %.1f objects/op, want 0", allocs)
	}

	// 3. headerAt rejects truncated representations whose remaining file range
	// has room for Length bytes of payload but lacks the 7-byte "ENDREP\n"
	// trailer BEFORE streaming any unverified payload bytes to callers.
	tmpDir := t.TempDir()
	tmpRoot, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = tmpRoot.Close() }()

	// "PLAIN\nhello" = 6-byte header + 5-byte payload, missing "ENDREP\n" (total 11 bytes).
	noTrailerBody := []byte("PLAIN\nhello")
	if err = tmpRoot.WriteFile("no-trailer", noTrailerBody, 0o600); err != nil {
		t.Fatalf("WriteFile(no-trailer): %v", err)
	}
	fNoTrailer, err := tmpRoot.Open("no-trailer")
	if err != nil {
		t.Fatalf("Open(no-trailer): %v", err)
	}
	closed := false
	_, hdrErr := headerAt(
		fNoTrailer,
		func() error { closed = true; return fNoTrailer.Close() },
		0,
		int64(len(noTrailerBody)),
		&Representation{Length: 5, ExpandedSize: 5},
	)
	if !errors.Is(hdrErr, svn.ErrFSCorrupt) || !closed {
		t.Fatalf("headerAt(missing ENDREP room) = %v (closed=%v), want ErrFSCorrupt and closed=true", hdrErr, closed)
	}

	// Exact fit ("PLAIN\nhelloENDREP\n" = 6 + 5 + 7 = 18 bytes) succeeds and streams cleanly.
	exactBody := []byte("PLAIN\nhelloENDREP\n")
	if err = tmpRoot.WriteFile("exact", exactBody, 0o600); err != nil {
		t.Fatalf("WriteFile(exact): %v", err)
	}
	fExact, err := tmpRoot.Open("exact")
	if err != nil {
		t.Fatalf("Open(exact): %v", err)
	}
	hdr, err := headerAt(fExact, fExact.Close, 0, int64(len(exactBody)), &Representation{Length: 5, ExpandedSize: 5})
	if err != nil {
		t.Fatalf("headerAt(exact fit): %v", err)
	}
	got, err := io.ReadAll(hdr.data)
	if err != nil || string(got) != "hello" {
		_ = hdr.close()
		t.Fatalf("ReadAll(exact) = (%q, %v), want (\"hello\", nil)", got, err)
	}
	if err = hdr.finish(); err != nil {
		_ = hdr.close()
		t.Fatalf("finish(exact): %v", err)
	}
	_ = hdr.close()

	// 4. Multi-revision delta-chain round-trip exercises both >16-revision L2P
	// counts (spilling past stackL2PRevCountSlots when packed or reading unpacked)
	// and pooled baseStream view/target window buffers without data aliasing.
	repoDir := filepath.Join(t.TempDir(), "delta-pool-integrity")
	cache := NewCache(CacheConfig{Size: 8, TxDeltas: true, Fulltexts: false, NodeProps: true})
	created, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, created)

	fsys, err := OpenWithCache(ctx, repoDir, cache)
	if err != nil {
		t.Fatalf("OpenWithCache: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	expected := make([][]byte, 0, 8)
	basePayload := bytes.Repeat([]byte("0123456789abcdef-window-content\n"), 2200) // ~70 KiB
	for rev := range 6 {
		head, yErr := fsys.YoungestRevision(ctx)
		if yErr != nil {
			t.Fatalf("YoungestRevision: %v", yErr)
		}
		tx, bErr := fsys.BeginTxn(ctx, head)
		if bErr != nil {
			t.Fatalf("BeginTxn(%d): %v", rev, bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root(%d): %v", rev, rErr)
		}
		if rev == 0 {
			if mErr := root.MakeFile(ctx, "/chain.dat"); mErr != nil {
				t.Fatalf("MakeFile: %v", mErr)
			}
		}
		snap := bytes.Clone(basePayload)
		snap[rev*512] = byte('Z' - rev)
		snap[len(snap)-1-rev*17] = byte('a' + rev)
		expected = append(expected, snap)
		if aErr := root.ApplyText(ctx, "/chain.dat", bytes.NewReader(snap)); aErr != nil {
			t.Fatalf("ApplyText(%d): %v", rev, aErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatalf("Commit(%d): %v", rev, cErr)
		}
	}

	for i, want := range expected {
		rev := svn.Revnum(i + 1)
		rRoot, rErr := fsys.RevisionRoot(ctx, rev)
		if rErr != nil {
			t.Fatalf("RevisionRoot(%d): %v", rev, rErr)
		}
		var out bytes.Buffer
		if fErr := rRoot.FileContents(ctx, "/chain.dat", &out); fErr != nil {
			t.Fatalf("FileContents(r%d): %v", rev, fErr)
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("FileContents(r%d) mismatch (%d vs %d bytes)", rev, out.Len(), len(want))
		}
	}
}
