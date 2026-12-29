package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLockBatchIndexBeforeLeafDuplicatesAndExpirationBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/sub"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/sub/a.txt", "/sub/b.txt"} {
		if mkErr := tr.MakeFile(ctx, p); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := tr.ApplyText(ctx, p, bytes.NewReader([]byte("body\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Duplicate non-steal targets in one LockBatch: first wins, second gets ErrFSPathAlreadyLocked.
	dupTargets := []fsapi.BatchLockTarget{
		{Path: "/sub/a.txt", Token: "opaquelocktoken:first", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "sub/a.txt", Token: "opaquelocktoken:second", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	res, err := fsys.LockBatch(ctx, dupTargets, "alice", "batch", time.Time{}, false)
	if err != nil {
		t.Fatalf("LockBatch(dup non-steal) = %v", err)
	}
	if res[0].Err != nil || res[0].Lock == nil || res[0].Lock.Token != "opaquelocktoken:first" {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if !errors.Is(res[1].Err, svn.ErrFSPathAlreadyLocked) {
		t.Fatalf("res[1].Err = %v, want ErrFSPathAlreadyLocked", res[1].Err)
	}
	gotLock, err := fsys.GetLock(ctx, "/sub/a.txt")
	if err != nil || gotLock == nil || gotLock.Token != "opaquelocktoken:first" {
		t.Fatalf("GetLock(/sub/a.txt) = (%+v, %v)", gotLock, err)
	}

	// Duplicate steal=true targets in one LockBatch: second replaces first.
	stealTargets := []fsapi.BatchLockTarget{
		{Path: "/sub/a.txt", Token: "opaquelocktoken:steal-1", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "/sub/a.txt", Token: "opaquelocktoken:steal-2", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	resSteal, err := fsys.LockBatch(ctx, stealTargets, "bob", "steal", time.Time{}, true)
	if err != nil || resSteal[0].Err != nil || resSteal[1].Err != nil {
		t.Fatalf("LockBatch(dup steal) = (%+v, %v)", resSteal, err)
	}
	gotLock, err = fsys.GetLock(ctx, "/sub/a.txt")
	if err != nil || gotLock == nil || gotLock.Token != "opaquelocktoken:steal-2" {
		t.Fatalf("GetLock after dup steal = (%+v, %v)", gotLock, err)
	}

	// CheckRevision=false batch locking both "/virtual" and "/virtual/child":
	// "/virtual"'s leaf write must preserve "/virtual/child" in its children index.
	parentAndChild := []fsapi.BatchLockTarget{
		{Path: "/virtual", Token: "opaquelocktoken:parent"},      //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "/virtual/child", Token: "opaquelocktoken:child"}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	resNested, err := fsys.LockBatch(ctx, parentAndChild, "alice", "nested", time.Time{}, false)
	if err != nil || resNested[0].Err != nil || resNested[1].Err != nil {
		t.Fatalf("LockBatch(parent+child) = (%+v, %v)", resNested, err)
	}
	nestedLocks, err := fsys.GetLocks(ctx, "/virtual", svn.DepthInfinity)
	if err != nil || nestedLocks["/virtual"] == nil || nestedLocks["/virtual/child"] == nil {
		t.Fatalf("GetLocks(/virtual, DepthInfinity) = (%v, %v), want both /virtual and /virtual/child", nestedLocks, err)
	}

	// Publication-phase context cancellation marks unpublished targets canceled
	// without writing their leaf lock files.
	cancelPubCtx, cancelPub := context.WithCancel(ctx)
	cancelPub()
	pubResults := make([]fsapi.BatchLockResult, 1)
	fsys.publishBatchLockLeaves(cancelPubCtx, []preparedBatchLock{{
		index:  0,
		digest: lockDigest("/unpublished.txt"),
		lock:   &svn.Lock{Path: "/unpublished.txt", Token: "t", Owner: "alice"},
	}}, nil, 0o600, pubResults)
	if !errors.Is(pubResults[0].Err, context.Canceled) {
		t.Fatalf("publishBatchLockLeaves(canceled) = %v, want context.Canceled", pubResults[0].Err)
	}
	if _, statErr := os.Stat(fsys.lockPath(lockDigest("/unpublished.txt"))); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled publication wrote leaf lock file: %v", statErr)
	}

	// Index-before-leaf crash safety: if updating an ancestor index fails,
	// no unindexed leaf lock file is published on disk.
	faultDir := filepath.Join(t.TempDir(), "fault-repo")
	faultFS, err := Create(ctx, faultDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, faultFS) })
	rootDigest := lockDigest("/")
	// Place a regular file where the "/" lock shard directory needs to be created.
	rootShardDir := filepath.Join(faultDir, "db", "locks", rootDigest[:lockShardPrefixLen])
	if err = os.MkdirAll(filepath.Dir(rootShardDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(rootShardDir, []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	leafPath := "/only-file.txt"
	leafDigest := lockDigest(leafPath)
	if _, lockErr := faultFS.Lock(ctx, leafPath, "opaquelocktoken:blocked", "alice", "", time.Time{}, false); lockErr == nil {
		t.Fatal("expected Lock to fail when root lock-index shard is blocked")
	}
	if _, statErr := os.Stat(faultFS.lockPath(leafDigest)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("leaf lock file was written despite ancestor index failure: statErr=%v", statErr)
	}

	// Exact expiration boundary: now == exp is NOT expired; now > exp IS expired.
	boundary := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	sample := &svn.Lock{Path: "/sub/b.txt", ExpirationDate: boundary}
	if isLockExpired(sample, boundary) {
		t.Fatal("lock at exact ExpirationDate must not be considered expired")
	}
	if !isLockExpired(sample, boundary.Add(time.Nanosecond)) {
		t.Fatal("lock 1ns after ExpirationDate must be considered expired")
	}
}

func TestRepCacheFailStopContextCancelAndNonRegularFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, fsys)

	// Enable [caches] fail-stop = true and replace rep-cache.db with corrupt bytes.
	if err = os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[caches]\nfail-stop = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repCachePath := filepath.Join(dir, "db", "rep-cache.db")
	if err = os.WriteFile(repCachePath, []byte("not-an-sqlite-database-header!!"), 0o600); err != nil {
		t.Fatal(err)
	}

	failStopFS, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, failStopFS) })

	txn, err := failStopFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", bytes.NewReader([]byte("payload"))); !errors.Is(err, svn.ErrSQLiteError) {
		t.Fatalf("ApplyText with fail-stop=true and corrupt rep-cache.db = %v, want ErrSQLiteError", err)
	}

	// Non-regular rep-cache.db directory is rejected with ErrFSCorrupt by ensureRepCacheFile.
	dirDB := filepath.Join(t.TempDir(), "rep-cache-as-dir")
	if err = os.MkdirAll(dirDB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = ensureRepCacheFile(t.TempDir(), dirDB); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(directory) = %v, want ErrFSCorrupt", err)
	}

	// Canceled context in lookupRepCache propagates context.Canceled even when fail-stop=false.
	missDir := filepath.Join(t.TempDir(), "miss-repo")
	missFS, err := Create(ctx, missDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, missFS) })
	mTxn, err := missFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mTxn.Abort(ctx) }()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, lookupErr := mTxn.(*Transaction).lookupRepCache(canceledCtx, emptySHA1Hex, false); !errors.Is(lookupErr, context.Canceled) {
		t.Fatalf("lookupRepCache(canceled) = %v, want context.Canceled", lookupErr)
	}
}

