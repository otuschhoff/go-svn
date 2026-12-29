package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
