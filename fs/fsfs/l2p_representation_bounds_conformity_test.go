package fsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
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
	// for unpacked revisions and shards up to stackL2PRevCountSlots (16), and
	// spills cleanly to the heap at 17 revisions.
	encodeL2PCountStream := func(revCount uint64) []byte {
		var buf bytes.Buffer
		var tmp [binary.MaxVarintLen64]byte
		totalPages := uint64(0)
		for i := range revCount {
			totalPages += (i % 3) + 1
		}
		buf.Write(tmp[:binary.PutUvarint(tmp[:], revCount)])
		buf.Write(tmp[:binary.PutUvarint(tmp[:], totalPages)])
		for i := range revCount {
			buf.Write(tmp[:binary.PutUvarint(tmp[:], (i%3)+1)])
		}
		return buf.Bytes()
	}

	payload16 := encodeL2PCountStream(stackL2PRevCountSlots)
	var countScratch [stackL2PRevCountSlots]uint64
	var countReader bytes.Reader
	if allocs := testing.AllocsPerRun(50, func() {
		countReader.Reset(payload16)
		vr := varintReader{r: &countReader, limit: int64(len(payload16))}
		counts, cErr := readL2PCounts(ctx, &vr, stackL2PRevCountSlots, 256, countScratch[:0])
		if cErr != nil || len(counts) != stackL2PRevCountSlots || &counts[0] != &countScratch[0] {
			t.Fatalf("readL2PCounts(16) = (%v, %v), want scratch-backed len 16", counts, cErr)
		}
		for i, got := range counts {
			if want := uint64((i % 3) + 1); got != want {
				t.Fatalf("counts[%d] = %d, want %d", i, got, want)
			}
		}
	}); allocs != 0 {
		t.Fatalf("readL2PCounts(16) allocated %.1f objects/op, want 0", allocs)
	}

	payload17 := encodeL2PCountStream(stackL2PRevCountSlots + 1)
	countReader.Reset(payload17)
	vr17 := varintReader{r: &countReader, limit: int64(len(payload17))}
	counts17, err := readL2PCounts(ctx, &vr17, stackL2PRevCountSlots+1, 256, countScratch[:0])
	if err != nil || len(counts17) != stackL2PRevCountSlots+1 || &counts17[0] == &countScratch[0] {
		t.Fatalf("readL2PCounts(17) = (%v, %v), want heap-spilled len 17", counts17, err)
	}
	for i, got := range counts17 {
		if want := uint64((i % 3) + 1); got != want {
			t.Fatalf("counts17[%d] = %d, want %d", i, got, want)
		}
	}

	// Verify maxAddressableRevs+1, maxAddressablePages+1, and sumL2PPages
	// aggregate overflow fail with ErrFSCorrupt before any slice allocation.
	var varintTmp [2 * binary.MaxVarintLen64]byte
	maxAddressableRevs := uint64(math.MaxInt) / l2pHeaderSliceEntryCost
	badRevs := maxAddressableRevs + 1
	nBadRevs := binary.PutUvarint(varintTmp[:], badRevs)
	countReader.Reset(varintTmp[:nBadRevs])
	vrBadRevs := varintReader{r: &countReader, limit: math.MaxInt64}
	if _, bErr := readL2PCounts(ctx, &vrBadRevs, int64(badRevs), math.MaxInt64, countScratch[:0]); !errors.Is(bErr, svn.ErrFSCorrupt) {
		t.Fatalf("readL2PCounts(maxAddressableRevs+1) = %v, want ErrFSCorrupt", bErr)
	}

	maxAddressablePages := uint64(math.MaxInt) / l2pPageStructBytes
	badPages := maxAddressablePages + 1
	off := binary.PutUvarint(varintTmp[:], 1)
	off += binary.PutUvarint(varintTmp[off:], badPages)
	countReader.Reset(varintTmp[:off])
	vrBadPages := varintReader{r: &countReader, limit: math.MaxInt64}
	if _, bErr := readL2PCounts(ctx, &vrBadPages, 1, math.MaxInt64, countScratch[:0]); !errors.Is(bErr, svn.ErrFSCorrupt) {
		t.Fatalf("readL2PCounts(maxAddressablePages+1) = %v, want ErrFSCorrupt", bErr)
	}

	if _, sErr := sumL2PPages([]uint64{maxAddressablePages, 1}); !errors.Is(sErr, svn.ErrFSCorrupt) {
		t.Fatalf("sumL2PPages(maxAddressablePages + 1) = %v, want ErrFSCorrupt", sErr)
	}
	var dummyHdr l2pHeader
	countReader.Reset(nil)
	vrEmpty := varintReader{r: &countReader, limit: math.MaxInt64}
	if _, pErr := dummyHdr.readPageTable(ctx, &vrEmpty, []uint64{maxAddressablePages, 1}, math.MaxInt64); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("readPageTable(overflowing counts) = %v, want ErrFSCorrupt", pErr)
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

	// 4. Multi-revision delta-chain round-trip exercises pooled baseStream
	// view/target window buffers across repeated reads without data aliasing.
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
