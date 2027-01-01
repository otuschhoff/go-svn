package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type outOfBoundsReader struct {
	retN int
	err  error
}

func (r outOfBoundsReader) Read(p []byte) (int, error) {
	if r.retN > 0 {
		return len(p) + r.retN, r.err
	}
	return r.retN, r.err
}

type outOfBoundsWriter struct {
	retN int
	err  error
}

func (w outOfBoundsWriter) Write(p []byte) (int, error) {
	if w.retN > 0 {
		return len(p) + w.retN, w.err
	}
	return w.retN, w.err
}

type errStreamReader struct {
	err error
}

func (r errStreamReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestLegacyZeroExpandedDeltaBaseSelectionAndRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a format-6 physical-addressed repository (supports deltification + PLAIN rewrite).
	repoDir := filepath.Join(t.TempDir(), "legacy-deltabase")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a 4 KiB file, then rewrite r1 on disk into a Subversion 1.4-1.6
	// PLAIN representation with expanded_size == 0 (Issue #3654).
	origPayload := bytes.Repeat([]byte("legacy-plain-deltabase-line-0123\n"), 128)
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1Root, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1Root.MakeFile(ctx, "/doc.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = r1Root.ApplyText(ctx, "/doc.txt", bytes.NewReader(origPayload)); err != nil {
		t.Fatalf("ApplyText(r1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	rewriteR1AsLegacyPlainZeroExpanded(t, repoDir, origPayload)
	testutil.Close(t, fsys)

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(reopened): %v", err)
	}
	reopened.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, reopened) })

	// Modify 5 bytes at the end of the 4 KiB file in r2: deltaBase must recognize
	// r1's logicalExpandedSize() (4224 >= 64) and emit a compact DELTA 1 ... rep
	// rather than a full >4 KiB self-delta.
	updatedPayload := append(bytes.Clone(origPayload), "tail\n"...)
	tx2, err := reopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2TxnRoot, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2TxnRoot.ApplyText(ctx, "/doc.txt", bytes.NewReader(updatedPayload)); err != nil {
		t.Fatalf("ApplyText(r2): %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r2): %v", err)
	}

	r2RevBytes := testutil.ReadFile(t, reopened.unpackedRevisionPath(2))
	if !bytes.Contains(r2RevBytes, []byte("DELTA 1 0 ")) {
		t.Fatalf("r2 revision did not deltify against legacy PLAIN base in r1:\n%s", r2RevBytes)
	}
	if len(r2RevBytes) >= len(origPayload)/2 {
		t.Fatalf("r2 revision size = %d, want compact delta << %d", len(r2RevBytes), len(origPayload))
	}

	r2Snap, err := reopened.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatalf("RevisionRoot(2): %v", err)
	}
	var got bytes.Buffer
	if err = r2Snap.FileContents(ctx, "/doc.txt", &got); err != nil {
		t.Fatalf("FileContents(r2): %v", err)
	}
	if !bytes.Equal(got.Bytes(), updatedPayload) {
		t.Fatalf("FileContents(r2) len=%d, want %d", got.Len(), len(updatedPayload))
	}
}

func rewriteR1AsLegacyPlainZeroExpanded(t *testing.T, repoDir string, payload []byte) {
	t.Helper()
	md5Sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(md5Sum[:])

	var revBuf bytes.Buffer
	revBuf.WriteString("PLAIN\n")
	revBuf.Write(payload)
	revBuf.WriteString(repTrailer)

	dirBody := "K 7\ndoc.txt\nV 14\nfile 0-1.0.r1/"
	// Reserve deterministic file noderev offset right after file rep.
	fileNodeOff := revBuf.Len()
	var fileNode bytes.Buffer
	fileNode.WriteString("id: 0-1.0.r1/" + strconv.Itoa(fileNodeOff) + "\n")
	fileNode.WriteString("type: file\ncount: 0\n")
	fileNode.WriteString("text: 1 0 " + strconv.Itoa(len(payload)) + " 0 " + md5Hex + "\n")
	fileNode.WriteString("cpath: /doc.txt\ncopyroot: 0 /\n\n")
	revBuf.Write(fileNode.Bytes())

	dirRepOff := revBuf.Len()
	dirEntryVal := "file 0-1.0.r1/" + strconv.Itoa(fileNodeOff)
	dirHash := "K 7\ndoc.txt\nV " + strconv.Itoa(len(dirEntryVal)) + "\n" + dirEntryVal + "\nEND\n"
	_ = dirBody
	dirMD5 := md5.Sum([]byte(dirHash))
	revBuf.WriteString("PLAIN\n" + dirHash + repTrailer)

	rootNodeOff := revBuf.Len()
	revBuf.WriteString("id: 0.0.r1/" + strconv.Itoa(rootNodeOff) + "\n")
	revBuf.WriteString("type: dir\npred: 0.0.r0/17\ncount: 1\n")
	revBuf.WriteString("text: 1 " + strconv.Itoa(dirRepOff) + " " + strconv.Itoa(len(dirHash)) + " 0 " + hex.EncodeToString(dirMD5[:]) + "\n")
	revBuf.WriteString("cpath: /\ncopyroot: 0 /\n\n")

	changesOff := revBuf.Len()
	revBuf.WriteString("0-1.0.r1/" + strconv.Itoa(fileNodeOff) + " add-file true false /doc.txt\n\n\n")
	revBuf.WriteString(strconv.Itoa(rootNodeOff) + " " + strconv.Itoa(changesOff) + "\n")

	r1Path := filepath.Join(repoDir, "db", "revs", "0", "1")
	if err := os.Chmod(r1Path, 0o600); err != nil {
		t.Fatalf("Chmod(r1): %v", err)
	}
	if err := os.WriteFile(r1Path, revBuf.Bytes(), 0o444); err != nil {
		t.Fatalf("WriteFile(r1): %v", err)
	}
}

