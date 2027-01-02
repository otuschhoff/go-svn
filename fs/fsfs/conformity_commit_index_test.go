package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// --- commit_delta_pool_conformity_test.go ---

func TestCommitChangesPhysicalLogicalDeltaPoolAndConcurrentTxnPropsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Both physical (format 6) and logical (format 8) repositories commit
	// multi-path changes (add, modify via multi-window ApplyTextDelta with
	// overlapping source views, copy, delete) and pass native svnadmin verify.
	for _, format := range []int{2, 6, 8} {
		dir := filepath.Join(t.TempDir(), "f"+strconv.Itoa(format))
		f, err := Create(ctx, dir, CreateOptions{Format: format})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { testutil.Close(t, f) })

		tx1, err := f.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		r1Tx, err := tx1.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = r1Tx.MakeDir(ctx, "/dir"); err != nil {
			t.Fatal(err)
		}
		baseText := []byte("0123456789abcdefghij\n")
		for _, name := range []string{"/dir/keep.txt", "/dir/drop.txt"} {
			if err = r1Tx.MakeFile(ctx, name); err != nil {
				t.Fatal(err)
			}
			if err = r1Tx.ApplyText(ctx, name, bytes.NewReader(baseText)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx1.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}

		tx2, err := f.BeginTxn(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		r2Tx, err := tx2.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = r2Tx.Delete(ctx, "/dir/drop.txt"); err != nil {
			t.Fatal(err)
		}
		if err = r2Tx.Copy(ctx, 1, "/dir/keep.txt", "/dir/copied.txt"); err != nil {
			t.Fatal(err)
		}

		// Two-window overlapping source-view ApplyTextDelta exercising pooled buffers + source-* staging.
		h, err := r2Tx.ApplyTextDelta(ctx, "/dir/keep.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.Window(&delta.Window{
			SourceOffset: 0,
			SourceLength: 10,
			TargetLength: 10,
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 10}},
		}); err != nil {
			t.Fatal(err)
		}
		if err = h.Window(&delta.Window{
			SourceOffset: 5,
			SourceLength: 16,
			TargetLength: 14,
			Ops: []delta.Op{
				{Kind: delta.OpSource, Offset: 5, Length: 11},
				{Kind: delta.OpNew, Offset: 0, Length: 3},
			},
			NewData: []byte("OK\n"),
		}); err != nil {
			t.Fatal(err)
		}
		if err = h.Window(nil); err != nil {
			t.Fatal(err)
		}
		if _, err = tx2.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}

		r2, err := f.RevisionRoot(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err = r2.FileContents(ctx, "/dir/keep.txt", &got); err != nil {
			t.Fatal(err)
		}
		if want := "0123456789abcdefghij\nOK\n"; got.String() != want {
			t.Fatalf("format %d /dir/keep.txt = %q, want %q", format, got.String(), want)
		}
		changes, err := r2.PathsChanged(ctx)
		if err != nil || len(changes) != 3 {
			t.Fatalf("format %d r2 PathsChanged = (%v, %v)", format, changes, err)
		}
		if format >= 6 {
			if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
				if out, vErr := svnCommand(t, svnadmin, "verify", "-q", dir).CombinedOutput(); vErr != nil {
					t.Fatalf("format %d svnadmin verify: %v\n%s", format, vErr, out)
				}
			}
		}
	}

	// 2. Concurrent Transaction.Properties + ChangeProperty calls are race-free,
	// no-op ChangeProperty calls leave .txn/props untouched on disk, and
	// non-regular .txn/props is rejected with ErrFSCorrupt.
	repoDir := filepath.Join(t.TempDir(), "props-repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()

	if err = txn.ChangeProperty(ctx, "svn:log", []byte("initial")); err != nil {
		t.Fatal(err)
	}
	propsPath := txn.(*Transaction).path("props")
	beforeInfo, err := os.Stat(propsPath)
	if err != nil {
		t.Fatal(err)
	}
	// No-op set and no-op delete leave .txn/props inode untouched.
	if err = txn.ChangeProperty(ctx, "svn:log", []byte("initial")); err != nil {
		t.Fatal(err)
	}
	if err = txn.ChangeProperty(ctx, "absent:key", nil); err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(propsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("expected no-op ChangeProperty to skip rewriting .txn/props")
	}

	// 2b. serializedPropsBytes matches hashfile.Write byte-for-byte, and exact
	// boundary updates (== limit) remain readable while limit+1 is rejected
	// BEFORE replacing .txn/props (tested with a small limit so parallel
	// TestStorageScale's process-wide HeapAlloc check is unaffected).
	sampleProps := svn.Props{"alpha": []byte("one"), "beta": []byte("0123456789")}
	var encodedSample bytes.Buffer
	if err = hashfile.Write(&encodedSample, sampleProps); err != nil {
		t.Fatal(err)
	}
	if got, want := serializedPropsBytes(sampleProps), int64(encodedSample.Len()); got != want {
		t.Fatalf("serializedPropsBytes = %d, want exact hashfile length %d", got, want)
	}

	rawTxn := txn.(*Transaction)
	curProps, err := txn.Properties(ctx)
	if err != nil {
		t.Fatal(err)
	}
	curProps["exact:fit"] = []byte("0123456789")
	exactLimit := serializedPropsBytes(curProps)
	rawTxn.maxTxnProps = exactLimit

	if err = txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789")); err != nil {
		t.Fatalf("ChangeProperty(exact limit=%d) = %v, want nil", exactLimit, err)
	}
	if readBack, rErr := txn.Properties(ctx); rErr != nil || string(readBack["exact:fit"]) != "0123456789" {
		t.Fatalf("Properties(at exact limit) = (%v, %v)", readBack, rErr)
	}
	if overErr := txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789X")); !errors.Is(overErr, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeProperty(exact limit + 1) = %v, want ErrIncorrectParams", overErr)
	}
	if err = txn.ChangeProperty(ctx, "exact:fit", nil); err != nil {
		t.Fatalf("expected deleting exact:fit after rejected limit+1 update to succeed: %v", err)
	}
	// Deleting svn:date still reserves its 27-byte post-commit slot so Commit
	// cannot write a revprop file exceeding the limit.
	if err = txn.ChangeProperty(ctx, "svn:date", nil); err != nil {
		t.Fatal(err)
	}
	if stealDateErr := txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789X")); !errors.Is(stealDateErr, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeProperty(consuming deleted svn:date reservation) = %v, want ErrIncorrectParams", stealDateErr)
	}
	if err = txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789")); err != nil {
		t.Fatalf("ChangeProperty(within limit plus svn:date reservation) = %v, want nil", err)
	}
	rawTxn.maxTxnProps = 0

	// Canceled ctx aborts both readPropertiesUnlocked and buildChanges cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, rErr := rawTxn.readPropertiesUnlocked(canceledCtx); !errors.Is(rErr, context.Canceled) {
		t.Fatalf("readPropertiesUnlocked(canceled) = %v, want context.Canceled", rErr)
	}
	cb := &commitBuilder{
		transaction: rawTxn,
		revision:    1,
		nodes:       map[*txnNode]*commitNode{rawTxn.root.node: {id: ID{Node: "0", Copy: "0", Revision: 1, Item: 2}}},
	}
	rawTxn.changes["/nonexistent"] = fsapi.PathChange{Path: "/nonexistent", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile, CopyFromRev: svn.InvalidRevnum}
	if _, bErr := cb.buildChanges(canceledCtx); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("buildChanges(canceled) = %v, want context.Canceled", bErr)
	}
	delete(rawTxn.changes, "/nonexistent")

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for iter := range 10 {
				if g%2 == 0 {
					_ = txn.ChangeProperty(ctx, "custom:key", []byte(strconv.Itoa(iter)))
				} else if _, pErr := txn.Properties(ctx); pErr != nil {
					t.Errorf("concurrent Properties = %v", pErr)
				}
			}
		})
	}
	wg.Wait()

	// Replacing .txn/props with a directory triggers ErrFSCorrupt on Properties.
	if err = os.Remove(propsPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(propsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, pErr := txn.Properties(ctx); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("Properties(directory .txn/props) = %v, want ErrFSCorrupt", pErr)
	}
}

