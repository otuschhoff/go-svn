package fsfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAdvisoryAndPathLockRegularFileConfinementAndReadOnlyReplace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Directory at db/write-lock or db/txn-current-lock fails with ErrFSCorrupt.
	repoDir := filepath.Join(t.TempDir(), "lock-dir-corrupt")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	writeLock := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLock)
	if err = os.Mkdir(writeLock, 0o750); err != nil {
		t.Fatalf("Mkdir(write-lock): %v", err)
	}
	if _, err = fsys.Lock(ctx, "/f.txt", "", "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(directory at db/write-lock) = %v, want ErrFSCorrupt", err)
	}
	if err = os.Remove(writeLock); err != nil {
		t.Fatalf("Remove(write-lock dir): %v", err)
	}

	// Missing db/write-lock is recreated exclusively via O_EXCL and Lock succeeds.
	lk, err := fsys.Lock(ctx, "/f.txt", "", "alice", "created lockfile", time.Time{}, false)
	if err != nil || lk == nil {
		t.Fatalf("Lock(after missing db/write-lock) = (%v, %v)", lk, err)
	}

	// 2. Read-only (0444) lock files and parent indexes can be stolen, updated,
	// read via GetLock/GetLocks, and removed via UnlockBatch on both Windows and POSIX.
	verifyReadOnlyBatchLocksLifecycle(t)

	// 3. In-root symlinks at db/write-lock, db/txn-current-lock, protorev-lock,
	// and db/locks/<shard>/<digest> are rejected with ErrFSCorrupt without
	// placing advisory locks on or mutating db/current.
	if runtime.GOOS != "windows" {
		verifyInRootSymlinkLockRejection(t)
	}
}