func TestReaderWriterOutOfBoundsAndOverflowGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	cases := []struct {
		name  string
		plain bool
		src   io.Reader
	}{
		{"plain-negative-read", true, outOfBoundsReader{retN: -1}},
		{"plain-oversized-read", true, outOfBoundsReader{retN: 5}},
		{"delta-negative-read", false, outOfBoundsReader{retN: -3}},
		{"delta-oversized-read", false, outOfBoundsReader{retN: 9}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo")
			fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			fsys.config.EnableRepSharing = false
			t.Cleanup(func() { testutil.Close(t, fsys) })
			if tc.plain {
				var out bytes.Buffer
				_, _, _, pErr := writePlainRepPayload(ctx, tc.src, &out, nil)
				if !errors.Is(pErr, errInvalidReaderCount) {
					t.Fatalf("writePlainRepPayload(%s) = %v, want errInvalidReaderCount", tc.name, pErr)
				}
				return
			}
			tx, err := fsys.BeginTxn(ctx, 0)
			if err != nil {
				t.Fatalf("BeginTxn: %v", err)
			}
			tr, err := tx.Root(ctx)
			if err != nil {
				t.Fatalf("Root: %v", err)
			}
			if err = tr.MakeFile(ctx, "/bad.bin"); err != nil {
				t.Fatalf("MakeFile: %v", err)
			}
			if err = tr.ApplyText(ctx, "/bad.bin", tc.src); !errors.Is(err, errInvalidReaderCount) {
				t.Fatalf("ApplyText(%s) = %v, want errInvalidReaderCount", tc.name, err)
			}
		})
	}

	// Out-of-bounds io.Writer counts and int64 count overflows fail cleanly without panic.
	for _, badN := range []int{-1, 4} {
		cw := countingWriter{writer: outOfBoundsWriter{retN: badN}}
		if _, err := cw.Write([]byte("abc")); !errors.Is(err, errInvalidWriterCount) {
			t.Fatalf("countingWriter(retN=%d) = %v, want errInvalidWriterCount", badN, err)
		}
		if _, _, _, err := writePlainRepPayload(ctx, strings.NewReader("abc"), outOfBoundsWriter{retN: badN}, nil); !errors.Is(err, errInvalidWriterCount) {
			t.Fatalf("writePlainRepPayload(writer retN=%d) = %v, want errInvalidWriterCount", badN, err)
		}
	}
	cwOverflow := countingWriter{writer: io.Discard, count: math.MaxInt64 - 1}
	if _, err := cwOverflow.Write([]byte("ab")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("countingWriter(MaxInt64 overflow) = %v, want ErrFSCorrupt", err)
	}
	tapOverflow := repSourceTap{ctx: ctx, src: strings.NewReader("ab"), expanded: math.MaxInt64 - 1}
	var tapBuf [4]byte
	if _, err := tapOverflow.Read(tapBuf[:]); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("repSourceTap(MaxInt64 overflow) = %v, want ErrFSCorrupt", err)
	}
}