// --- commit_index_bounds_conformity_test.go ---

// TestCommitIndexPageBoundsOverflowAndDenseParityConformity verifies:
//   - appendEncodedL2P / appendEncodedL2PDense reject non-power-of-two and
//     unaddressable page sizes, negative items/offsets, and math.MaxInt64
//     offsets while producing byte-for-byte identical multi-page L2P output.
//   - appendEncodedP2L rejects non-power-of-two page sizes, pages*pageSize
//     signed-int64 overflow, and out-of-bounds entry spans without looping.
//   - commitBuilder.revisionSuffix rejects negative or overflowing start offsets.
//   - Create (initialRevision) produces valid Format 6 and Format 8 revision 0
//     files accepted by Verify and native svnadmin verify.
func TestCommitIndexPageBoundsOverflowAndDenseParityConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	verifyL2PPageBoundsAndDenseParity(t)
	verifyP2LPageBoundsAndEntryRangeGuards(t)
	verifyRevisionSuffixOffsetOverflowGuards(t)

	for _, format := range []int{6, 8} {
		repoDir := filepath.Join(t.TempDir(), "repo-f"+strconv.Itoa(format))
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: format})
		if err != nil {
			t.Fatalf("Create(format=%d): %v", format, err)
		}
		if err = fsys.Verify(ctx, 0, 0); err != nil {
			_ = fsys.Close()
			t.Fatalf("Verify(format=%d, 0..0): %v", format, err)
		}
		testutil.Close(t, fsys)
		if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
			if out, cmdErr := exec.CommandContext(ctx, svnadmin, "verify", repoDir).CombinedOutput(); cmdErr != nil { //nolint:gosec // test temp dir
				t.Fatalf("svnadmin verify (format=%d): %v\n%s", format, cmdErr, out)
			}
		}
	}
}

func verifyL2PPageBoundsAndDenseParity(t *testing.T) {
	t.Helper()

	maxValidL2P := int64(math.MaxInt) / l2pEntrySizeBytes
	// maxValidL2P+1 is an exact power of two (2^60 on 64-bit, 2^28 on 32-bit)
	// immediately above the addressable L2P page limit.
	for _, badPageSize := range []int64{-8, 0, 3, 1000, maxValidL2P + 1} {
		var dst bytes.Buffer
		if _, err := appendEncodedL2P(&dst, 1, map[int64]int64{1: 0}, badPageSize); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedL2P(pageSize=%d) = %v, want ErrFSCorrupt", badPageSize, err)
		}
		if _, err := appendEncodedL2PDense(&dst, 1, []int64{0, 1}, badPageSize); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedL2PDense(pageSize=%d) = %v, want ErrFSCorrupt", badPageSize, err)
		}
	}

	// Negative item, overflowing item (math.MaxInt64 with pageSize=1), negative
	// offset, and math.MaxInt64 offset fail with ErrFSCorrupt.
	for _, badLocs := range []map[int64]int64{
		{-1: 0},
		{math.MaxInt64: 0},
		{maxShiftableP2LItem + 1: 0},
		{1: -1},
		{1: math.MaxInt64},
	} {
		var dst bytes.Buffer
		if _, err := appendEncodedL2P(&dst, 1, badLocs, 1); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedL2P(%v) = %v, want ErrFSCorrupt", badLocs, err)
		}
	}

	// Multi-page byte-for-byte parity between appendEncodedL2P and appendEncodedL2PDense.
	sparse := map[int64]int64{
		1:  0,
		2:  19,
		5:  64,
		9:  128,
		14: 256,
	}
	dense := make([]int64, 15)
	for k, v := range sparse {
		dense[k] = v + 1
	}
	var sparseBuf, denseBuf bytes.Buffer
	sparseMD5, err := appendEncodedL2P(&sparseBuf, 3, sparse, 4)
	if err != nil {
		t.Fatalf("appendEncodedL2P(valid): %v", err)
	}
	denseMD5, err := appendEncodedL2PDense(&denseBuf, 3, dense, 4)
	if err != nil {
		t.Fatalf("appendEncodedL2PDense(valid): %v", err)
	}
	if sparseMD5 != denseMD5 || !bytes.Equal(sparseBuf.Bytes(), denseBuf.Bytes()) {
		t.Fatalf("dense vs sparse L2P encoding mismatch: md5 %x vs %x", denseMD5, sparseMD5)
	}
}

func verifyP2LPageBoundsAndEntryRangeGuards(t *testing.T) {
	t.Helper()

	for _, badPageSize := range []int64{-4, 0, 3, 1000} {
		var dst bytes.Buffer
		if _, err := appendEncodedP2L(&dst, 1, 16, nil, badPageSize); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedP2L(pageSize=%d) = %v, want ErrFSCorrupt", badPageSize, err)
		}
	}

	// Large power-of-two pageSize where pages=2 overflows pages*pageSize in int64:
	// on 64-bit platforms pageSize = 1<<62 with dataSize = (1<<62)+1 gives pages=2 -> overflow.
	if math.MaxInt > math.MaxInt32 {
		hugePage := int64(1) << 62
		var dst bytes.Buffer
		_, err := appendEncodedP2L(&dst, 1, hugePage+1, nil, hugePage)
		if !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "overflowing P2L index size") {
			t.Fatalf("appendEncodedP2L(pages*pageSize overflow) = %v, want ErrFSCorrupt overflowing P2L index size", err)
		}
	}

	// Out-of-bounds entry offset/size fails closed instead of spinning in `end += pageSize`.
	for _, badEntry := range []p2lEntry{
		{offset: -1, size: 4, kind: p2lChanges, item: 1, revision: 1},
		{offset: 0, size: -4, kind: p2lChanges, item: 1, revision: 1},
		{offset: 0, size: 2048, kind: p2lChanges, item: 1, revision: 1},
	} {
		var dst bytes.Buffer
		if _, err := appendEncodedP2L(&dst, 1, 16, []p2lEntry{badEntry}, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedP2L(badEntry=%+v) = %v, want ErrFSCorrupt", badEntry, err)
		}
	}
}

func verifyRevisionSuffixOffsetOverflowGuards(t *testing.T) {
	t.Helper()

	negTxn := &Transaction{protoSize: -1}
	cbNeg := &commitBuilder{transaction: negTxn, revision: 1}
	if _, err := cbNeg.revisionSuffix(); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("revisionSuffix(protoSize=-1) = %v, want ErrFSCorrupt", err)
	}

	ovTxn := &Transaction{protoSize: math.MaxInt64 - 4}
	cbOv := &commitBuilder{
		transaction: ovTxn,
		revision:    1,
		items:       []revisionItem{{number: 1, kind: p2lChanges, data: []byte("01234567")}},
	}
	if _, err := cbOv.revisionSuffix(); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("revisionSuffix(protoSize+itemBytes overflow) = %v, want ErrFSCorrupt", err)
	}

	// start = math.MaxInt64 - 2 passes totalItemBytes when itemBytes == 1, yet
	// start + int64(data.Len()) overflows after L2P is appended; must fail closed.
	l2pOvTxn := &Transaction{protoSize: math.MaxInt64 - 2}
	cbL2POv := &commitBuilder{
		transaction: l2pOvTxn,
		revision:    1,
		items:       []revisionItem{{number: 1, kind: p2lChanges, data: []byte("\n")}},
	}
	if _, err := cbL2POv.revisionSuffix(); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("revisionSuffix(p2lOffset overflow) = %v, want ErrFSCorrupt", err)
	}
}