func verifyReadOnlyBatchLocksLifecycle(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "ro-batch-locks")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Set db/current to 0444 so lockReferencePermInRoot produces read-only 0444 lock files.
	if err = os.Chmod(filepath.Join(repoDir, "db", "current"), 0o444); err != nil {
		t.Fatalf("Chmod(current 0444): %v", err)
	}

	const count = 12
	targets := make([]fsapi.BatchLockTarget, count)
	for i := range count {
		targets[i] = fsapi.BatchLockTarget{Path: "/dir/sub/f" + strconv.Itoa(i) + ".txt"}
	}
	res, err := fsys.LockBatch(ctx, targets, "alice", "ro-batch", time.Time{}, false)
	if err != nil {
		t.Fatalf("LockBatch(initial 0444): %v", err)
	}
	for i, r := range res {
		if r.Err != nil || r.Lock == nil {
			t.Fatalf("LockBatch[%d] = (%v, %v)", i, r.Lock, r.Err)
		}
	}

	// Steal all 12 read-only 0444 locks in one LockBatch (exercising Windows
	// handle-verified read-only destination replacement).
	stolen, err := fsys.LockBatch(ctx, targets, "bob", "stolen-ro", time.Time{}, true)
	if err != nil {
		t.Fatalf("LockBatch(steal 0444): %v", err)
	}
	unlockTargets := make([]fsapi.BatchUnlockTarget, count)
	for i, r := range stolen {
		if r.Err != nil || r.Lock == nil || r.Lock.Owner != "bob" {
			t.Fatalf("stolen[%d] = (%v, %v)", i, r.Lock, r.Err)
		}
		unlockTargets[i] = fsapi.BatchUnlockTarget{Path: r.Lock.Path, Token: r.Lock.Token}
	}

	gotLocks, err := fsys.GetLocks(ctx, "/dir", svn.DepthInfinity)
	if err != nil || len(gotLocks) != count {
		t.Fatalf("GetLocks(/dir) = (%d, %v), want %d", len(gotLocks), err, count)
	}
	single, err := fsys.GetLock(ctx, "/dir/sub/f0.txt")
	if err != nil || single == nil || single.Owner != "bob" {
		t.Fatalf("GetLock(f0.txt) = (%v, %v), want bob", single, err)
	}

	// Unlock all 12 read-only 0444 locks and clean up read-only 0444 parent indexes.
	uErrs, err := fsys.UnlockBatch(ctx, unlockTargets, false)
	if err != nil {
		t.Fatalf("UnlockBatch(0444): %v", err)
	}
	for i, uErr := range uErrs {
		if uErr != nil {
			t.Fatalf("UnlockBatch[%d] = %v", i, uErr)
		}
	}
	afterLocks, err := fsys.GetLocks(ctx, "/", svn.DepthInfinity)
	if err != nil || len(afterLocks) != 0 {
		t.Fatalf("GetLocks(after UnlockBatch) = (%v, %v), want empty", afterLocks, err)
	}

	// GetLock and GetLocks on a repository whose db/ directory is absent return empty/nil cleanly.
	ghost := &FS{path: filepath.Join(t.TempDir(), "missing-repo")}
	if lk, gErr := ghost.GetLock(ctx, "/x"); gErr != nil || lk != nil {
		t.Fatalf("ghost.GetLock = (%v, %v), want (nil, nil)", lk, gErr)
	}
	if lks, gErr := ghost.GetLocks(ctx, "/", svn.DepthInfinity); gErr != nil || len(lks) != 0 {
		t.Fatalf("ghost.GetLocks = (%v, %v), want (empty, nil)", lks, gErr)
	}

	// sleepMetadataRetry honors immediate context cancellation.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	var timer *time.Timer
	delay := time.Millisecond
	if sErr := sleepMetadataRetry(cCtx.Done(), cCtx.Err, &timer, &delay); !errors.Is(sErr, context.Canceled) {
		t.Fatalf("sleepMetadataRetry(canceled) = %v, want context.Canceled", sErr)
	}

	// Closing error on the writable temp handle aborts publishPinnedLockInRoot
	// BEFORE renaming over an existing lock file, leaving the destination intact
	// and cleaning up the staged temp file.
	lockRootDir := t.TempDir()
	lockRoot, rErr := os.OpenRoot(lockRootDir)
	if rErr != nil {
		t.Fatalf("OpenRoot(lockRootDir): %v", rErr)
	}
	defer func() { _ = lockRoot.Close() }()
	const dstRel = "locks/abc/abcdef0123456789abcdef0123456789"
	if err = lockRoot.MkdirAll(filepath.Dir(dstRel), 0o750); err != nil {
		t.Fatalf("MkdirAll(locks/abc): %v", err)
	}
	if err = lockRoot.WriteFile(dstRel, []byte("existing-valid-lock\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(existing lock): %v", err)
	}
	tmp, tmpRel, err := openLockTempFileInRoot(lockRoot, filepath.Dir(dstRel), 0o600)
	if err != nil {
		t.Fatalf("openLockTempFileInRoot: %v", err)
	}
	tmpInfo, err := stageLockTemp(tmp, []byte("incomplete-new-lock\n"), 0o444)
	if err != nil {
		t.Fatalf("stageLockTemp: %v", err)
	}
	// Pre-close tmp so tmp.Close() inside pinLockTempBeforeClose fails before rename.
	_ = tmp.Close()
	pubErr := publishPinnedLockInRoot(lockRoot, &lockPublishState{
		tmpRel:  tmpRel,
		relPath: dstRel,
		tmp:     tmp,
		tmpInfo: tmpInfo,
		perm:    0o444,
	})
	if pubErr == nil {
		t.Fatal("expected publishPinnedLockInRoot error when writable temp handle Close fails")
	}
	if gotDst, readErr := lockRoot.ReadFile(dstRel); readErr != nil || string(gotDst) != "existing-valid-lock\n" {
		t.Fatalf("existing lock after failed writable Close = (%q, %v), want (\"existing-valid-lock\\n\", nil)", gotDst, readErr)
	}
	if _, stErr := lockRoot.Stat(tmpRel); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Stat(tmpRel after failed writable Close) = %v, want os.ErrNotExist", stErr)
	}

	verifyPostRenameLockRollback(t, lockRoot, dstRel)
}