func TestRepCacheSizeMismatchShortCircuitBitrotErrorChainAndReadOnlyCurrent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-EOF stream errors in compareRepContents wrap the underlying cause inside
	// ErrFSAmbiguousChecksumRep, while context cancellation propagates unwrapped.
	injectedIO := errors.New("synthetic disk read failure")
	cmpErr := compareRepContents(ctx, errStreamReader{err: injectedIO}, strings.NewReader("abcd"), 4, "deadbeef")
	if !errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(cmpErr, injectedIO) {
		t.Fatalf("compareRepContents(I/O error) = %v, want both ErrFSAmbiguousChecksumRep and injectedIO", cmpErr)
	}
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if cancelErr := compareRepContents(cCtx, errStreamReader{err: context.Canceled}, strings.NewReader("abcd"), 4, "deadbeef"); !errors.Is(cancelErr, context.Canceled) || errors.Is(cancelErr, svn.ErrFSAmbiguousChecksumRep) {
		t.Fatalf("compareRepContents(canceled) = %v, want unwrapped context.Canceled", cancelErr)
	}

	// Corruption errors wrapping io.EOF / io.ErrUnexpectedEOF (e.g. short delta base)
	// must be retained in the ErrFSAmbiguousChecksumRep chain rather than suppressed.
	for _, wrapped := range []error{
		svn.Wrap(svn.ErrFSCorrupt, "short delta base", io.EOF),
		svn.Wrap(svn.ErrFSCorrupt, "short delta base", io.ErrUnexpectedEOF),
	} {
		cmpErr := compareRepContents(ctx, errReaderOnce{err: wrapped}, bytes.NewReader([]byte("abcd")), 4, "deadbeef")
		if !errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(cmpErr, svn.ErrFSCorrupt) {
			t.Fatalf("compareRepContents(wrapped %v) = %v, want ErrFSAmbiguousChecksumRep wrapping ErrFSCorrupt", wrapped, cmpErr)
		}
	}

	// Cancellation during trailing drain (both final-chunk and multi-chunk early
	// mismatch) must propagate as cancellation, never ErrFSAmbiguousChecksumRep.
	multiCur := bytes.Repeat([]byte("A"), 64*1024)
	multiPrev := bytes.Clone(multiCur)
	multiPrev[0] = 'B'
	for _, cancelCause := range []error{context.Canceled, context.DeadlineExceeded} {
		probeReader := &chunkThenErrReader{data: []byte("abcd"), err: cancelCause}
		cmpErr := compareRepContents(ctx, probeReader, bytes.NewReader([]byte("abce")), 4, "deadbeef")
		if !errors.Is(cmpErr, cancelCause) || errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) {
			t.Fatalf("compareRepContents(probe %v) = %v, want %v without ErrFSAmbiguousChecksumRep", cancelCause, cmpErr, cancelCause)
		}
		multiDrainReader := &chunkThenErrReader{data: multiPrev[:40*1024], err: cancelCause}
		multiCancelErr := compareRepContents(ctx, multiDrainReader, bytes.NewReader(multiCur), int64(len(multiCur)), "deadbeef")
		if !errors.Is(multiCancelErr, cancelCause) || errors.Is(multiCancelErr, svn.ErrFSAmbiguousChecksumRep) {
			t.Fatalf("compareRepContents(multi-chunk drain %v) = %v, want %v without ErrFSAmbiguousChecksumRep", cancelCause, multiCancelErr, cancelCause)
		}
	}

	// SQLite-backed rep-cache.db checks require the default sqlite driver
	// (skipped under -tags gosvn_no_modernc and js/wasip1 builds).
	if _, dErr := resolveRepCacheDriver(""); dErr != nil {
		return
	}

	// 2. Size mismatch in rep-cache.db short-circuits BEFORE opening old's revision/item
	// (even if offset in rep-cache.db points to non-existent item 999999), and bitrot
	// in byte 0 of a multi-chunk (64 KiB > 32 KiB scratch) committed rep drains through
	// trailer/digest validation to wrap ErrChecksumMismatch inside ErrFSAmbiguousChecksumRep.
	verifyRepCacheShortCircuitAndBitrotChain(t)

	// 3. Read-only db/current (0444 / 0440) does not prevent lazy rep-cache.db
	// creation or multi-commit TRUNCATE journal updates.
	verifyRepCacheInitWithReadOnlyCurrent(t)
}

