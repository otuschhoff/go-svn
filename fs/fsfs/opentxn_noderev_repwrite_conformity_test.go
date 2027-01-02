package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type shortAtByteWriter struct {
	limit   int
	written int
	badCnt  bool
}

func (w *shortAtByteWriter) Write(p []byte) (int, error) {
	if w.badCnt {
		return len(p) + 1, nil
	}
	if w.written+len(p) > w.limit {
		allowed := max(w.limit-w.written, 0)
		w.written += allowed
		return allowed, nil
	}
	w.written += len(p)
	return len(p), nil
}

func TestNodeRevCopyFromCausalityNextIDsZeroAllocAndOpenTxnNoFollow(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun on parseNextIDsBytes.
	ctx := t.Context()

	// 1. Committed NodeRevision rejects copyfrom >= ID.Revision at parse time,
	// whereas mutable transaction NodeRevision (ID.Revision == -1) accepts copyfrom >= 0.
	for _, badCopyFrom := range []string{
		"id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 3 /src.txt\n\n",
		"id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 9 /src.txt\n\n",
		"id: 0.0.r0/17\ntype: dir\ncpath: /\ncopyfrom: 0 /src\n\n",
	} {
		if _, err := parseNodeRevision([]byte(badCopyFrom)); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseNodeRevision(%q) = %v, want ErrFSCorrupt", badCopyFrom, err)
		}
	}
	validCommitted := "id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 2 /src.txt\n\n"
	if nr, err := parseNodeRevision([]byte(validCommitted)); err != nil || nr.CopyFromRev != 2 || nr.CopyFromPath != "/src.txt" {
		t.Fatalf("parseNodeRevision(valid copyfrom) = (%+v, %v)", nr, err)
	}
	validMutable := "id: _0._1.t0-1\ntype: file\ncpath: /dst.txt\ncopyfrom: 0 /src.txt\n\n"
	if nr, err := readNodeRevision([]byte(validMutable), "0-1"); err != nil || nr.CopyFromRev != 0 {
		t.Fatalf("readNodeRevision(mutable copyfrom 0) = (%+v, %v)", nr, err)
	}

	// 2. parseNextIDsBytes enforces single-space + LF grammar with 0 heap allocations.
	for _, okSample := range [][]byte{[]byte("2a 1z\n\x00"), []byte("0 0\n")} {
		if allocs := testing.AllocsPerRun(50, func() {
			if _, _, pErr := parseNextIDsBytes(okSample); pErr != nil {
				t.Fatalf("parseNextIDsBytes(%q): %v", okSample, pErr)
			}
		}); allocs != 0 {
			t.Fatalf("parseNextIDsBytes(%q) allocated %.1f objects/op, want 0", okSample, allocs)
		}
	}
	for _, badNext := range [][]byte{
		[]byte("2\t0\n\x00"),
		[]byte("2  0\n\x00"),
		[]byte(" 2 0\n\x00"),
		[]byte("2 0 \n\x00"),
		[]byte("2 0"),
		[]byte("2 0\r\n\x00"),
		[]byte("2 0\n1 1\n"),
		[]byte("2\x00 0\n"),
	} {
		if _, _, pErr := parseNextIDsBytes(badNext); !errors.Is(pErr, svn.ErrFSCorrupt) {
			t.Fatalf("parseNextIDsBytes(%q) = %v, want ErrFSCorrupt", badNext, pErr)
		}
	}

	// 3. encodeRep / writeExactBytes guards short writes and out-of-bounds writer counts
	// on both the representation header and ENDREP\n trailer.
	repoDir := filepath.Join(t.TempDir(), "opentxn-repwrite")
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
	tRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tRoot.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("hello world\n"))); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}

	// Short header write ("PLAIN\n" = 6 bytes, limit = 3) -> io.ErrShortWrite.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{limit: 3}); !errors.Is(encErr, io.ErrShortWrite) {
		t.Fatalf("encodeRep(short header write) = %v, want io.ErrShortWrite", encErr)
	}
	// Short trailer write ("PLAIN\n" + "END\n" = 10 bytes, limit = 12 < 17) -> io.ErrShortWrite.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{limit: 12}); !errors.Is(encErr, io.ErrShortWrite) {
		t.Fatalf("encodeRep(short trailer write) = %v, want io.ErrShortWrite", encErr)
	}
	// Invalid writer byte count (> len(p)) -> errInvalidWriterCount.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{badCnt: true}); !errors.Is(encErr, errInvalidWriterCount) {
		t.Fatalf("encodeRep(invalid writer count) = %v, want errInvalidWriterCount", encErr)
	}

	// Pre-canceled context propagates directly from openProtorevHeaderAtWithCtx.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, hdrErr := tx.openProtorevHeaderAtWithCtx(cCtx.Done(), cCtx.Err, 0, tx.protoSize, &Representation{Length: 1}); !errors.Is(hdrErr, context.Canceled) {
		t.Fatalf("openProtorevHeaderAtWithCtx(canceled) = %v, want context.Canceled", hdrErr)
	}

	// 4. Empty or non-numeric itemidx in OpenTxn fails with ErrFSCorrupt.
	itemIdxPath := tx.path(txnItemIdxFile)
	origItemIdx := testutil.ReadFile(t, itemIdxPath)
	for _, badIdx := range [][]byte{nil, []byte("   \n"), []byte("not-a-number\n")} {
		if err = os.WriteFile(itemIdxPath, badIdx, 0o600); err != nil {
			t.Fatalf("WriteFile(itemidx): %v", err)
		}
		if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("OpenTxn(itemidx=%q) = %v, want ErrFSCorrupt", badIdx, oErr)
		}
	}
	if err = os.WriteFile(itemIdxPath, origItemIdx, 0o600); err != nil {
		t.Fatalf("restore itemidx: %v", err)
	}

	// 5. In-root symlinks at protorev, .txn/changes, and .txn directory are
	// rejected by statDBRelative with ErrFSCorrupt on symlink-capable platforms.
	if runtime.GOOS == "windows" {
		_ = tx.Abort(ctx)
		return
	}
	protoPath := tx.protorevPath()
	origProto := testutil.ReadFile(t, protoPath)
	_ = os.Remove(protoPath)
	if err = os.Symlink("../current", protoPath); err != nil {
		t.Fatalf("Symlink(protorev -> ../current): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(in-root symlink protorev) = %v, want ErrFSCorrupt", oErr)
	}
	_ = os.Remove(protoPath)
	if err = os.WriteFile(protoPath, origProto, 0o600); err != nil {
		t.Fatalf("restore protorev: %v", err)
	}

	changesPath := tx.path("changes")
	origChanges := testutil.ReadFile(t, changesPath)
	_ = os.Remove(changesPath)
	if err = os.Symlink("../../current", changesPath); err != nil {
		t.Fatalf("Symlink(changes -> ../../current): %v", err)
	}
	if _, rErr := tx.Root(ctx); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("tx.Root(in-root symlink changes) = %v, want ErrFSCorrupt", rErr)
	}
	_ = os.Remove(changesPath)
	if err = os.WriteFile(changesPath, origChanges, 0o600); err != nil {
		t.Fatalf("restore changes: %v", err)
	}

	txnDir := tx.directory()
	decoyDir := filepath.Join(repoDir, "db", "transactions", "decoy-dir")
	if err = os.Rename(txnDir, decoyDir); err != nil {
		t.Fatalf("Rename(txnDir -> decoyDir): %v", err)
	}
	if err = os.Symlink("decoy-dir", txnDir); err != nil {
		t.Fatalf("Symlink(txnDir -> decoy-dir): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(in-root symlink txnDir) = %v, want ErrFSCorrupt", oErr)
	}

	// Symlinked db/transactions pointing to an empty in-root directory must also
	// report ErrFSCorrupt (not ErrFSNoSuchTransaction) across both OpenTxn and Root.
	txnsDir := filepath.Join(repoDir, "db", "transactions")
	emptyTxns := filepath.Join(repoDir, "db", "empty-txns")
	if err = os.MkdirAll(emptyTxns, 0o755); err != nil {
		t.Fatalf("MkdirAll(emptyTxns): %v", err)
	}
	if err = os.RemoveAll(txnsDir); err != nil {
		t.Fatalf("RemoveAll(txnsDir): %v", err)
	}
	if err = os.Symlink("empty-txns", txnsDir); err != nil {
		t.Fatalf("Symlink(transactions -> empty-txns): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(symlinked transactions -> empty-txns) = %v, want ErrFSCorrupt", oErr)
	}
	if _, rErr := tx.Root(ctx); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("tx.Root(symlinked transactions -> empty-txns) = %v, want ErrFSCorrupt", rErr)
	}
}
