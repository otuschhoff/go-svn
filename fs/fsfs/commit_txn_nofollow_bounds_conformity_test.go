package fsfs

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
	if err = os.WriteFile(filepath.Join(decoyShard, "0"), []byte("x"), 0o666); err != nil { //nolint:gosec // intentional test file for permission-bypass rejection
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