func TestTxnPropNameValidationAndWindowHandlerSourceViews(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a 16-byte base file "0123456789abcdef".
	txn1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/base.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/base.txt", bytes.NewReader([]byte("0123456789abcdef"))); err != nil {
		t.Fatal(err)
	}
	for _, badProp := range []string{"", "bad\x00prop", "bad\nprop", "bad\rprop"} {
		if propErr := txn1.ChangeProperty(ctx, badProp, []byte("v")); !errors.Is(propErr, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeProperty(%q) = %v, want ErrIncorrectParams", badProp, propErr)
		}
		if nodePropErr := r1.ChangeNodeProp(ctx, "/base.txt", badProp, []byte("v")); !errors.Is(nodePropErr, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeNodeProp(%q) = %v, want ErrIncorrectParams", badProp, nodePropErr)
		}
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Overlapping forward source views + zero-length literal window in ApplyTextDelta.
	txn2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wh, err := r2.ApplyTextDelta(ctx, "/base.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	windows := []*delta.Window{
		// [0..8] -> "01234567"
		{SourceOffset: 0, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		// Overlapping [4..12] -> "456789ab"
		{SourceOffset: 4, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		// Zero-source literal window -> "-"
		{SourceOffset: 0, SourceLength: 0, TargetLength: 1, Ops: []delta.Op{{Kind: delta.OpNew, Offset: 0, Length: 1}}, NewData: []byte("-")},
		// Overlapping [8..16] -> "89abcdef"
		{SourceOffset: 8, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		nil,
	}
	for i, w := range windows {
		if winErr := wh.Window(w); winErr != nil {
			t.Fatalf("window %d: %v", i, winErr)
		}
	}
	var gotBuf bytes.Buffer
	if err = r2.FileContents(ctx, "/base.txt", &gotBuf); err != nil {
		t.Fatal(err)
	}
	const wantTarget = "01234567456789ab-89abcdef"
	if gotBuf.String() != wantTarget {
		t.Fatalf("overlapping windows output = %q, want %q", gotBuf.String(), wantTarget)
	}

	// Backward-sliding source view ([4..12] followed by [2..10]) and shrinking
	// right-edge view ([4..12] followed by [6..10]) both fail with ErrSvndiffBackwardView.
	for _, tc := range []struct {
		name   string
		second *delta.Window
	}{
		{
			name:   "backward_offset",
			second: &delta.Window{SourceOffset: 2, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		},
		{
			name:   "shrinking_right_edge",
			second: &delta.Window{SourceOffset: 6, SourceLength: 4, TargetLength: 4, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 4}}},
		},
	} {
		whBad, badErr := r2.ApplyTextDelta(ctx, "/base.txt", nil)
		if badErr != nil {
			t.Fatal(badErr)
		}
		first := &delta.Window{SourceOffset: 4, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}}
		if winErr := whBad.Window(first); winErr != nil {
			t.Fatalf("%s first window: %v", tc.name, winErr)
		}
		if winErr := whBad.Window(tc.second); !errors.Is(winErr, svn.ErrSvndiffBackwardView) {
			t.Fatalf("%s second window = %v, want ErrSvndiffBackwardView", tc.name, winErr)
		}
	}
	if err = txn2.Abort(ctx); err != nil {
		t.Fatal(err)
	}

	// End-to-end TxnRoot.FileChecksum with an on-disk wildcard all-zero MD5:
	// patch a physical format-4 revision's MD5 to 0000...0000 and verify
	// TxnRoot.FileChecksum computes the real content MD5 instead of failing.
	wcDir := filepath.Join(t.TempDir(), "wildcard-repo")
	wcFS, err := Create(ctx, wcDir, CreateOptions{Format: 4, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	wt1, err := wcFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	wr1, err := wt1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wcPayload := []byte("txnroot-wildcard-md5-payload")
	if err = wr1.MakeFile(ctx, "/wc.txt"); err != nil {
		t.Fatal(err)
	}
	if err = wr1.ApplyText(ctx, "/wc.txt", bytes.NewReader(wcPayload)); err != nil {
		t.Fatal(err)
	}
	if _, err = wt1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	wcRevRoot, err := wcFS.revisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	wcNode, err := wcRevRoot.nodeAt(ctx, "/wc.txt")
	if err != nil || wcNode.Text == nil {
		t.Fatalf("nodeAt(/wc.txt) = (%+v, %v)", wcNode, err)
	}
	origMD5 := wcNode.Text.MD5
	testutil.Close(t, wcFS)

	rev1File := filepath.Join(wcDir, "db", "revs", "0", "1")
	rev1Bytes := testutil.ReadFile(t, rev1File)
	patchedBytes := bytes.Replace(rev1Bytes, []byte(origMD5), []byte("00000000000000000000000000000000"), 1)
	if err = os.Chmod(rev1File, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(rev1File, patchedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	wcReopened, err := Open(ctx, wcDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, wcReopened) })
	wt2, err := wcReopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wt2.Abort(ctx) }()
	wr2, err := wt2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantMD5 := md5.Sum(wcPayload)
	gotSum, err := wr2.(*TxnRoot).FileChecksum(ctx, "/wc.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotSum.Digest, wantMD5[:]) {
		t.Fatalf("TxnRoot.FileChecksum(on-disk wildcard MD5) = (%v, %v), want %x", gotSum, err, wantMD5)
	}
}
