package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type stageTrackingReaderAt struct {
	file           *os.File
	l2pOffset      int64
	p2lOffset      int64
	endOffset      int64
	cancelOnL2P2nd bool
	cancelOnP2L    bool
	cancel         context.CancelFunc
	l2pStartReads  int
	p2lReads       int
}

func (r *stageTrackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.file.ReadAt(p, off)
	if off == r.l2pOffset {
		r.l2pStartReads++
		if r.cancelOnL2P2nd && r.l2pStartReads >= 2 {
			r.cancel()
		}
	}
	if off >= r.p2lOffset && off < r.endOffset {
		r.p2lReads++
		if r.cancelOnP2L {
			r.cancel()
		}
	}
	return n, err
}

func TestRepCacheNegativeBoundsVerifyCancelAndMergeYoungestConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. compareRepContents proactively guards negative left instead of panicking
	// on scratch.a[:min(len(scratch.a), left)].
	err := compareRepContents(ctx, bytes.NewReader(nil), bytes.NewReader(nil), -5, "deadbeef")
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("compareRepContents(left=-5) = %v, want ErrFSCorrupt", err)
	}

	// 2. Concurrent commit auto-merge (mergeYoungest) succeeds cleanly across
	// disjoint directory edits without redundant db/current reads.
	mergeDir := filepath.Join(t.TempDir(), "merge-repo")
	mergeFS, err := Create(ctx, mergeDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, mergeFS) })

	tx1, err := mergeFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx2, err := mergeFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir-a"); err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeDir(ctx, "/dir-b"); err != nil {
		t.Fatal(err)
	}
	if rev1, cErr := tx1.Commit(ctx, nil, false); cErr != nil || rev1 != 1 {
		t.Fatalf("tx1.Commit = (%d, %v), want (1, nil)", rev1, cErr)
	}
	if rev2, cErr := tx2.Commit(ctx, nil, false); cErr != nil || rev2 != 2 {
		t.Fatalf("tx2.Commit = (%d, %v), want (2, nil)", rev2, cErr)
	}

	// 3. verifyIndexes honors mid-stage context cancellation AFTER readHeader
	// finishes: cancelling during L2P MD5 verification stops before reading P2L,
	// and cancelling during P2L read stops before parseP2L/readLocations.
	r0File, err := os.Open(mergeFS.unpackedRevisionPath(0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r0File.Close() }()
	r0Info, err := r0File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := readHeader(ctx, r0File, r0Info.Size(), 0, 1)
	if err != nil {
		t.Fatal(err)
	}

	l2pCancelCtx, l2pCancel := context.WithCancel(ctx)
	defer l2pCancel()
	l2pTracker := &stageTrackingReaderAt{
		file:           r0File,
		l2pOffset:      hdr.footer.l2pOffset,
		p2lOffset:      hdr.footer.p2lOffset,
		endOffset:      hdr.footer.endOffset,
		cancelOnL2P2nd: true,
		cancel:         l2pCancel,
	}
	vErr := verifyIndexes(l2pCancelCtx, l2pTracker, r0Info.Size(), 0, 1)
	if vErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("verifyIndexes(canceled after L2P MD5) = %v, want exact context.Canceled", vErr)
	}
	if l2pTracker.l2pStartReads < 2 || l2pTracker.p2lReads != 0 {
		t.Fatalf("after-L2P cancel tracker = (l2pReads=%d, p2lReads=%d), want (l2pReads>=2, p2lReads=0)", l2pTracker.l2pStartReads, l2pTracker.p2lReads)
	}

	p2lCancelCtx, p2lCancel := context.WithCancel(ctx)
	defer p2lCancel()
	p2lTracker := &stageTrackingReaderAt{
		file:        r0File,
		l2pOffset:   hdr.footer.l2pOffset,
		p2lOffset:   hdr.footer.p2lOffset,
		endOffset:   hdr.footer.endOffset,
		cancelOnP2L: true,
		cancel:      p2lCancel,
	}
	vErr = verifyIndexes(p2lCancelCtx, p2lTracker, r0Info.Size(), 0, 1)
	if vErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("verifyIndexes(canceled after P2L read) = %v, want exact context.Canceled", vErr)
	}
	if p2lTracker.p2lReads == 0 {
		t.Fatal("expected P2L section read before pre-parseP2L cancellation check")
	}
	var _ io.ReaderAt = (*stageTrackingReaderAt)(nil)

	// 4. lookupRepCache rejects corrupt negative offset, size, or expanded_size
	// columns in rep-cache.db with ErrFSCorrupt.
	if _, dErr := resolveRepCacheDriver(""); dErr != nil {
		return
	}
	rcDir := filepath.Join(t.TempDir(), "rc-repo")
	rcFS, err := Create(ctx, rcDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, rcFS) })

	payload := []byte("rep-cache negative bounds check")
	cacheCommit(t, rcFS, payload, "/file.txt")
	rep := cacheNode(t, rcFS, 1, "/file.txt").Text

	db, err := sql.Open("sqlite", filepath.Join(rcFS.path, "db", "rep-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)

	for _, stmt := range []string{
		"UPDATE rep_cache SET offset = -1 WHERE hash = ?",
		"UPDATE rep_cache SET offset = 3, size = -1 WHERE hash = ?",
		"UPDATE rep_cache SET offset = 3, size = 10, expanded_size = -1 WHERE hash = ?",
	} {
		if _, execErr := db.ExecContext(ctx, stmt, rep.SHA1); execErr != nil {
			t.Fatal(execErr)
		}
		tx, bErr := rcFS.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			_ = tx.Abort(ctx)
			t.Fatal(rErr)
		}
		applyErr := root.ApplyText(ctx, "/file.txt", bytes.NewReader(payload))
		_ = tx.Abort(ctx)
		if !errors.Is(applyErr, svn.ErrFSCorrupt) {
			t.Fatalf("ApplyText(%s) = %v, want ErrFSCorrupt", stmt, applyErr)
		}
	}
}
