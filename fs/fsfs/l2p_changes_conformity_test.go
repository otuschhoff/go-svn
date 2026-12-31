package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
	dummyTxn := &Transaction{filesystem: &FS{format: Format{Number: 8}}, changes: make(map[string]fs.PathChange)}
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