// --- commit_index_conformity_test.go ---

func TestCommitIndexBoundsZeroDataSizeAndOverflowGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. appendEncodedP2L with dataSize == 0 and pageSize == 1 must emit 1 page
	// (matching Apache index.c:2007) rather than underflowing (0-1)/1+1 == 0.
	var p2lZero bytes.Buffer
	if _, err := appendEncodedP2L(&p2lZero, 1, 0, nil, 1); err != nil {
		t.Fatalf("appendEncodedP2L(dataSize=0, pageSize=1) = %v", err)
	}
	raw := p2lZero.Bytes()
	if !bytes.HasPrefix(raw, []byte("P2L-INDEX\n")) {
		t.Fatalf("missing P2L-INDEX header: %q", raw)
	}
	r := bytes.NewReader(raw[len("P2L-INDEX\n"):])
	firstRev, _ := binary.ReadUvarint(r)
	fileSize, _ := binary.ReadUvarint(r)
	pSize, _ := binary.ReadUvarint(r)
	pageCount, err := binary.ReadUvarint(r)
	if err != nil || firstRev != 1 || fileSize != 0 || pSize != 1 || pageCount != 1 {
		t.Fatalf("zero-data P2L header = (rev=%d, size=%d, pageSize=%d, pages=%d, err=%v), want (1, 0, 1, 1, nil)",
			firstRev, fileSize, pSize, pageCount, err)
	}

	// 2. Invalid pageSize / dataSize and overflowing entry.item / entry.kind fail closed.
	var scratch bytes.Buffer
	if _, err = appendEncodedL2P(&scratch, 1, map[int64]int64{1: 0}, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedL2P(pageSize=0) = %v, want ErrFSCorrupt", err)
	}
	if _, err = appendEncodedP2L(&scratch, 1, -1, nil, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedP2L(dataSize=-1) = %v, want ErrFSCorrupt", err)
	}
	if _, err = appendEncodedP2L(&scratch, 1, 10, []p2lEntry{{
		offset: 0, size: 10, kind: p2lNodeRevision, item: (math.MaxInt64 >> p2lItemShift) + 1, revision: 1,
	}}, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedP2L(item overflow) = %v, want ErrFSCorrupt", err)
	}
	for _, badKind := range []uint64{p2lChanges + 1, 99} {
		if _, err = appendEncodedP2L(&scratch, 1, 10, []p2lEntry{{
			offset: 0, size: 10, kind: badKind, item: 1, revision: 1,
		}}, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedP2L(kind=%d) = %v, want ErrFSCorrupt", badKind, err)
		}
	}

	// 3. permanentIDPart guards invalid base-36 and uint64 addition overflow on legacy start != 0.
	builder := &commitBuilder{revision: 5}
	if got, pErr := builder.permanentIDPart("_a", 0); pErr != nil || got != "a-5" {
		t.Fatalf("permanentIDPart(modern) = (%q, %v), want ('a-5', nil)", got, pErr)
	}
	if _, pErr := builder.permanentIDPart("_5", math.MaxUint64-2); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("permanentIDPart(uint64 overflow) = %v, want ErrFSCorrupt", pErr)
	}
	if _, pErr := builder.permanentIDPart("_!bad", 10); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("permanentIDPart(invalid base-36) = %v, want ErrFSCorrupt", pErr)
	}

	// 4. commitBuilder.buildNode rejects corrupt MaxInt64 / negative predecessor counts,
	// and commitBuilder.nodeRecord round-trips cleanly via parseNodeRevision.
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txHandle, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txHandle.(*Transaction)
	defer func() { _ = tx.Abort(ctx) }()

	cb := &commitBuilder{transaction: tx, revision: 1, nodes: make(map[*txnNode]*commitNode)}
	for _, badCount := range []int64{math.MaxInt64, -1} {
		badNode := &txnNode{
			kind:        svn.NodeFile,
			createdPath: "/bad.txt",
			copyFromRev: svn.InvalidRevnum,
			baseNode:    NodeRevision{ID: ID{Node: "1", Copy: "0", Revision: 0, Item: 2}, Kind: svn.NodeFile, Count: badCount},
		}
		if bErr := cb.buildNode(ctx, badNode); !errors.Is(bErr, svn.ErrFSCorrupt) {
			t.Fatalf("buildNode(count=%d) = %v, want ErrFSCorrupt", badCount, bErr)
		}
	}

	validNode := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/a.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:           ID{Node: "1a", Copy: "0", Revision: 0, Item: 3},
			Kind:         svn.NodeFile,
			Count:        4,
			CopyRootRev:  0,
			CopyRootPath: "/trunk",
		},
	}
	validInfo := &commitNode{
		id: ID{Node: "1a", Copy: "0", Revision: 1, Item: 5},
		text: &Representation{
			Revision: 1, Item: 4, Length: 10, ExpandedSize: 10,
			MD5: "098f6bcd4621d373cade4e832627b4f6", SHA1: "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3", Uniquifier: "0-0/_1",
		},
		properties: &Representation{
			Revision: 1, Item: 6, Length: 4, ExpandedSize: 4,
			MD5: "098f6bcd4621d373cade4e832627b4f6", SHA1: "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		},
		mergeinfoCount: 1,
		mergeinfoHere:  true,
	}
	parsed, err := parseNodeRevision(cb.nodeRecord(validNode, validInfo))
	if err != nil {
		t.Fatalf("parseNodeRevision(commit nodeRecord) = %v", err)
	}
	// Format 8 strips SHA1 on property representations in nodeRecord.
	if parsed.ID != validInfo.id || parsed.Count != 5 || parsed.Properties == nil || parsed.Properties.SHA1 != "" {
		t.Fatalf("parsed commit nodeRecord = %+v, props=%+v", parsed, parsed.Properties)
	}
}

// --- commit_locks_open_conformity_test.go ---