func verifyRepCacheShortCircuitAndBitrotChain(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repcache-chain")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	// Store uncompressed PLAIN/svndiff0 so payload bytes are directly editable on disk.
	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte("[deltification]\ncompression = none\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(fsfs.conf): %v", err)
	}
	testutil.Close(t, fsys)
	fsys, err = Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Use 64 KiB (2x the 32 KiB comparison buffer) and corrupt the very first
	// byte so chunk 0 mismatches while chunk 1 still needs to be drained to
	// trigger baseStream checksum verification.
	payload := bytes.Repeat([]byte("X"), 64*1024)
	shaSum := sha1.Sum(payload)
	shaHex := hex.EncodeToString(shaSum[:])

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/f1.txt"); err != nil {
		t.Fatalf("MakeFile(f1): %v", err)
	}
	if err = r1.ApplyText(ctx, "/f1.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText(f1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	// Point shaHex at bogus item 999999 with a mismatched expanded_size (50 != 128):
	// sharedRep must short-circuit on ExpandedSize before opening r1 item 999999.
	dbPath := filepath.Join(repoDir, "db", "rep-cache.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	var origItem, origSize int64
	if err = rawDB.QueryRowContext(ctx, "SELECT offset, size FROM rep_cache WHERE hash=?", shaHex).Scan(&origItem, &origSize); err != nil {
		_ = rawDB.Close()
		t.Fatalf("SELECT rep_cache: %v", err)
	}
	if _, err = rawDB.ExecContext(ctx, "UPDATE rep_cache SET offset=999999, expanded_size=50 WHERE hash=?", shaHex); err != nil {
		_ = rawDB.Close()
		t.Fatalf("UPDATE size mismatch: %v", err)
	}
	_ = rawDB.Close()

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2.MakeFile(ctx, "/f2.txt"); err != nil {
		t.Fatalf("MakeFile(f2): %v", err)
	}
	if err = r2.ApplyText(ctx, "/f2.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText(size mismatch short-circuit) = %v, want nil", err)
	}
	_ = tx2.Abort(ctx)

	// Restore valid item/expanded_size in rep_cache, then flip 1 payload byte in r1 on disk:
	// ApplyText must surface BOTH ErrFSAmbiguousChecksumRep and ErrChecksumMismatch.
	rawDB, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(restore): %v", err)
	}
	if _, err = rawDB.ExecContext(ctx, "UPDATE rep_cache SET offset=?, size=?, expanded_size=? WHERE hash=?", origItem, origSize, len(payload), shaHex); err != nil {
		_ = rawDB.Close()
		t.Fatalf("UPDATE restore: %v", err)
	}
	_ = rawDB.Close()

	r1File := fsys.unpackedRevisionPath(1)
	if err = os.Chmod(r1File, 0o600); err != nil {
		t.Fatalf("Chmod(r1): %v", err)
	}
	r1Bytes := testutil.ReadFile(t, r1File)
	idx := bytes.Index(r1Bytes, bytes.Repeat([]byte("X"), 32))
	if idx < 0 {
		t.Fatal("failed to locate uncompressed payload in r1")
	}
	r1Bytes[idx] = 'Y'
	if err = os.WriteFile(r1File, r1Bytes, 0o444); err != nil {
		t.Fatalf("WriteFile(corrupted r1): %v", err)
	}

	tx3, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r3): %v", err)
	}
	defer func() { _ = tx3.Abort(ctx) }()
	r3, err := tx3.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r3): %v", err)
	}
	if err = r3.MakeFile(ctx, "/f3.txt"); err != nil {
		t.Fatalf("MakeFile(f3): %v", err)
	}
	bitrotErr := r3.ApplyText(ctx, "/f3.txt", bytes.NewReader(payload))
	if !errors.Is(bitrotErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(bitrotErr, svn.ErrChecksumMismatch) {
		t.Fatalf("ApplyText(bit-rotted multi-chunk shared rep) = %v, want ErrFSAmbiguousChecksumRep wrapping ErrChecksumMismatch", bitrotErr)
	}
}

type errReaderOnce struct{ err error }

func (r errReaderOnce) Read([]byte) (int, error) { return 0, r.err }

type chunkThenErrReader struct {
	data []byte
	err  error
}

func (r *chunkThenErrReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func verifyRepCacheInitWithReadOnlyCurrent(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "ro-current-repcache")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	curPath := filepath.Join(repoDir, "db", "current")
	if err = os.Chmod(curPath, 0o440); err != nil {
		t.Fatalf("Chmod(current 0440): %v", err)
	}

	for rev := svn.Revnum(1); rev <= 2; rev++ {
		tx, bErr := fsys.BeginTxn(ctx, rev-1)
		if bErr != nil {
			t.Fatalf("BeginTxn(%d): %v", rev, bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root(%d): %v", rev, rErr)
		}
		name := "/file-" + strconv.Itoa(int(rev)) + ".txt"
		if err = tr.MakeFile(ctx, name); err != nil {
			t.Fatalf("MakeFile(%s): %v", name, err)
		}
		if err = tr.ApplyText(ctx, name, strings.NewReader("content-"+strconv.Itoa(int(rev))+"\n")); err != nil {
			t.Fatalf("ApplyText(%s): %v", name, err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(%d): %v", rev, err)
		}
	}

	if runtime.GOOS != "windows" {
		info, stErr := os.Stat(filepath.Join(repoDir, "db", "rep-cache.db"))
		if stErr != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("rep-cache.db mode = (%v, %v), want 0640 (owner-writable without widening group/other)", info, stErr)
		}
	}
}
