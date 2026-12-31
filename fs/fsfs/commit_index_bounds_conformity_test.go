package fsfs

import (
	"bytes"
	"errors"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