func TestLegacyFormat3OpenTxnDirDeleteEnforcesDescendantLocks(t *testing.T) {
	t.Parallel()
	ctx := fsaccess.WithUser(t.Context(), "alice")
	dir := filepath.Join(t.TempDir(), "repo-fmt3")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 3, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// r1: create /dir/sub/locked.txt
	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/dir", "/dir/sub"} {
		if mkErr := r1.MakeDir(ctx, d); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	if err = r1.MakeFile(ctx, "/dir/sub/locked.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/dir/sub/locked.txt", bytes.NewReader([]byte("v1\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	lk, err := fsys.Lock(ctx, "/dir/sub/locked.txt", fsaccess.NewLockToken(), "alice", "protect", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}

	// Start a format-3 transaction deleting "/dir" (on-disk changes omits "-dir"),
	// then reopen via OpenTxn so change.NodeKind is NodeUnknown.
	t2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := t2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.Delete(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}

	resumed, err := fsys.OpenTxn(ctx, t2.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, commitErr := resumed.Commit(ctx, nil, false); !errors.Is(commitErr, svn.ErrFSBadLockToken) {
		t.Fatalf("reopened format-3 dir Delete Commit without lock token = %v, want ErrFSBadLockToken", commitErr)
	}

	// Supplying the descendant lock token allows the reopened commit to succeed
	// and releases the lock on disk.
	resumedWithToken, err := fsys.OpenTxn(ctx, t2.Name())
	if err != nil {
		t.Fatal(err)
	}
	rev, err := resumedWithToken.Commit(ctx, map[string]string{"/dir/sub/locked.txt": lk.Token}, false)
	if err != nil || rev != 2 {
		t.Fatalf("reopened Commit with lock token = (%d, %v), want (2, nil)", rev, err)
	}
	afterLock, err := fsys.GetLock(ctx, "/dir/sub/locked.txt")
	if err != nil || afterLock != nil {
		t.Fatalf("expected descendant lock released after Commit(keepLocks=false), got (%+v, %v)", afterLock, err)
	}
}

func TestPostCommitUnlockPreservesChildLockIndexes(t *testing.T) {
	t.Parallel()
	ctx := fsaccess.WithUser(t.Context(), "alice")
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/dir/a.txt", "/dir/b.txt"} {
		if mkErr := r1.MakeFile(ctx, f); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := r1.ApplyText(ctx, f, bytes.NewReader([]byte("seed\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Lock "/dir" (with CheckRevision=false) AND "/dir/a.txt" + "/dir/b.txt".
	batch := []fsapi.BatchLockTarget{
		{Path: "/dir", Token: fsaccess.NewLockToken()},
		{Path: "/dir/a.txt", Token: fsaccess.NewLockToken(), Revision: 1, CheckRevision: true},
		{Path: "/dir/b.txt", Token: fsaccess.NewLockToken(), Revision: 1, CheckRevision: true},
	}
	res, err := fsys.LockBatch(ctx, batch, "alice", "all", time.Time{}, false)
	if err != nil || res[0].Err != nil || res[1].Err != nil || res[2].Err != nil {
		t.Fatalf("LockBatch = (%+v, %v)", res, err)
	}

	// Modify properties on "/dir" and text on "/dir/a.txt" with keepLocks=false,
	// leaving "/dir/b.txt" untouched. Releasing "/dir"'s own lock must preserve
	// "/dir/b.txt" in "/dir"'s children digest index!
	t2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := t2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.ChangeNodeProp(ctx, "/dir", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/dir/a.txt", bytes.NewReader([]byte("next\n"))); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{
		"/dir":       res[0].Lock.Token,
		"/dir/a.txt": res[1].Lock.Token,
	}
	if _, err = t2.Commit(ctx, tokens, false); err != nil {
		t.Fatalf("Commit(keepLocks=false) = %v", err)
	}

	remaining, err := fsys.GetLocks(ctx, "/dir", svn.DepthInfinity)
	if err != nil {
		t.Fatalf("GetLocks(/dir) = %v", err)
	}
	if len(remaining) != 1 || remaining["/dir/b.txt"] == nil {
		t.Fatalf("remaining locks under /dir = %v, want only /dir/b.txt", remaining)
	}

	// If leaf lock removal/rewrite fails during best-effort post-commit cleanup,
	// its digest must NOT be stripped from ancestor indexes (review comment 5089805253).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		bShardDir := filepath.Dir(fsys.lockPath(lockDigest("/dir/b.txt")))
		if chmodErr := os.Chmod(bShardDir, 0o500); chmodErr != nil {
			t.Fatal(chmodErr)
		}
		fsys.releaseCommittedLocks(map[string]*svn.Lock{"/dir/b.txt": res[2].Lock})
		if chmodErr := os.Chmod(bShardDir, 0o755); chmodErr != nil {
			t.Fatal(chmodErr)
		}
		stillIndexed, getErr := fsys.GetLocks(ctx, "/", svn.DepthInfinity)
		if getErr != nil || stillIndexed["/dir/b.txt"] == nil {
			t.Fatalf("failed leaf removal unindexed active lock: (%v, %v)", stillIndexed, getErr)
		}
	}
}

func TestParseLeadingInt64ZeroAllocAndBaseNodeUnchanged(t *testing.T) {
	sample := []byte("987654\n")
	allocs := testing.AllocsPerRun(50, func() {
		n, err := parseLeadingInt64(sample)
		if err != nil || n != 987654 {
			t.Fatalf("parseLeadingInt64 = (%d, %v)", n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("parseLeadingInt64 allocs/op = %v, want 0", allocs)
	}
	t.Parallel()

	if n, err := parseLeadingInt64([]byte("42 1a 2b\n")); err != nil || n != 42 {
		t.Fatalf("parseLeadingInt64(legacy current) = (%d, %v), want (42, nil)", n, err)
	}
	if n, err := parseLeadingInt64([]byte("-1\n")); err != nil || n != -1 {
		t.Fatalf("parseLeadingInt64(-1) = (%d, %v), want (-1, nil)", n, err)
	}
	for _, bad := range [][]byte{
		[]byte("+5\n"),
		[]byte("5\x00\n"),
		[]byte("\x005\n"),
		[]byte("invalid\n"),
	} {
		if _, err := parseLeadingInt64(bad); !errors.Is(err, strconv.ErrSyntax) {
			t.Fatalf("parseLeadingInt64(%q) = %v, want strconv.ErrSyntax", bad, err)
		}
	}

	// BaseNodeUnchanged fast-path and cross-revision comparison.
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for revIdx := range 2 {
		tx, txErr := fsys.BeginTxn(ctx, svn.Revnum(revIdx))
		if txErr != nil {
			t.Fatal(txErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if revIdx == 0 {
			if err = tr.MakeFile(ctx, "/same.txt"); err != nil {
				t.Fatal(err)
			}
			if err = tr.MakeFile(ctx, "/changed.txt"); err != nil {
				t.Fatal(err)
			}
		}
		if err = tr.ApplyText(ctx, "/changed.txt", bytes.NewReader([]byte("v"+strconv.Itoa(revIdx)))); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	tx3, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx3.Abort(ctx) }()
	tr3, err := tx3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot := tr3.(*TxnRoot)

	if same, bErr := txnRoot.BaseNodeUnchanged(ctx, "/changed.txt", 2); bErr != nil || !same {
		t.Fatalf("BaseNodeUnchanged(same base rev) = (%v, %v), want (true, nil)", same, bErr)
	}
	if _, bErr := txnRoot.BaseNodeUnchanged(ctx, "/missing.txt", 2); !errors.Is(bErr, svn.ErrFSNotFound) {
		t.Fatalf("BaseNodeUnchanged(missing) = %v, want ErrFSNotFound", bErr)
	}
	if same, bErr := txnRoot.BaseNodeUnchanged(ctx, "/same.txt", 1); bErr != nil || !same {
		t.Fatalf("BaseNodeUnchanged(/same.txt vs r1) = (%v, %v), want (true, nil)", same, bErr)
	}
	if same, bErr := txnRoot.BaseNodeUnchanged(ctx, "/changed.txt", 1); bErr != nil || same {
		t.Fatalf("BaseNodeUnchanged(/changed.txt vs r1) = (%v, %v), want (false, nil)", same, bErr)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, bErr := txnRoot.BaseNodeUnchanged(canceledCtx, "/same.txt", 2); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("BaseNodeUnchanged(canceled) = %v, want context.Canceled", bErr)
	}
}

// --- commit_revprops_pool_conformity_test.go ---

func TestCommitSlabDirEncodingSharedPropsAndRevpropUpdateConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. Commit a directory mixing newly added files/dirs and shared property
	// representations across multiple nodes in the same transaction (verifying
	// pooled buildProperties / container prop-sharing clone safety).
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		fp := "/dir/file-" + strconv.Itoa(i) + ".txt"
		if err = r1.MakeFile(ctx, fp); err != nil {
			t.Fatal(err)
		}
		// Identical properties on even files exercise intra-txn b.props sharing;
		// distinct properties on odd files ensure pooled buffers never alias.
		propVal := "native"
		if i%2 == 1 {
			propVal = "LF-" + strconv.Itoa(i)
		}
		if err = r1.ChangeNodeProp(ctx, fp, "svn:eol-style", []byte(propVal)); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, fp, bytes.NewReader([]byte("line-"+strconv.Itoa(i)+"\n"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// 2. Second commit modifies one child inside /dir (exercising mixed immutable
	// base IDs + dirty .t<txn> IDs in putNode and buildDirectory) and reopens via OpenTxn.
	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/dir/extra.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ChangeNodeProp(ctx, "/dir/file-0.txt", "svn:eol-style", []byte("CRLF")); err != nil {
		t.Fatal(err)
	}
	resumed, err := fsys.OpenTxn(ctx, tx2.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = resumed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Verify FSFS logical indexes, all directory entries, and distinct/shared properties.
	if err = fsys.Verify(ctx, 0, 2); err != nil {
		t.Fatalf("Verify(0..2): %v", err)
	}
	snap, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := snap.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 13 {
		t.Fatalf("DirEntries(/dir) = (%d, %v), want 13", len(entries), err)
	}
	for i := range 12 {
		fp := "/dir/file-" + strconv.Itoa(i) + ".txt"
		props, pErr := snap.NodeProps(ctx, fp)
		if pErr != nil {
			t.Fatal(pErr)
		}
		want := "native"
		if i == 0 {
			want = "CRLF"
		} else if i%2 == 1 {
			want = "LF-" + strconv.Itoa(i)
		}
		if got := string(props["svn:eol-style"]); got != want {
			t.Fatalf("NodeProps(%s) svn:eol-style = %q, want %q", fp, got, want)
		}
	}

	// 3. ChangeRevisionProp on loose revprop uses pooled scratch buffer cleanly.
	if err = fsys.ChangeRevisionProp(ctx, 2, "svn:log", []byte("updated log message"), nil, true); err != nil {
		t.Fatal(err)
	}
	revProps, err := fsys.RevisionProps(ctx, 2)
	if err != nil || string(revProps["svn:log"]) != "updated log message" {
		t.Fatalf("RevisionProps(2) = (%v, %v)", revProps, err)
	}

	// 4. detachTxnScratchBytes clones small buffers for pool reuse and transfers
	// oversized (> maxPooledTxnHashCap) backing arrays without copying.
	small := acquireTxnScratchBuf()
	small.WriteString("hello")
	smallRaw := small.Bytes()
	smallDetached := detachTxnScratchBytes(small)
	if string(smallDetached) != "hello" || &smallDetached[0] == &smallRaw[0] {
		t.Fatal("expected small detachTxnScratchBytes to clone before returning buf to pool")
	}

	large := acquireTxnScratchBuf()
	large.Write(bytes.Repeat([]byte("x"), maxPooledTxnHashCap+128))
	largeFirst := &large.Bytes()[0]
	largeDetached := detachTxnScratchBytes(large)
	if len(largeDetached) != maxPooledTxnHashCap+128 || &largeDetached[0] != largeFirst || cap(largeDetached) != len(largeDetached) {
		t.Fatal("expected oversized detachTxnScratchBytes to transfer clipped slice without copying")
	}
}

// --- commit_txn_nofollow_bounds_conformity_test.go ---

func TestCommitOverflowFinalizeConfinementAndAssignCopyIDsFastPath(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Corrupt db/current == math.MaxInt64 fails Commit cleanly with ErrFSCorrupt
	// instead of silently wrapping youngest+1 to math.MinInt64.
	repoOv := filepath.Join(t.TempDir(), "commit-overflow")
	fsOv, err := Create(ctx, repoOv, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(ov): %v", err)
	}
	fsOv.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsOv) })

	txOv, err := fsOv.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(ov): %v", err)
	}
	rOv, err := txOv.Root(ctx)
	if err != nil {
		t.Fatalf("Root(ov): %v", err)
	}
	if err = rOv.MakeDir(ctx, "/d"); err != nil {
		t.Fatalf("MakeDir(ov): %v", err)
	}
	// Advance transaction base and db/current to math.MaxInt64 to test overflow guard.
	txOv.(*Transaction).base = math.MaxInt64
	if err = os.WriteFile(filepath.Join(repoOv, "db", "current"), []byte(strconv.FormatInt(math.MaxInt64, 10)+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(current MaxInt64): %v", err)
	}
	if _, cErr := txOv.Commit(ctx, nil, false); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("Commit(current=MaxInt64) = %v, want ErrFSCorrupt", cErr)
	}

	// 2. finalize confines statPreviousRevPerm under <repo>/db and rejects non-regular previous revisions.
	verifyFinalizePreviousRevConfinement(t)

	// 3. releaseCommittedLocks shares one dbRoot across multi-lock commits while
	// preserving sibling lock children, and assignCopyIDs uses child.base.ancestorRoot
	// without re-reading db/current on every unmodified ancestor directory.
	verifyReleaseCommittedLocksAndAssignCopyIDsFastPath(t)
}

func verifyFinalizePreviousRevConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "finalize-confine")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeDir(ctx, "/dir"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}

	r0Path := fsys.unpackedRevisionPath(0)
	_ = os.Chmod(r0Path, 0o600)
	if err = os.Remove(r0Path); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if err = os.Mkdir(r0Path, 0o755); err != nil {
		t.Fatalf("Mkdir(r0): %v", err)
	}
	if _, cErr := tx.Commit(ctx, nil, false); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("Commit(directory at r0) = %v, want ErrFSCorrupt", cErr)
	}

	// In-root symlink at db/revs/0/0 (pointing to another regular file inside db/)
	// and symlinked intermediate shard directory db/revs/0 must both be rejected
	// with ErrFSCorrupt rather than inheriting a substituted file's mode.
	if err = os.Remove(r0Path); err != nil {
		t.Fatalf("Remove(r0 dir): %v", err)
	}
	if symErr := os.Symlink("../../current", r0Path); symErr == nil {
		if _, permErr := fsys.statPreviousRevPerm(r0Path); !errors.Is(permErr, svn.ErrFSCorrupt) {
			t.Fatalf("statPreviousRevPerm(in-root symlink r0 -> ../../current) = %v, want ErrFSCorrupt", permErr)
		}
	}
	shard0 := filepath.Dir(r0Path)
	decoyShard := filepath.Join(repoDir, "db", "revs", "decoy-shard")
	if err = os.MkdirAll(decoyShard, 0o755); err != nil {
		t.Fatalf("MkdirAll(decoyShard): %v", err)
	}
	if err = os.WriteFile(filepath.Join(decoyShard, "0"), []byte("x"), 0o666); err != nil {
		t.Fatalf("WriteFile(decoyShard/0): %v", err)
	}
	if err = os.RemoveAll(shard0); err != nil {
		t.Fatalf("RemoveAll(shard0): %v", err)
	}
	if symErr := os.Symlink("decoy-shard", shard0); symErr == nil {
		if _, permErr := fsys.statPreviousRevPerm(r0Path); !errors.Is(permErr, svn.ErrFSCorrupt) {
			t.Fatalf("statPreviousRevPerm(symlinked shard dir db/revs/0) = %v, want ErrFSCorrupt", permErr)
		}
	}
}

func verifyReleaseCommittedLocksAndAssignCopyIDsFastPath(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "locks-and-copyids")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	for _, d := range []string{"/a", "/a/b", "/a/b/c"} {
		if err = r1.MakeDir(ctx, d); err != nil {
			t.Fatalf("MakeDir(%s): %v", d, err)
		}
	}
	for _, f := range []string{"/a/b/c/f1.txt", "/a/b/c/f2.txt", "/a/b/c/keep.txt"} {
		if err = r1.MakeFile(ctx, f); err != nil {
			t.Fatalf("MakeFile(%s): %v", f, err)
		}
		if err = r1.ApplyText(ctx, f, strings.NewReader("initial\n")); err != nil {
			t.Fatalf("ApplyText(%s): %v", f, err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	lk1, err := fsys.Lock(ctx, "/a/b/c/f1.txt", "", "alice", "", time.Time{}, false)
	if err != nil {
		t.Fatalf("Lock(f1): %v", err)
	}
	lk2, err := fsys.Lock(ctx, "/a/b/c/f2.txt", "", "alice", "", time.Time{}, false)
	if err != nil {
		t.Fatalf("Lock(f2): %v", err)
	}
	lkKeep, err := fsys.Lock(ctx, "/a/b/c/keep.txt", "", "alice", "", time.Time{}, false)
	if err != nil {
		t.Fatalf("Lock(keep): %v", err)
	}

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}

	// Temporarily remove db/current while calling MakeFile deep under /a/b/c:
	// assignCopyIDs uses child.base.ancestorRoot(ctx, 0) rather than calling
	// YoungestRevision (db/current) on every unmodified ancestor directory.
	curPath := filepath.Join(repoDir, "db", "current")
	savedCur := testutil.ReadFile(t, curPath)
	if err = os.Remove(curPath); err != nil {
		t.Fatalf("Remove(current): %v", err)
	}
	mkErr := r2.MakeFile(ctx, "/a/b/c/added.txt")
	if wErr := os.WriteFile(curPath, savedCur, 0o600); wErr != nil {
		t.Fatalf("restore current: %v", wErr)
	}
	if mkErr != nil {
		t.Fatalf("MakeFile(deep path without db/current) = %v, want nil via ancestorRoot fast-path", mkErr)
	}

	if err = r2.ApplyText(ctx, "/a/b/c/f1.txt", strings.NewReader("u1\n")); err != nil {
		t.Fatalf("ApplyText(f1): %v", err)
	}
	if err = r2.ApplyText(ctx, "/a/b/c/f2.txt", strings.NewReader("u2\n")); err != nil {
		t.Fatalf("ApplyText(f2): %v", err)
	}
	tokens := map[string]string{
		"/a/b/c/f1.txt": lk1.Token,
		"/a/b/c/f2.txt": lk2.Token,
	}
	if _, err = tx2.Commit(ctx, tokens, false); err != nil {
		t.Fatalf("Commit(r2 releasing 2 locks): %v", err)
	}

	remaining, err := fsys.GetLocks(ctx, "/", svn.DepthInfinity)
	if err != nil || len(remaining) != 1 || remaining["/a/b/c/keep.txt"] == nil || remaining["/a/b/c/keep.txt"].Token != lkKeep.Token {
		t.Fatalf("GetLocks after commit lock release = (%v, %v), want only /a/b/c/keep.txt", remaining, err)
	}
	_, rootChildren, err := readLockFile(fsys.lockPath(lockDigest("/")))
	if err != nil || len(rootChildren) != 1 || rootChildren[0] != lockDigest("/a/b/c/keep.txt") {
		t.Fatalf("root lock index children after commit lock release = (%v, %v), want [%s]", rootChildren, err, lockDigest("/a/b/c/keep.txt"))
	}
}

func TestTxnOpenRetryCanceledContext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "txn-canceled")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIfc, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tx := txIfc.(*Transaction)
	defer func() { _ = tx.Abort(ctx) }()

	// Pre-canceled context aborts openDBRelativeWithCtx and openDBRootFileWithRetry immediately.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := tx.openDBRelativeWithCtx(cCtx.Done(), cCtx.Err, tx.txnFileRelative("node.0.0")); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("openDBRelativeWithCtx(canceled) = %v, want context.Canceled", cErr)
	}
	if _, _, cErr := openDBRootFileWithRetry(cCtx.Done(), cCtx.Err, fsys, "txn-current", os.O_RDONLY); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("openDBRootFileWithRetry(canceled) = %v, want context.Canceled", cErr)
	}
	if _, _, cErr := tx.openProtorevWritable(cCtx, os.O_RDWR); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("openProtorevWritable(canceled) = %v, want context.Canceled", cErr)
	}
	if cErr := tx.appendText(cCtx, &txnNode{}, strings.NewReader("x")); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("appendText(canceled) = %v, want context.Canceled", cErr)
	}
}

// --- l2p_changes_conformity_test.go ---

var errSyntheticDiskIO = errors.New("synthetic disk I/O failure")

type faultAtReaderAt struct {
	data      []byte
	failAtOff int64
}

func (f *faultAtReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.failAtOff && off < int64(len(f.data)) {
		return 0, errSyntheticDiskIO
	}
	if off < 0 || off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type failAfterBytesReader struct {
	data []byte
	pos  int
	fail int
}

func (r *failAfterBytesReader) Read(p []byte) (int, error) {
	if r.pos >= r.fail {
		return 0, errSyntheticDiskIO
	}
	rem := min(len(p), r.fail-r.pos, len(r.data)-r.pos)
	if rem <= 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:r.pos+rem])
	r.pos += n
	return n, nil
}