func verifyPostRenameLockRollback(t *testing.T, lockRoot *os.Root, dstRel string) {
	t.Helper()

	// 1. Existing destination lock is restored if relPath is substituted before
	// post-rename SameFile verification completes.
	prevInfo, bak, err := prepareLockBackupInRoot(lockRoot, dstRel)
	if err != nil {
		t.Fatalf("prepareLockBackupInRoot(existing): %v", err)
	}
	tmp1, tmpRel1, err := openLockTempFileInRoot(lockRoot, filepath.Dir(dstRel), 0o600)
	if err != nil {
		bak.close()
		t.Fatalf("openLockTempFileInRoot(1): %v", err)
	}
	tmpInfo1, err := stageLockTemp(tmp1, []byte("new-stolen-lock\n"), 0o600)
	if err != nil {
		bak.close()
		t.Fatalf("stageLockTemp(1): %v", err)
	}
	rbErr1 := publishPinnedLockInRoot(lockRoot, &lockPublishState{
		tmpRel:   tmpRel1,
		relPath:  dstRel,
		tmp:      tmp1,
		tmpInfo:  tmpInfo1,
		perm:     0o600,
		prevInfo: prevInfo,
		bak:      bak,
		afterRename: func() {
			_ = lockRoot.Remove(dstRel)
			_ = lockRoot.WriteFile(dstRel, []byte("substituted-corrupt-lock\n"), 0o600)
		},
	})
	if !errors.Is(rbErr1, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedLockInRoot(post-rename substitution with prev) = %v, want ErrFSCorrupt", rbErr1)
	}
	if gotDst, readErr := lockRoot.ReadFile(dstRel); readErr != nil || string(gotDst) != "existing-valid-lock\n" {
		t.Fatalf("restored lock after post-rename substitution = (%q, %v), want \"existing-valid-lock\\n\"", gotDst, readErr)
	}

	// 2. When no destination existed beforehand, a post-rename substitution is removed.
	const freshRel = "locks/abc/11111111111111111111111111111111"
	tmp2, tmpRel2, err := openLockTempFileInRoot(lockRoot, filepath.Dir(freshRel), 0o600)
	if err != nil {
		t.Fatalf("openLockTempFileInRoot(2): %v", err)
	}
	tmpInfo2, err := stageLockTemp(tmp2, []byte("fresh-lock\n"), 0o600)
	if err != nil {
		t.Fatalf("stageLockTemp(2): %v", err)
	}
	rbErr2 := publishPinnedLockInRoot(lockRoot, &lockPublishState{
		tmpRel:  tmpRel2,
		relPath: freshRel,
		tmp:     tmp2,
		tmpInfo: tmpInfo2,
		perm:    0o600,
		afterRename: func() {
			_ = lockRoot.Remove(freshRel)
			_ = lockRoot.WriteFile(freshRel, []byte("substituted-fresh\n"), 0o600)
		},
	})
	if !errors.Is(rbErr2, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedLockInRoot(post-rename substitution without prev) = %v, want ErrFSCorrupt", rbErr2)
	}
	if _, stErr := lockRoot.Stat(freshRel); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Stat(freshRel after rollback) = %v, want os.ErrNotExist", stErr)
	}
}