// TestL2PAndChangesIOErrorPreservationAndContextConformity verifies:
//   - readHeader and readPage preserve underlying non-EOF OS ReadAt I/O errors
//     instead of misreporting them as svn.ErrFSCorrupt, while still reporting
//     svn.ErrFSCorrupt on truncated/overflowing/trailing L2P bytes.
//   - scanChanges preserves non-EOF reader I/O errors on both header and
//     copyfrom lines while mapping bufio.ErrTooLong to svn.ErrFSCorrupt.
//   - readChanges and scanChanges honor context cancellation and handle CRLF,
//     terminating blank lines, and missing copyfrom lines identically.
func TestL2PAndChangesIOErrorPreservationAndContextConformity(t *testing.T) {
	t.Parallel()

	verifyL2PIOErrorVsCorruption(t)
	verifyChangesIOErrorContextAndParity(t)
	verifyNodeOriginsNonRegularGuards(t)
}

func verifyL2PIOErrorVsCorruption(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	r0Bytes, err := os.ReadFile(fsys.unpackedRevisionPath(0))
	if err != nil {
		t.Fatal(err)
	}
	footer, err := parseLogicalFooter(r0Bytes)
	if err != nil {
		t.Fatal(err)
	}

	// 1. I/O failure inside L2P header section preserves errSyntheticDiskIO (not ErrFSCorrupt).
	faultHdr := &faultAtReaderAt{data: r0Bytes, failAtOff: footer.l2pOffset}
	_, hdrErr := readHeader(ctx, faultHdr, int64(len(r0Bytes)), 0, 1)
	if !errors.Is(hdrErr, errSyntheticDiskIO) || errors.Is(hdrErr, svn.ErrFSCorrupt) {
		t.Fatalf("readHeader(disk I/O error) = %v, want errSyntheticDiskIO without ErrFSCorrupt", hdrErr)
	}

	// 2. Valid header + I/O failure inside L2P page body preserves errSyntheticDiskIO.
	validHdr, err := readHeader(ctx, bytes.NewReader(r0Bytes), int64(len(r0Bytes)), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	page0 := validHdr.revisions[0][0]
	faultPage := &faultAtReaderAt{data: r0Bytes, failAtOff: page0.offset}
	_, pageErr := validHdr.readPage(ctx, faultPage, page0)
	if !errors.Is(pageErr, errSyntheticDiskIO) || errors.Is(pageErr, svn.ErrFSCorrupt) {
		t.Fatalf("readPage(disk I/O error) = %v, want errSyntheticDiskIO without ErrFSCorrupt", pageErr)
	}

	// 3. Trailing byte in L2P page still fails with ErrFSCorrupt ("L2P page size mismatch").
	corruptTrailingPage := l2pPage{offset: page0.offset, size: page0.size + 1, entries: page0.entries}
	if _, trailErr := validHdr.readPage(ctx, bytes.NewReader(r0Bytes), corruptTrailingPage); !errors.Is(trailErr, svn.ErrFSCorrupt) || !strings.Contains(trailErr.Error(), "L2P page size mismatch") {
		t.Fatalf("readPage(trailing byte) = %v, want ErrFSCorrupt L2P page size mismatch", trailErr)
	}
}

func verifyChangesIOErrorContextAndParity(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	sample := []byte("0.0.r1/4 add-file true false false /a.txt\r\n\r\n0.0.r1/5 modify-file true true true /b.txt\r\n1 /src.txt\r\n\r\n")
	fromSlice, err := readChanges(ctx, sample, nil)
	if err != nil {
		t.Fatalf("readChanges(CRLF) = %v", err)
	}
	fromStream, err := scanChanges(ctx, bytes.NewReader(sample))
	if err != nil {
		t.Fatalf("scanChanges(CRLF) = %v", err)
	}
	if len(fromSlice) != 2 || fromSlice["/a.txt"] != fromStream["/a.txt"] || fromSlice["/b.txt"] != fromStream["/b.txt"] {
		t.Fatalf("slice vs stream mismatch: %+v vs %+v", fromSlice, fromStream)
	}

	// Missing copyfrom line fails with ErrFSCorrupt in both parsers.
	truncated := []byte("0.0.r1/4 add-file true false /only-one-line.txt\n")
	if _, sErr := readChanges(ctx, truncated, nil); !errors.Is(sErr, svn.ErrFSCorrupt) {
		t.Fatalf("readChanges(missing copyfrom) = %v, want ErrFSCorrupt", sErr)
	}
	if _, rErr := scanChanges(ctx, bytes.NewReader(truncated)); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("scanChanges(missing copyfrom) = %v, want ErrFSCorrupt", rErr)
	}

	// I/O failure at start, mid-header token ("0.0"), start of copyfrom, and
	// mid-copyfrom token ("1") in scanChanges all preserve errSyntheticDiskIO.
	line1Len := len("0.0.r1/4 add-file true false false /a.txt\r\n\r\n0.0.r1/5 modify-file true true true /b.txt\r\n")
	for _, failAt := range []int{0, 3, len("0.0.r1/4 add-file true false false /a.txt\r\n"), line1Len + 1} {
		_, ioErr := scanChanges(ctx, &failAfterBytesReader{data: sample, fail: failAt})
		if !errors.Is(ioErr, errSyntheticDiskIO) || errors.Is(ioErr, svn.ErrFSCorrupt) {
			t.Fatalf("scanChanges(failAt=%d) = %v, want errSyntheticDiskIO without ErrFSCorrupt", failAt, ioErr)
		}
	}

	// Canceled context fails on empty reader, non-empty stream, and blank-line txn changes.
	var manyBuf bytes.Buffer
	for i := range 80 {
		manyBuf.WriteString("0.0.r1/4 add-file true false /f" + strconv.Itoa(i) + "\n\n")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := scanChanges(canceledCtx, bytes.NewReader(nil)); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("scanChanges(canceled empty reader) = %v, want context.Canceled", cErr)
	}
	if _, cErr := readChanges(canceledCtx, manyBuf.Bytes(), nil); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("readChanges(canceled) = %v, want context.Canceled", cErr)
	}
	if _, cErr := scanChanges(canceledCtx, bytes.NewReader(manyBuf.Bytes())); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("scanChanges(canceled) = %v, want context.Canceled", cErr)
	}
	// Cancel mid-scan across blank lines when root != nil (transaction changes).
	blankTxnChanges := bytes.Repeat([]byte("\n"), 128)
	dummyTxn := &Transaction{filesystem: &FS{format: Format{Number: 8}}, changes: make(map[string]fsapi.PathChange)}
	if _, cErr := readChanges(canceledCtx, blankTxnChanges, &TxnRoot{transaction: dummyTxn}); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("readChanges(canceled blank txn lines) = %v, want context.Canceled", cErr)
	}
	// CRLF line-length boundary parity: with maxLine=48, a CRLF line of 47 content
	// bytes (49 raw bytes with "\r\n") must fail with bufio.ErrTooLong in BOTH
	// readChangesWithMaxLine and scanChangesWithMaxLine, whereas 46 content bytes
	// (48 raw bytes with "\r\n") must succeed in BOTH.
	const testMaxLine = 48
	prefix := "0.0.r1/4 add-file true false /"
	okPathLen := testMaxLine - 2 - len(prefix) // + "\r\n" == 48 raw bytes
	okCRLF := []byte(prefix + strings.Repeat("a", okPathLen) + "\r\n\r\n\r\n")
	if _, bErr := readChangesWithMaxLine(ctx, okCRLF, nil, testMaxLine); bErr != nil {
		t.Fatalf("readChangesWithMaxLine(exact CRLF boundary) = %v", bErr)
	}
	if _, bErr := scanChangesWithMaxLine(ctx, bytes.NewReader(okCRLF), testMaxLine); bErr != nil {
		t.Fatalf("scanChangesWithMaxLine(exact CRLF boundary) = %v", bErr)
	}
	overCRLF := []byte(prefix + strings.Repeat("a", okPathLen+1) + "\r\n\r\n\r\n")
	if _, oErr := readChangesWithMaxLine(ctx, overCRLF, nil, testMaxLine); !errors.Is(oErr, svn.ErrFSCorrupt) || !errors.Is(oErr, bufio.ErrTooLong) {
		t.Fatalf("readChangesWithMaxLine(CRLF maxLine-1 content) = %v, want ErrFSCorrupt+ErrTooLong", oErr)
	}
	if _, oErr := scanChangesWithMaxLine(ctx, bytes.NewReader(overCRLF), testMaxLine); !errors.Is(oErr, svn.ErrFSCorrupt) || !errors.Is(oErr, bufio.ErrTooLong) {
		t.Fatalf("scanChangesWithMaxLine(CRLF maxLine-1 content) = %v, want ErrFSCorrupt+ErrTooLong", oErr)
	}
}

func verifyNodeOriginsNonRegularGuards(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "legacy-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/legacy.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Replace db/node-origins/0 with a directory: NodeOrigin must fail with ErrFSCorrupt.
	shard0 := filepath.Join(repoDir, "db", "node-origins", "0")
	if err = os.MkdirAll(shard0, 0o750); err != nil {
		t.Fatal(err)
	}
	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r1.NodeOrigin(ctx, "/legacy.txt"); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("NodeOrigin(directory at db/node-origins/0) = %v, want ErrFSCorrupt not a regular file", err)
	}
	if runtime.GOOS != "windows" {
		if err = os.RemoveAll(shard0); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink("/dev/null", shard0); err != nil {
			t.Fatal(err)
		}
		if _, err = r1.NodeOrigin(ctx, "/legacy.txt"); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("NodeOrigin(/dev/null symlink at db/node-origins/0) = %v, want ErrFSCorrupt not a regular file", err)
		}
	}
}

// --- l2p_representation_bounds_conformity_test.go ---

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

// --- verify_p2l_stream_conformity_test.go ---

func TestVerifyStreamingP2LAndAddressableIndexBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Multi-page P2L streaming verification (1 KiB P2L pages, 4-entry L2P pages).
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte("[io]\np2l-page-size = 1\nl2p-page-size = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	tx, err := reopened.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		p := fmt.Sprintf("/item-%02d.txt", i)
		if err = tr.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = tr.ApplyText(ctx, p, bytes.NewReader(bytes.Repeat([]byte("abcd"), 300))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = reopened.Verify(ctx, 0, 1); err != nil {
		t.Fatalf("Verify(multi-page P2L+L2P) = %v", err)
	}

	// 2. parseP2LSection rejects short markers, truncated page bodies, and trailing bytes.
	if _, pErr := parseP2LSection(ctx, bytes.NewReader([]byte("P2L")), 3, 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "missing P2L index marker") {
		t.Fatalf("parseP2LSection(short marker) = %v, want ErrFSCorrupt('missing P2L index marker')", pErr)
	}

	var tmp [binary.MaxVarintLen64]byte
	buildP2L := func(pageSizeHeader uint64, extraPayload []byte) []byte {
		var b bytes.Buffer
		b.WriteString(p2lIndexMarker)
		b.Write(tmp[:binary.PutUvarint(tmp[:], 0)])              // firstRevision = 0
		b.Write(tmp[:binary.PutUvarint(tmp[:], 8)])              // declaredSize = 8
		b.Write(tmp[:binary.PutUvarint(tmp[:], 8)])              // pageSize = 8 (1 page)
		b.Write(tmp[:binary.PutUvarint(tmp[:], 1)])              // pageCount = 1
		b.Write(tmp[:binary.PutUvarint(tmp[:], pageSizeHeader)]) // encoded page size
		b.Write(extraPayload)
		return b.Bytes()
	}
	truncP2L := buildP2L(10, []byte{0, 8, 0, 0, 0})
	if _, pErr := parseP2LSection(ctx, bytes.NewReader(truncP2L), int64(len(truncP2L)), 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "truncated P2L page") {
		t.Fatalf("parseP2LSection(truncated page) = %v, want ErrFSCorrupt('truncated P2L page')", pErr)
	}
	extraP2L := buildP2L(5, []byte{0, 8, 0, 0, 0, 0xff})
	if _, pErr := parseP2LSection(ctx, bytes.NewReader(extraP2L), int64(len(extraP2L)), 8, 0); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "P2L page size mismatch") {
		t.Fatalf("parseP2LSection(trailing byte) = %v, want ErrFSCorrupt('P2L page size mismatch')", pErr)
	}

	// 3. P2L header rejects pageSize > math.MaxInt (1<<63) on an otherwise
	// complete 1-page header (including its encoded page-size entry).
	var hugeP2L bytes.Buffer
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 0)])     // firstRevision = 0
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 8)])     // declaredSize = 8
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 1<<63)]) // pageSize > math.MaxInt
	hugeP2L.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // pageCount = 1
	hugeP2L.WriteByte(0)                                  // page 0 encoded size = 0
	hugeReader := newSliceVarintReader(hugeP2L.Bytes())
	if _, _, hErr := hugeReader.readP2LHeader(ctx, 8, 0); !errors.Is(hErr, svn.ErrFSCorrupt) || !strings.Contains(hErr.Error(), "invalid P2L page size") {
		t.Fatalf("readP2LHeader(pageSize=1<<63) = %v, want ErrFSCorrupt('invalid P2L page size')", hErr)
	}

	// 4. L2P readHeader rejects pageSize > uint64(math.MaxInt)/l2pEntrySizeBytes
	// on an otherwise complete, valid 1-entry L2P section.
	var l2pSec bytes.Buffer
	l2pSec.WriteString(l2pIndexMarker)
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 0)])     // start rev = 0
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1<<62)]) // power-of-two > MaxInt/8
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // revisions = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // pages = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // rev 0 page count = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // page 0 size in bytes = 1
	l2pSec.Write(tmp[:binary.PutUvarint(tmp[:], 1)])     // page 0 entry count = 1
	l2pSec.WriteByte(0)                                  // page 0 payload: 1-byte signed varint delta 0
	l2pDigest := md5.Sum(l2pSec.Bytes())
	p2lDummy := []byte("P2L-INDEX\n")
	p2lDigest := md5.Sum(p2lDummy)

	var revBuf bytes.Buffer
	revBuf.WriteString("payload!")
	l2pOff := int64(revBuf.Len())
	revBuf.Write(l2pSec.Bytes())
	p2lOff := int64(revBuf.Len())
	revBuf.Write(p2lDummy)
	revBytes, err := appendLogicalFooter(&revBuf, l2pOff, l2pDigest, p2lOff, p2lDigest)
	if err != nil {
		t.Fatal(err)
	}

	if _, lErr := readHeader(ctx, bytes.NewReader(revBytes), int64(len(revBytes)), 0, 1); !errors.Is(lErr, svn.ErrFSCorrupt) || !strings.Contains(lErr.Error(), "invalid L2P page size") {
		t.Fatalf("readHeader(L2P pageSize=1<<62) = %v, want ErrFSCorrupt('invalid L2P page size')", lErr)
	}

	// checkMD5 stops reading subsequent 64 KiB chunks promptly when ctx is canceled.
	chunkCancelCtx, chunkCancel := context.WithCancel(ctx)
	defer chunkCancel()
	multiChunk := &cancelOnFirstChunkReader{total: fnvChecksumChunkSize * 3, cancel: chunkCancel}
	if mdErr := checkMD5(chunkCancelCtx, multiChunk, "00000000000000000000000000000000", "P2L"); !errors.Is(mdErr, context.Canceled) || multiChunk.reads != 1 {
		t.Fatalf("checkMD5(canceled after 1st chunk) = (%v, reads=%d), want (context.Canceled, 1)", mdErr, multiChunk.reads)
	}

	// 5. l2pHeader.readLocations rejects overflowing multi-page entry sums before allocation.
	maxEntries := int64(math.MaxInt) / l2pEntrySizeBytes
	overflowHdr := &l2pHeader{
		first: 0,
		revisions: [][]l2pPage{{
			{offset: 0, size: 1, entries: maxEntries},
			{offset: 1, size: 1, entries: 8},
		}},
	}
	if _, locErr := overflowHdr.readLocations(ctx, bytes.NewReader([]byte{0, 0})); !errors.Is(locErr, svn.ErrFSCorrupt) || !strings.Contains(locErr.Error(), "overflowing L2P entry count") {
		t.Fatalf("readLocations(overflowing totalEntries) = %v, want ErrFSCorrupt('overflowing L2P entry count')", locErr)
	}

	// 6. Non-EOF I/O errors during parseP2LSection (marker read and varint read)
	// propagate the underlying I/O error rather than masking it as ErrFSCorrupt.
	errDiskIO := errors.New("injected disk read failure")
	if _, ioErr := parseP2LSection(ctx, failingReader{err: errDiskIO}, 64, 8, 0); !errors.Is(ioErr, errDiskIO) || errors.Is(ioErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseP2LSection(marker I/O error) = %v, want %v without ErrFSCorrupt", ioErr, errDiskIO)
	}
	prefixThenFail := &prefixThenErrReader{prefix: []byte(p2lIndexMarker), err: errDiskIO}
	if _, ioErr := parseP2LSection(ctx, prefixThenFail, 64, 8, 0); !errors.Is(ioErr, errDiskIO) || errors.Is(ioErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseP2LSection(varint I/O error) = %v, want %v without ErrFSCorrupt", ioErr, errDiskIO)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

type cancelOnFirstChunkReader struct {
	total  int
	reads  int
	cancel context.CancelFunc
}

func (c *cancelOnFirstChunkReader) Read(dst []byte) (int, error) {
	if c.total <= 0 {
		return 0, io.EOF
	}
	c.reads++
	n := min(len(dst), c.total)
	clear(dst[:n])
	c.total -= n
	c.cancel()
	return n, nil
}

type prefixThenErrReader struct {
	prefix []byte
	err    error
}

func (p *prefixThenErrReader) Read(dst []byte) (int, error) {
	if len(p.prefix) == 0 {
		return 0, p.err
	}
	n := copy(dst, p.prefix)
	p.prefix = p.prefix[n:]
	return n, nil
}