func verifyInRootSymlinkLockRejection(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "inroot-symlink-locks")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	curPath := filepath.Join(repoDir, "db", "current")
	if err = os.Chmod(curPath, 0o640); err != nil {
		t.Fatalf("Chmod(current 0640): %v", err)
	}

	// 1. In-root symlink db/write-lock -> current fails both FS.Lock and direct
	// withWriteLock with ErrFSCorrupt, while symlinked parent directories still work.
	writeLockPath := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLockPath)
	if err = os.Symlink("current", writeLockPath); err != nil {
		t.Fatalf("Symlink(write-lock -> current): %v", err)
	}
	if _, err = fsys.Lock(ctx, "/a.txt", "", "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(write-lock -> current) = %v, want ErrFSCorrupt", err)
	}
	if err = withWriteLock(ctx, writeLockPath, func() error { return nil }); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("withWriteLock(write-lock -> current) = %v, want ErrFSCorrupt", err)
	}
	parentLink := filepath.Join(t.TempDir(), "db-link")
	if err = os.Symlink(filepath.Join(repoDir, "db"), parentLink); err != nil {
		t.Fatalf("Symlink(db-link -> db): %v", err)
	}
	if err = withWriteLock(ctx, filepath.Join(parentLink, "write-lock"), func() error { return nil }); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("withWriteLock(db-link/write-lock -> current) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(writeLockPath)
	if err = withWriteLock(ctx, filepath.Join(parentLink, "write-lock"), func() error { return nil }); err != nil {
		t.Fatalf("withWriteLock(db-link/write-lock regular) = %v, want nil", err)
	}
	verifyReplacedWriteLockWaiterPreservesActiveLock(t, writeLockPath)

	// 2. In-root symlink db/txn-current-lock -> current fails BeginTxn with ErrFSCorrupt.
	txnCurLockPath := filepath.Join(repoDir, "db", "txn-current-lock")
	_ = os.Remove(txnCurLockPath)
	if err = os.Symlink("current", txnCurLockPath); err != nil {
		t.Fatalf("Symlink(txn-current-lock -> current): %v", err)
	}
	if _, err = fsys.BeginTxn(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(txn-current-lock -> current) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(txnCurLockPath)

	// 3. In-root symlink protorev-lock -> ../current fails OpenTxn with ErrFSCorrupt.
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txImpl := tx.(*Transaction)
	protoLockPath := txImpl.protorevPath() + "-lock"
	_ = os.Remove(protoLockPath)
	if err = os.Symlink("../current", protoLockPath); err != nil {
		t.Fatalf("Symlink(protorev-lock -> ../current): %v", err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(protorev-lock -> ../current) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(protoLockPath)
	if err = os.WriteFile(protoLockPath, nil, 0o600); err != nil {
		t.Fatalf("restore protorev-lock: %v", err)
	}
	_ = tx.Abort(ctx)

	// 4. In-root symlink at db/locks/<shard>/<digest> -> ../../current is rejected
	// by writeLockFile and removeLockFile without altering db/current's mode or contents.
	leafTarget := fsys.lockPath(lockDigest("/sym.txt"))
	if err = os.MkdirAll(filepath.Dir(leafTarget), 0o750); err != nil {
		t.Fatalf("MkdirAll(lock shard): %v", err)
	}
	if err = os.Symlink("../../current", leafTarget); err != nil {
		t.Fatalf("Symlink(leafTarget -> ../../current): %v", err)
	}
	if err = writeLockFile(leafTarget, svn.Props{"path": []byte("/sym.txt")}, 0o444); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("writeLockFile(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	if err = removeLockFile(leafTarget); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("removeLockFile(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	curInfo, err := os.Stat(curPath)
	if err != nil || curInfo.Mode().Perm() != 0o640 {
		t.Fatalf("db/current mode = (%v, %v), want 0640", curInfo, err)
	}
	if gotCur := string(testutil.ReadFile(t, curPath)); gotCur != "0\n" {
		t.Fatalf("db/current = %q, want \"0\\n\"", gotCur)
	}
}

func verifyReplacedWriteLockWaiterPreservesActiveLock(t *testing.T, writeLockPath string) {
	t.Helper()
	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		return
	}
	ctx := t.Context()

	h1Entered := make(chan struct{})
	h1Release := make(chan struct{})
	h1Done := make(chan error, 1)
	go func() {
		h1Done <- withWriteLock(ctx, writeLockPath, func() error {
			close(h1Entered)
			<-h1Release
			return nil
		})
	}()
	<-h1Entered

	keyA, err := physicalLockIdentity(writeLockPath)
	if err != nil {
		close(h1Release)
		t.Fatalf("physicalLockIdentity(A): %v", err)
	}

	w1Entered := make(chan struct{})
	w1Done := make(chan error, 1)
	go func() {
		w1Done <- withWriteLock(ctx, writeLockPath, func() error {
			close(w1Entered)
			return nil
		})
	}()
	waitForGateRefs(t, keyA, 2)

	// Unlink inode A and have H2 create & lock replacement inode B while W1 is
	// still parked on inode A's gate.
	if err = os.Remove(writeLockPath); err != nil {
		close(h1Release)
		t.Fatalf("Remove(inode A): %v", err)
	}
	h2Entered := make(chan struct{})
	h2Release := make(chan struct{})
	h2Done := make(chan error, 1)
	go func() {
		h2Done <- withWriteLock(ctx, writeLockPath, func() error {
			close(h2Entered)
			<-h2Release
			return nil
		})
	}()
	<-h2Entered

	keyB, err := physicalLockIdentity(writeLockPath)
	if err != nil {
		close(h1Release)
		close(h2Release)
		t.Fatalf("physicalLockIdentity(B): %v", err)
	}

	// Release H1: W1 wakes on inode A's gate, observes inode B via pre-open Lstat
	// without opening/closing inode B, and parks on inode B's gate behind H2.
	close(h1Release)
	if h1Err := <-h1Done; h1Err != nil {
		close(h2Release)
		t.Fatalf("H1 withWriteLock: %v", h1Err)
	}
	waitForGateRefs(t, keyB, 2)
	select {
	case <-w1Entered:
		close(h2Release)
		t.Fatal("W1 entered critical section before H2 released replacement inode B")
	default:
	}

	close(h2Release)
	if h2Err := <-h2Done; h2Err != nil {
		t.Fatalf("H2 withWriteLock: %v", h2Err)
	}
	if w1Err := <-w1Done; w1Err != nil {
		t.Fatalf("W1 withWriteLock: %v", w1Err)
	}
}

func waitForGateRefs(t *testing.T, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gatesMu.Lock()
		g := lockGates[key]
		refs := 0
		if g != nil {
			refs = g.refs
		}
		gatesMu.Unlock()
		if refs >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for lockGates[%q].refs >= %d", key, want)
}
