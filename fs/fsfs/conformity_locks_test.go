package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// --- lockfile_ctx_conformity_test.go ---

const lockHelperEnv = "GOSVN_FSFS_LOCK_HELPER_FILE"

func TestLockHelperProcess(t *testing.T) {
	lockTarget := os.Getenv(lockHelperEnv)
	if lockTarget == "" {
		return
	}
	f, err := os.OpenFile(lockTarget, os.O_RDWR|os.O_CREATE, lockFilePerm) //nolint:gosec // test helper target passed by parent test
	if err != nil {
		t.Fatalf("open lock target: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err = lockFile(f); err != nil {
		t.Fatalf("lockFile: %v", err)
	}
	if _, err = os.Stdout.WriteString("LOCKED\n"); err != nil {
		t.Fatalf("write ready marker: %v", err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = unlockFile(f)
}

func TestExternalProcessLockContentionHonorsContextAndRecovery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("cross-process advisory file locks unavailable on wasm")
	}
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(repoDir, "db", "write-lock")
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestLockHelperProcess$") //nolint:gosec // self-exec of current test binary
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+lockPath)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdinPipe.Close()
		_ = cmd.Wait()
	})

	line, err := bufio.NewReader(stdoutPipe).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		t.Fatalf("helper ready marker = (%q, %v)", line, err)
	}

	// While the child process holds the OS advisory lock, a bounded context
	// must time out promptly instead of wedging an OS thread in F_SETLKW/LockFileEx.
	shortCtx, cancelShort := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancelShort()
	called := false
	err = fsys.withDBLock(shortCtx, "write-lock", func() error {
		called = true
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("withDBLock under external contention = (%v, called=%v), want (DeadlineExceeded, false)", err, called)
	}

	// Non-blocking try=true immediately returns ErrFSRepBeingWritten.
	err = fsys.withRepoLock(ctx, "write-lock", true, func() error {
		called = true
		return nil
	})
	if !errors.Is(err, svn.ErrFSRepBeingWritten) || called {
		t.Fatalf("withRepoLock(try=true) = (%v, called=%v), want (ErrFSRepBeingWritten, false)", err, called)
	}

	// Releasing the child process allows a waiting cancelable context to acquire
	// the lock cleanly via pollFileLock.
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = stdinPipe.Close()
	}()
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	acquired := false
	if err = fsys.withDBLock(waitCtx, "write-lock", func() error {
		acquired = true
		return nil
	}); err != nil || !acquired {
		t.Fatalf("withDBLock after external unlock = (%v, acquired=%v), want (nil, true)", err, acquired)
	}
	if err = cmd.Wait(); err != nil {
		t.Fatalf("helper exit: %v", err)
	}
}

func TestClonedRepositoriesSharingInstanceIDDoNotCollideAndSymlinksShareGate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	baseTmp := t.TempDir()
	repoADir := filepath.Join(baseTmp, "repoA")
	repoBDir := filepath.Join(baseTmp, "repoB")

	fsA, err := Create(ctx, repoADir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsA) })

	// Copy repoA -> repoB verbatim so both share the exact same db/uuid instanceID.
	copyTreeForTest(t, repoADir, repoBDir)
	fsB, err := Open(ctx, repoBDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsB) })
	if fsA.InstanceID() == "" || fsA.InstanceID() != fsB.InstanceID() {
		t.Fatalf("expected identical non-empty instanceID across clone: %q vs %q", fsA.InstanceID(), fsB.InstanceID())
	}

	// Hold write-lock on fsA while committing on fsB; fsB must not block on fsA's gate.
	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	errACh := make(chan error, 1)
	go func() {
		errACh <- fsA.withDBLock(ctx, "write-lock", func() error {
			close(enteredA)
			<-releaseA
			return nil
		})
	}()
	<-enteredA

	commitCtx, cancelCommit := context.WithTimeout(ctx, 3*time.Second)
	defer cancelCommit()
	txnB, err := fsB.BeginTxn(commitCtx, 0)
	if err != nil {
		close(releaseA)
		t.Fatalf("BeginTxn on cloned repoB while repoA locked: %v", err)
	}
	rootB, err := txnB.Root(commitCtx)
	if err != nil {
		close(releaseA)
		t.Fatal(err)
	}
	if err = rootB.MakeFile(commitCtx, "/cloned.txt"); err != nil {
		close(releaseA)
		t.Fatal(err)
	}
	if err = rootB.ApplyText(commitCtx, "/cloned.txt", bytes.NewReader([]byte("ok\n"))); err != nil {
		close(releaseA)
		t.Fatal(err)
	}
	if rev, commitErr := txnB.Commit(commitCtx, nil, false); commitErr != nil || rev != 1 {
		close(releaseA)
		t.Fatalf("Commit on cloned repoB = (%d, %v), want (1, nil)", rev, commitErr)
	}

	// Direct gate-identity checks:
	// 1. Cloned repoB has a distinct physical lock key from repoA despite identical instanceID.
	keyA, err := repoLockKey(repoADir, "write-lock")
	if err != nil {
		close(releaseA)
		t.Fatal(err)
	}
	keyB, err := repoLockKey(repoBDir, "write-lock")
	if err != nil || keyA == keyB {
		close(releaseA)
		t.Fatalf("expected distinct physical lock keys for clones: keyA=%q keyB=%q err=%v", keyA, keyB, err)
	}

	// 2. Repo-root symlink, shared db-directory symlinks, and case-varied paths
	// on case-insensitive volumes must all resolve to the exact same gate keyA.
	verifySymlinkAndCaseGateAliases(ctx, t, baseTmp, repoADir, keyA)

	close(releaseA)
	if lockErr := <-errACh; lockErr != nil {
		t.Fatalf("repoA lock holder: %v", lockErr)
	}

	// 3. Legacy format-1 transaction path reuse after Abort (0-1.txn/rev-lock
	// deleted and recreated with a new file inode) retains the exact same
	// repoLockKey so paused callers never open/close a replacement inode under
	// a superseded gate (review comment 5090001544).
	f1Dir := filepath.Join(baseTmp, "legacy-fmt1")
	f1, err := Create(ctx, f1Dir, CreateOptions{Format: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f1) })
	tx1, err := f1.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	relLock1 := tx1.(*Transaction).protoRelative() + "-lock"
	keyBeforeAbort, err := repoLockKey(f1Dir, relLock1)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx1.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	tx2, err := f1.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Abort(ctx) }()
	if tx2.Name() != tx1.Name() {
		t.Fatalf("expected format-1 txn name reuse: %q vs %q", tx2.Name(), tx1.Name())
	}
	keyAfterRecreate, err := repoLockKey(f1Dir, tx2.(*Transaction).protoRelative()+"-lock")
	if err != nil || keyAfterRecreate != keyBeforeAbort {
		t.Fatalf("format-1 reused txn lock key changed across Abort+BeginTxn: (%q, %v), want %q", keyAfterRecreate, err, keyBeforeAbort)
	}
}

func verifySymlinkAndCaseGateAliases(ctx context.Context, t *testing.T, baseTmp, repoADir, keyA string) {
	t.Helper()

	// Case-insensitive volume check (e.g. default macOS APFS / Windows NTFS):
	caseAltDir := filepath.Join(baseTmp, "REPOA")
	if infoOrig, err1 := os.Stat(repoADir); err1 == nil {
		if infoAlt, err2 := os.Stat(caseAltDir); err2 == nil && os.SameFile(infoOrig, infoAlt) {
			keyCase, keyErr := repoLockKey(caseAltDir, "write-lock")
			if keyErr != nil || keyCase != keyA {
				t.Fatalf("case-folded alias key = (%q, %v), want %q", keyCase, keyErr, keyA)
			}
		}
	}

	symlinkPath := filepath.Join(baseTmp, "repoA-link")
	if symErr := os.Symlink(repoADir, symlinkPath); symErr != nil {
		return // Symlinks unavailable (e.g. unprivileged Windows runner).
	}
	keyLink, err := repoLockKey(symlinkPath, "write-lock")
	if err != nil || keyLink != keyA {
		t.Fatalf("repo-symlink lock key = (%q, %v), want %q", keyLink, err, keyA)
	}

	// Two distinct repo root directories whose db/ subdirectories both symlink
	// to repoA's db/ must also share keyA (review comment 5089555849).
	for _, aliasName := range []string{"db-alias-1", "db-alias-2"} {
		aliasRoot := filepath.Join(baseTmp, aliasName)
		if mkErr := os.MkdirAll(aliasRoot, 0o755); mkErr != nil {
			t.Fatal(mkErr)
		}
		if dbSymErr := os.Symlink(filepath.Join(repoADir, "db"), filepath.Join(aliasRoot, "db")); dbSymErr != nil {
			t.Fatal(dbSymErr)
		}
		aliasKey, keyErr := repoLockKey(aliasRoot, "write-lock")
		if keyErr != nil || aliasKey != keyA {
			t.Fatalf("%s lock key = (%q, %v), want %q", aliasName, aliasKey, keyErr, keyA)
		}
	}

	// While fsA holds write-lock (refs == 1 on lockGates[keyA]), verify in-process
	// lockGates[keyA] directly and verify withWriteLock through a directory symlink
	// increments refs on the SAME gate entry (review comment 5089555921).
	gatesMu.Lock()
	gateA := lockGates[keyA]
	refsWhileHeld := 0
	if gateA != nil {
		refsWhileHeld = gateA.refs
	}
	gatesMu.Unlock()
	if gateA == nil || refsWhileHeld != 1 {
		t.Fatalf("expected active lockGates[%q] with refs=1, got (%v, refs=%d)", keyA, gateA, refsWhileHeld)
	}

	wlRealDir := filepath.Join(baseTmp, "wl-real")
	wlLinkDir := filepath.Join(baseTmp, "wl-link")
	if mkErr := os.MkdirAll(wlRealDir, 0o755); mkErr != nil {
		t.Fatal(mkErr)
	}
	if symErr := os.Symlink(wlRealDir, wlLinkDir); symErr != nil {
		t.Fatal(symErr)
	}
	wlRealFile := filepath.Join(wlRealDir, "custom-lock")
	wlLinkFile := filepath.Join(wlLinkDir, "custom-lock")

	wlEntered := make(chan struct{})
	wlRelease := make(chan struct{})
	wlDone := make(chan error, 1)
	go func() {
		wlDone <- withWriteLock(ctx, wlRealFile, func() error {
			close(wlEntered)
			<-wlRelease
			return nil
		})
	}()
	<-wlEntered

	wlKey, err := physicalLockIdentity(wlLinkFile)
	if err != nil {
		close(wlRelease)
		t.Fatal(err)
	}
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- withWriteLock(ctx, wlLinkFile, func() error { return nil })
	}()

	// Poll briefly until the symlink waiter registers on lockGates[wlKey] (refs == 2),
	// proving both paths share the exact same in-process lockGate rather than
	// relying on OS-level flock contention.
	deadline := time.Now().Add(2 * time.Second)
	sharedRefs := 0
	for time.Now().Before(deadline) {
		gatesMu.Lock()
		if g := lockGates[wlKey]; g != nil {
			sharedRefs = g.refs
		}
		gatesMu.Unlock()
		if sharedRefs == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(wlRelease)
	if err1 := <-wlDone; err1 != nil {
		t.Fatal(err1)
	}
	if err2 := <-waiterDone; err2 != nil {
		t.Fatal(err2)
	}
	if sharedRefs != 2 {
		t.Fatalf("withWriteLock symlink waiter did not share lockGates[%q]: max refs=%d, want 2", wlKey, sharedRefs)
	}

	// Recovered panic inside withWriteLock action must still release gate.busy
	// and delete lockGates[wlKey] via deferred cleanup (review comment 5090261245).
	func() {
		defer func() { _ = recover() }()
		_ = withWriteLock(ctx, wlRealFile, func() error {
			panic("boom")
		})
	}()
	if afterErr := withWriteLock(ctx, wlRealFile, func() error { return nil }); afterErr != nil {
		t.Fatalf("withWriteLock after recovered panic = %v", afterErr)
	}
}

func copyTreeForTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRoot.Close() }()

	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(src, p)
		if relErr != nil || rel == "." {
			return relErr
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if d.IsDir() {
			return dstRoot.MkdirAll(rel, info.Mode().Perm())
		}
		data, readErr := srcRoot.ReadFile(rel)
		if readErr != nil {
			return readErr
		}
		return dstRoot.WriteFile(rel, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// --- locks_backup_children_conformity_test.go ---

func TestLockChildrenDigestValidationAndUppercaseCanonicalization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "lock-children-validation")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tRoot.MakeDir(ctx, "/dir"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/dir/a.txt"); err != nil {
		t.Fatalf("MakeFile(a): %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/dir/b.txt"); err != nil {
		t.Fatalf("MakeFile(b): %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	lk, err := fsys.Lock(ctx, "/dir/a.txt", "", "alice", "lock-a", time.Time{}, false)
	if err != nil {
		t.Fatalf("Lock(/dir/a.txt): %v", err)
	}

	// 1. Corrupt children digest in /dir/a.txt's lock file is rejected by
	// GetLock, GetLocks, Lock(steal), and Unlock(breakLock).
	leafDigest := lockDigest("/dir/a.txt")
	leafPath := fsys.lockPath(leafDigest)
	origLeaf := testutil.ReadFile(t, leafPath)
	if err = writeLockFile(leafPath, svn.Props{
		"path":           []byte("/dir/a.txt"),
		"token":          []byte(lk.Token),
		"owner":          []byte("alice"),
		"comment":        []byte("lock-a"),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte(svn.FormatDate(lk.CreationDate)),
		"children":       []byte("not-a-valid-32-hex-md5\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(corrupt children): %v", err)
	}
	if _, err = fsys.GetLock(ctx, "/dir/a.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("GetLock(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if _, err = fsys.GetLocks(ctx, "/dir", svn.DepthInfinity); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("GetLocks(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if _, err = fsys.Lock(ctx, "/dir/a.txt", "", "bob", "steal", time.Time{}, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(steal over corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if err = fsys.Unlock(ctx, "/dir/a.txt", lk.Token, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Unlock(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if err = os.WriteFile(leafPath, origLeaf, 0o600); err != nil {
		t.Fatalf("restore leaf: %v", err)
	}

	// 2. Uppercase MD5 hex in parent index children is canonicalized to lowercase
	// on read (GetLocks, even on case-sensitive filesystems when only uppercase is
	// present) and on disk without creating duplicate entries when locking a
	// sibling or unlocking.
	dirDigest := lockDigest("/dir")
	siblingDigest := lockDigest("/dir/b.txt")
	dirIdxPath := fsys.lockPath(dirDigest)
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(uppercase child): %v", err)
	}
	locksBeforeMutate, err := fsys.GetLocks(ctx, "/dir", svn.DepthInfinity)
	if err != nil || len(locksBeforeMutate) != 1 || locksBeforeMutate["/dir/a.txt"] == nil || locksBeforeMutate["/dir/a.txt"].Token != lk.Token {
		t.Fatalf("GetLocks(uppercase-only parent index before mutate) = (%v, %v), want {/dir/a.txt: %q}", locksBeforeMutate, err, lk.Token)
	}
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n" + leafDigest + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(mixed-case duplicate child): %v", err)
	}
	if _, err = fsys.Lock(ctx, "/dir/b.txt", "", "alice", "lock-b", time.Time{}, false); err != nil {
		t.Fatalf("Lock(/dir/b.txt): %v", err)
	}
	rawDirAfterLock, err := readLockHash(testutil.ReadFile(t, dirIdxPath))
	if err != nil {
		t.Fatalf("readLockHash(dirIdx after Lock): %v", err)
	}
	gotStoredAfterLock := string(rawDirAfterLock["children"])
	if gotStoredAfterLock != strings.ToLower(gotStoredAfterLock) ||
		strings.Count(gotStoredAfterLock, leafDigest) != 1 ||
		strings.Count(gotStoredAfterLock, siblingDigest) != 1 {
		t.Fatalf("raw stored children after Lock = %q, want deduplicated lowercase {%s, %s}", gotStoredAfterLock, leafDigest, siblingDigest)
	}

	// Reseed uppercase leafDigest alongside siblingDigest and verify Unlock removes
	// leafDigest cleanly on disk while leaving only lowercase siblingDigest.
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n" + strings.ToUpper(siblingDigest) + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(uppercase before Unlock): %v", err)
	}
	if err = fsys.Unlock(ctx, "/dir/a.txt", lk.Token, true); err != nil {
		t.Fatalf("Unlock(/dir/a.txt): %v", err)
	}
	rawDirAfterUnlock, err := readLockHash(testutil.ReadFile(t, dirIdxPath))
	if err != nil {
		t.Fatalf("readLockHash(dirIdx after Unlock): %v", err)
	}
	if gotAfterUnlock, wantAfterUnlock := string(rawDirAfterUnlock["children"]), siblingDigest+"\n"; gotAfterUnlock != wantAfterUnlock {
		t.Fatalf("raw stored children after Unlock = %q, want %q", gotAfterUnlock, wantAfterUnlock)
	}

	// 3. In-root symlink at db/current is not followed by lockReferencePermInRoot
	// or readCurrentPermFromRoots / ensureRepCacheFile.
	if runtime.GOOS == "windows" {
		return
	}
	dbDir := filepath.Join(repoDir, "db")
	curPath := filepath.Join(dbDir, "current")
	curOrig := testutil.ReadFile(t, curPath)
	_ = os.Remove(curPath)
	if err = os.Chmod(filepath.Join(dbDir, "write-lock"), 0o660); err != nil {
		t.Fatalf("Chmod(write-lock): %v", err)
	}
	if err = os.Symlink("write-lock", curPath); err != nil {
		t.Fatalf("Symlink(current -> write-lock): %v", err)
	}
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if gotPerm := lockReferencePermInRoot(dbRoot); gotPerm != txnHashFileMode {
		t.Fatalf("lockReferencePermInRoot(symlink current) = %04o, want fallback %04o", gotPerm, txnHashFileMode)
	}
	_ = os.Remove(filepath.Join(dbDir, "rep-cache.db"))
	if rcErr := ensureRepCacheFile(dbDir, filepath.Join(dbDir, "rep-cache.db")); !errors.Is(rcErr, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(symlink current) = %v, want ErrFSCorrupt", rcErr)
	}
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, curOrig, 0o600); err != nil {
		t.Fatalf("restore current: %v", err)
	}
	if !bytes.Equal(testutil.ReadFile(t, curPath), curOrig) {
		t.Fatal("failed to restore current")
	}
}

// --- locks_conformity_test.go ---

// TestLockBatchAndUnlockBatchConformity verifies upstream libsvn_fs_fs/lock.c
// invariants for coalesced LockBatch and UnlockBatch:
//   - Nil/empty/canceled/invalid-owner parameter guards.
//   - Per-target partial failures (directory, nonexistent path with/without
//     revision, stale revision, revision > HEAD, already locked without steal,
//     invalid token, wrong unlock token, wrong unlock owner) succeed on sibling
//     valid targets in the same batch while reporting exact SVN error codes.
//   - Ancestor lock-index digest files (/, /trunk, /trunk/sub) contain every
//     active leaf digest once, are NOT rewritten when stealing an already-indexed
//     lock (lock.c:add_to_digest mtime preservation), and are removed cleanly
//     when the last descendant lock is unlocked unless a lock record also exists.
//   - Digest file permissions inherit db/current's mode bits on POSIX
//     (lock.c:write_digest_file -> svn_io_copy_perms).
func TestLockBatchAndUnlockBatchConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var nilFS *FS
	if _, err := nilFS.LockBatch(ctx, nil, "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.LockBatch = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.UnlockBatch(ctx, nil, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.UnlockBatch = %v, want ErrIncorrectParams", err)
	}

	filesystem, err := Create(ctx, filepath.Join(t.TempDir(), "fs"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.Close() })

	// Empty batches succeed as no-ops.
	if res, bErr := filesystem.LockBatch(ctx, nil, "alice", "", time.Time{}, false); bErr != nil || res != nil {
		t.Fatalf("LockBatch(empty) = (%v, %v), want (nil, nil)", res, bErr)
	}
	if errs, bErr := filesystem.UnlockBatch(ctx, nil, false); bErr != nil || errs != nil {
		t.Fatalf("UnlockBatch(empty) = (%v, %v), want (nil, nil)", errs, bErr)
	}

	mkLock := func(p, tok string, rev svn.Revnum, check, dav bool) fsapi.BatchLockTarget {
		var t fsapi.BatchLockTarget
		t.Path, t.Token, t.Revision, t.CheckRevision, t.DAVComment = p, tok, rev, check, dav
		return t
	}
	mkUnlock := func(p, tok string) fsapi.BatchUnlockTarget {
		var t fsapi.BatchUnlockTarget
		t.Path, t.Token = p, tok
		return t
	}

	// Canceled context returns context.Canceled directly (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, bErr := filesystem.LockBatch(canceled, []fsapi.BatchLockTarget{mkLock("/a", "opaquelocktoken:1", 0, false, false)}, "alice", "", time.Time{}, false); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("LockBatch(canceled) = %v, want context.Canceled", bErr)
	}
	if _, bErr := filesystem.UnlockBatch(canceled, []fsapi.BatchUnlockTarget{mkUnlock("/a", "opaquelocktoken:1")}, false); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("UnlockBatch(canceled) = %v, want context.Canceled", bErr)
	}

	// Invalid batch-level owner or comment with NUL byte fails upfront.
	for _, bad := range []struct {
		owner, comment string
	}{
		{"", "ok"},
		{"al\x00ice", "ok"},
		{"alice", "bad\x00comment"},
	} {
		if _, bErr := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{mkLock("/a", "opaquelocktoken:1", 0, false, false)}, bad.owner, bad.comment, time.Time{}, false); !errors.Is(bErr, svn.ErrIncorrectParams) {
			t.Fatalf("LockBatch(owner=%q, comment=%q) = %v, want ErrIncorrectParams", bad.owner, bad.comment, bErr)
		}
	}

	// Seed r1 (/trunk/sub/a.txt, b.txt, exp.txt) and r2 (modify b.txt so CreatedRev=2).
	txn1, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Root, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/trunk", "/trunk/sub"} {
		if err = r1Root.MakeDir(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/trunk/sub/a.txt", "/trunk/sub/b.txt", "/trunk/sub/exp.txt"} {
		if err = r1Root.MakeFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		if err = r1Root.ApplyText(ctx, f, strings.NewReader("v1\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txn2, err := filesystem.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Root, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Root.ApplyText(ctx, "/trunk/sub/b.txt", strings.NewReader("v2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		if err = os.Chmod(filepath.Join(filesystem.path, "db", "current"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-create an already-expired lock on /trunk/sub/exp.txt; LockBatch must
	// replace it without requiring steal=true.
	past := time.Now().UTC().Add(-time.Hour)
	if _, err = filesystem.Lock(ctx, "/trunk/sub/exp.txt", "opaquelocktoken:expired", "bob", "old", past, false); err != nil {
		t.Fatal(err)
	}

	// Execute a mixed batch with valid and invalid targets.
	batchTargets := []fsapi.BatchLockTarget{
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:a1", 1, true, true),
		mkLock("/trunk/sub", "opaquelocktoken:dir", 2, true, false),                             // ErrFSNotFile
		mkLock("/trunk/sub/missing.txt", "opaquelocktoken:m1", 2, true, false),                  // ErrFSOutOfDate (valid rev)
		mkLock("/trunk/sub/missing2.txt", "opaquelocktoken:m2", svn.InvalidRevnum, true, false), // ErrFSNotFound
		mkLock("/trunk/sub/b.txt", "opaquelocktoken:stale", 1, true, false),                     // ErrFSOutOfDate (created=2 > 1)
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:future", 99, true, false),                   // ErrFSNoSuchRevision
		mkLock("/", "opaquelocktoken:root", 2, true, false),                                     // ErrIncorrectParams
		mkLock("/trunk/sub/b.txt", "bad\x00tok", 2, true, false),                                // ErrIncorrectParams
		mkLock("/trunk/sub/b.txt", "opaquelocktoken:b1", 2, true, false),                        // OK
		mkLock("/trunk/sub/exp.txt", "opaquelocktoken:exp-new", 1, true, false),                 // OK (replaces expired)
	}
	res, err := filesystem.LockBatch(ctx, batchTargets, "alice", "batch comment", time.Time{}, false)
	if err != nil {
		t.Fatalf("LockBatch: %v", err)
	}
	wantCodes := []svn.Code{
		0,
		svn.ErrFSNotFile,
		svn.ErrFSOutOfDate,
		svn.ErrFSNotFound,
		svn.ErrFSOutOfDate,
		svn.ErrFSNoSuchRevision,
		svn.ErrIncorrectParams,
		svn.ErrIncorrectParams,
		0,
		0,
	}
	for i, want := range wantCodes {
		if want == 0 {
			if res[i].Err != nil || res[i].Lock == nil {
				t.Fatalf("target[%d] (%s) = (%v, %v), want lock", i, batchTargets[i].Path, res[i].Lock, res[i].Err)
			}
			continue
		}
		if !errors.Is(res[i].Err, want) {
			t.Fatalf("target[%d] (%s) err = %v, want %v", i, batchTargets[i].Path, res[i].Err, want)
		}
	}
	if !res[0].Lock.IsDAVComment || res[8].Lock.IsDAVComment {
		t.Fatalf("DAVComment propagation mismatch: a=%v b=%v", res[0].Lock.IsDAVComment, res[8].Lock.IsDAVComment)
	}

	// Verify POSIX permission inheritance from db/current (0640).
	if runtime.GOOS != "windows" {
		leafInfo, statErr := os.Stat(filesystem.lockPath(lockDigest("/trunk/sub/a.txt")))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if gotPerm := leafInfo.Mode().Perm(); gotPerm != 0o640 {
			t.Fatalf("leaf lock file perm = %04o, want 0640", gotPerm)
		}
	}

	// Verify GetLocks at all depths sees all 3 active locks.
	allLocks, err := filesystem.GetLocks(ctx, "/trunk", svn.DepthInfinity)
	if err != nil || len(allLocks) != 3 {
		t.Fatalf("GetLocks(/trunk, infinity) = (%v, %v), want 3 locks", allLocks, err)
	}

	// Verify stealing an already-locked path skips rewriting ancestor index files
	// (lock.c:add_to_digest origCount == newCount optimization).
	rootIdxPath := filesystem.lockPath(lockDigest("/"))
	backdate := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err = os.Chtimes(rootIdxPath, backdate, backdate); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(rootIdxPath)
	if err != nil {
		t.Fatal(err)
	}
	stealRes, err := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:a2", 2, true, false),
	}, "bob", "stolen", time.Time{}, true)
	if err != nil || stealRes[0].Err != nil {
		t.Fatalf("steal LockBatch = (%v, %v)", stealRes, err)
	}
	afterInfo, err := os.Stat(rootIdxPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("stealing already-indexed lock rewrote root index (mtime %v -> %v)", beforeInfo.ModTime(), afterInfo.ModTime())
	}

	// UnlockBatch with partial failures (wrong owner, wrong token, missing lock)
	// unlocks valid targets and leaves failed targets intact.
	aliceCtx := fsaccess.WithUser(ctx, "alice")
	unlockErrs, err := filesystem.UnlockBatch(aliceCtx, []fsapi.BatchUnlockTarget{
		mkUnlock("/trunk/sub/a.txt", "opaquelocktoken:a2"),        // owned by bob -> ErrFSLockOwnerMismatch
		mkUnlock("/trunk/sub/b.txt", "opaquelocktoken:wrong"),     // wrong token -> ErrFSNoSuchLock
		mkUnlock("/trunk/sub/b.txt", "opaquelocktoken:b1"),        // OK
		mkUnlock("/trunk/sub/exp.txt", "opaquelocktoken:exp-new"), // OK
	}, false)
	if err != nil {
		t.Fatalf("UnlockBatch: %v", err)
	}
	if !errors.Is(unlockErrs[0], svn.ErrFSLockOwnerMismatch) {
		t.Fatalf("unlock[0] = %v, want ErrFSLockOwnerMismatch", unlockErrs[0])
	}
	if !errors.Is(unlockErrs[1], svn.ErrFSNoSuchLock) {
		t.Fatalf("unlock[1] = %v, want ErrFSNoSuchLock", unlockErrs[1])
	}
	if unlockErrs[2] != nil || unlockErrs[3] != nil {
		t.Fatalf("unlock[2..3] = (%v, %v), want nil", unlockErrs[2], unlockErrs[3])
	}

	// Break remaining lock on a.txt and verify all ancestor index files are removed.
	breakErrs, err := filesystem.UnlockBatch(ctx, []fsapi.BatchUnlockTarget{
		{Path: "/trunk/sub/a.txt"},
	}, true)
	if err != nil || breakErrs[0] != nil {
		t.Fatalf("break UnlockBatch = (%v, %v)", breakErrs, err)
	}
	for _, anc := range []string{"/", "/trunk", "/trunk/sub"} {
		if _, statErr := os.Stat(filesystem.lockPath(lockDigest(anc))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected empty ancestor index %s to be removed, stat=%v", anc, statErr)
		}
	}

	// Verify lock.c:delete_from_digest edge case: if a digest file holds BOTH a
	// lock ("path") and "children", removing the last child preserves the lock!
	hybridDigest := lockDigest("/trunk/sub")
	hybridProps := svn.Props{
		"path":           []byte("/trunk/sub"),
		"token":          []byte("opaquelocktoken:hybrid"),
		"owner":          []byte("alice"),
		"comment":        []byte(""),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
		"children":       []byte(lockDigest("/trunk/sub/a.txt") + "\n"),
	}
	if err = writeLockFile(filesystem.lockPath(hybridDigest), hybridProps, 0o644); err != nil {
		t.Fatal(err)
	}
	if err = updateLockIndexBatch(filesystem.lockPath(hybridDigest), []string{lockDigest("/trunk/sub/a.txt")}, false, 0o644); err != nil {
		t.Fatal(err)
	}
	rawHybrid, err := os.ReadFile(filesystem.lockPath(hybridDigest))
	if err != nil {
		t.Fatalf("hybrid digest file unexpectedly deleted: %v", err)
	}
	parsedHybrid, err := hashfile.Read(strings.NewReader(string(rawHybrid)))
	if err != nil || string(parsedHybrid["path"]) != "/trunk/sub" || parsedHybrid["children"] != nil {
		t.Fatalf("unexpected hybrid props after child removal: %v (err=%v)", parsedHybrid, err)
	}
}

func TestLockBatchConcurrentContention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	filesystem, err := Create(ctx, filepath.Join(t.TempDir(), "fs"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.Close() })

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	const files = 8
	for i := range files {
		p := fmt.Sprintf("/dir/f%d.txt", i)
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, strings.NewReader("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Race 6 goroutines trying to LockBatch the same 8 files without steal:
	// serialized under write-lock, every file must have exactly 1 winner and 5 ErrFSPathAlreadyLocked losers.
	const workers = 6
	var wins [files]int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			targets := make([]fsapi.BatchLockTarget, files)
			for i := range files {
				targets[i] = fsapi.BatchLockTarget{
					Path:          fmt.Sprintf("/dir/f%d.txt", i),
					Token:         fmt.Sprintf("opaquelocktoken:w%d-f%d", w, i),
					Revision:      1,
					CheckRevision: true,
				}
			}
			res, bErr := filesystem.LockBatch(ctx, targets, fmt.Sprintf("user%d", w), "race", time.Time{}, false)
			if bErr != nil {
				t.Errorf("worker %d LockBatch err: %v", w, bErr)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for i, r := range res {
				if r.Err == nil {
					wins[i]++
				} else if !errors.Is(r.Err, svn.ErrFSPathAlreadyLocked) {
					t.Errorf("worker %d file %d unexpected err: %v", w, i, r.Err)
				}
			}
		})
	}
	wg.Wait()
	for i, w := range wins {
		if w != 1 {
			t.Fatalf("file %d had %d lock winners, want 1", i, w)
		}
	}
}

func TestLockAutoTokenNegativeExpirationAndIndexCorruptionConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	filesystem, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.Close() })

	seedLockConformityFiles(t, filesystem, 12)
	verifyLockTokenAndExpirationRules(t, filesystem, repoDir)
	verifyLockIndexAndFileCorruptionGuards(t, filesystem)
	verifyLongPathLockDigestParity(t)
}

func seedLockConformityFiles(t *testing.T, filesystem *FS, count int) {
	t.Helper()
	ctx := t.Context()
	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		p := fmt.Sprintf("/trunk/f%02d.txt", i)
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, strings.NewReader("data\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
}

func verifyLockTokenAndExpirationRules(t *testing.T, filesystem *FS, repoDir string) {
	t.Helper()
	ctx := t.Context()

	// 1. Pre-epoch negative expiration timestamps fail upfront with ErrIncorrectParams
	// (subversion/libsvn_fs/fs-loader.c:svn_fs_lock_many) without touching db/locks.
	for _, negExp := range []time.Time{
		time.Unix(-1, 0).UTC(),
		time.Date(1969, 12, 31, 23, 59, 59, 999999000, time.UTC),
	} {
		if _, err := filesystem.Lock(ctx, "/trunk/f00.txt", "opaquelocktoken:neg", "alice", "", negExp, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Lock(expiration=%v) = %v, want ErrIncorrectParams", negExp, err)
		}
	}
	if got, err := filesystem.GetLock(ctx, "/trunk/f00.txt"); err != nil || got != nil {
		t.Fatalf("GetLock after rejected negative expiration = (%+v, %v), want (nil, nil)", got, err)
	}

	// 2. Non-ASCII and ASCII control characters are rejected at Lock entry,
	// whereas printable ASCII space (0x20) is permitted per fs-loader.c:1383.
	for _, badToken := range []string{
		"opaquelocktoken:ctrl\x1fhere",
		"opaquelocktoken:tab\there",
		"opaquelocktoken:ümlaut",
		"opaquelocktoken:\x80high",
	} {
		if _, err := filesystem.Lock(ctx, "/trunk/f00.txt", badToken, "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Lock(token=%q) = %v, want ErrIncorrectParams", badToken, err)
		}
	}

	// 3. Empty token auto-generates distinct opaquelocktoken:<uuid> URIs
	// (subversion/libsvn_fs_fs/lock.c:lock_body -> svn_fs_fs__generate_lock_token).
	lk0, err := filesystem.Lock(ctx, "/trunk/f00.txt", "", "alice", "auto single", time.Time{}, false)
	if err != nil || lk0 == nil || !strings.HasPrefix(lk0.Token, "opaquelocktoken:") {
		t.Fatalf("Lock(empty token) = (%+v, %v), want generated opaquelocktoken", lk0, err)
	}
	batchRes, err := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{
		{Path: "/trunk/f01.txt"},
		{Path: "/trunk/f02.txt"},
	}, "alice", "auto batch", time.Time{}, false)
	if err != nil || batchRes[0].Err != nil || batchRes[1].Err != nil {
		t.Fatalf("LockBatch(empty tokens) = (%+v, %v)", batchRes, err)
	}
	if !strings.HasPrefix(batchRes[0].Lock.Token, "opaquelocktoken:") ||
		!strings.HasPrefix(batchRes[1].Lock.Token, "opaquelocktoken:") ||
		batchRes[0].Lock.Token == batchRes[1].Lock.Token {
		t.Fatalf("generated tokens not unique opaquelocktoken URIs: %q vs %q", batchRes[0].Lock.Token, batchRes[1].Lock.Token)
	}

	// Native svnadmin lslocks interoperability check when installed.
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		out, cmdErr := exec.CommandContext(ctx, svnadmin, "lslocks", repoDir).CombinedOutput() //nolint:gosec // test binary invocation on t.TempDir()
		if cmdErr != nil {
			t.Fatalf("svnadmin lslocks failed: %v\n%s", cmdErr, out)
		}
		if !strings.Contains(string(out), lk0.Token) || !strings.Contains(string(out), batchRes[0].Lock.Token) {
			t.Fatalf("svnadmin lslocks missing generated tokens:\n%s", out)
		}
	}
}

func verifyLockIndexAndFileCorruptionGuards(t *testing.T, filesystem *FS) {
	t.Helper()
	ctx := t.Context()

	// Lock 10 files so GetLocks exercises visitedLockDigests spill (>8 entries)
	// and deduplicates repeated child digests injected into the parent index.
	targets := make([]fsapi.BatchLockTarget, 9)
	for i := range targets {
		targets[i] = fsapi.BatchLockTarget{Path: fmt.Sprintf("/trunk/f%02d.txt", i+3)}
	}
	if _, err := filesystem.LockBatch(ctx, targets, "alice", "spill", time.Time{}, true); err != nil {
		t.Fatal(err)
	}
	trunkIdx := filesystem.lockPath(lockDigest("/trunk"))
	dupDigest := lockDigest("/trunk/f03.txt")
	var childrenList strings.Builder
	for i := range 12 {
		childrenList.WriteString(lockDigest(fmt.Sprintf("/trunk/f%02d.txt", i)))
		childrenList.WriteByte('\n')
	}
	// Append duplicate leaf digests at the end.
	childrenList.WriteString(dupDigest + "\n" + dupDigest + "\n")
	if err := writeLockFile(trunkIdx, svn.Props{"children": []byte(childrenList.String())}, 0o600); err != nil {
		t.Fatal(err)
	}
	locks, err := filesystem.GetLocks(ctx, "/trunk", svn.DepthInfinity)
	if err != nil || len(locks) != 12 {
		t.Fatalf("GetLocks(/trunk) with duplicate index entries = (%d, %v), want 12", len(locks), err)
	}

	// Inject a corrupt non-MD5 child token into /trunk's index: both GetLocks and
	// updateLockIndexBatch (via Lock/Unlock) must fail with ErrFSCorrupt.
	if err = writeLockFile(trunkIdx, svn.Props{"children": []byte("not-a-valid-md5-digest\n")}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = filesystem.GetLocks(ctx, "/trunk", svn.DepthInfinity); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("GetLocks(corrupt child digest) = %v, want ErrFSCorrupt", err)
	}
	if err = filesystem.Unlock(ctx, "/trunk/f00.txt", "", true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Unlock(corrupt parent index child digest) = %v, want ErrFSCorrupt", err)
	}

	// Replace a lock file path with a directory (and on POSIX, a readable character
	// device symlink /dev/null that would succeed under ReadFileLimit if not checked
	// up front): readLockBytes must report ErrFSCorrupt ("lock file is not a regular file").
	badLockPath := filesystem.lockPath(lockDigest("/trunk/nonregular.txt"))
	if err = os.MkdirAll(badLockPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err = filesystem.GetLock(ctx, "/trunk/nonregular.txt"); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "lock file is not a regular file") {
		t.Fatalf("GetLock(directory at lock path) = %v, want ErrFSCorrupt not a regular file", err)
	}
	if runtime.GOOS != "windows" {
		devLockPath := filesystem.lockPath(lockDigest("/trunk/devnull.txt"))
		if err = os.MkdirAll(filepath.Dir(devLockPath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink("/dev/null", devLockPath); err != nil {
			t.Fatal(err)
		}
		if _, err = filesystem.GetLock(ctx, "/trunk/devnull.txt"); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "lock file is not a regular file") {
			t.Fatalf("GetLock(/dev/null symlink at lock path) = %v, want ErrFSCorrupt not a regular file", err)
		}
	}

	// On-disk lock files with control/non-ASCII tokens or control-char paths fail with ErrFSCorrupt.
	for _, badProps := range []svn.Props{
		{
			"path":           []byte("/trunk/f01.txt"),
			"token":          []byte("opaquelocktoken:with\x1fctrl"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
		},
		{
			"path":           []byte("/trunk/f01.txt"),
			"token":          []byte("opaquelocktoken:\x80nonascii"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
		},
		{
			"path":           []byte("/trunk/bad\x01name.txt"),
			"token":          []byte("opaquelocktoken:ctrlpath"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
		},
	} {
		if _, parseErr := parseLock(badProps); !errors.Is(parseErr, svn.ErrFSCorrupt) {
			t.Fatalf("parseLock(%v) = %v, want ErrFSCorrupt", badProps, parseErr)
		}
	}
}

func verifyLongPathLockDigestParity(t *testing.T) {
	t.Helper()
	for _, n := range []int{48, 256, 257, 600} {
		longPath := "/" + strings.Repeat("a", n-1)
		sum := md5.Sum([]byte(longPath))
		want := hex.EncodeToString(sum[:])
		if got := lockDigest(longPath); got != want {
			t.Fatalf("lockDigest(len=%d) = %q, want %q", n, got, want)
		}
	}
}

// --- locks_pool_conformity_test.go ---

func TestWriteLockFileCollisionRetryAndUUIDFallback(t *testing.T) {
	shardDir := filepath.Join(t.TempDir(), "locks", "abc")
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		t.Fatal(err)
	}
	digest := "abcdef0123456789abcdef0123456789"
	target := filepath.Join(shardDir, digest)
	props := svn.Props{
		"path":           []byte("/trunk/a.txt"),
		"token":          []byte("opaquelocktoken:collision"),
		"owner":          []byte("alice"),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
	}

	// 1. Occupy the next sequence slot: writeLockFile retries to the next slot,
	// preserves the stale file untouched, and leaves no new staging file behind.
	firstStale := filepath.Join(shardDir, ".tmp-"+strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase))
	if err := os.WriteFile(firstStale, []byte("stale-one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeLockFile(target, props, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(firstStale); err != nil || string(got) != "stale-one" { //nolint:gosec // test temp dir
		t.Fatalf("first stale file = (%q, %v), want preserved \"stale-one\"", got, err)
	}
	if lock, _, err := readLockFile(target); err != nil || lock == nil || lock.Token != "opaquelocktoken:collision" {
		t.Fatalf("readLockFile(after single collision) = (%+v, %v)", lock, err)
	}

	// 2. Exhaust all maxTxnTempRetries sequence slots: writeLockFile falls back
	// to randomUUID(), preserves all stale files, and leaves no extra temp file.
	nextSeq := txnHashTmpSeq.Load() + 1
	staleFiles := make([]string, 0, maxTxnTempRetries+1)
	staleFiles = append(staleFiles, firstStale)
	for i := range maxTxnTempRetries {
		stale := filepath.Join(shardDir, ".tmp-"+strconv.FormatUint(nextSeq+uint64(i), txnSequenceBase))
		if err := os.WriteFile(stale, []byte("stale-many"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleFiles = append(staleFiles, stale)
	}
	props["token"] = []byte("opaquelocktoken:fallback")
	if err := writeLockFile(target, props, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stale := range staleFiles[1:] {
		if got, err := os.ReadFile(stale); err != nil || string(got) != "stale-many" { //nolint:gosec // test temp dir
			t.Fatalf("stale file %s = (%q, %v), want preserved \"stale-many\"", stale, got, err)
		}
	}
	if lock, _, err := readLockFile(target); err != nil || lock == nil || lock.Token != "opaquelocktoken:fallback" {
		t.Fatalf("readLockFile(after UUID fallback) = (%+v, %v)", lock, err)
	}
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1+len(staleFiles) {
		t.Fatalf("shard entries = %d, want %d (no leaked temp file)", len(entries), 1+len(staleFiles))
	}
}

func TestLocksOnDiskValidationAndUnchangedIndexSkipConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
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
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	if _, err = fsys.Lock(ctx, "/trunk/a.txt", "opaquelocktoken:a", "alice", "ok", time.Time{}, false); err != nil {
		t.Fatal(err)
	}

	// 1. parseLock rejects non-canonical/root paths, control-char tokens, and NUL owner/comment.
	created := []byte("2026-01-01T00:00:00.000000Z")
	for _, badProps := range []svn.Props{
		{
			"path":           []byte("/"),
			"token":          []byte("opaquelocktoken:root"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("trunk/a.txt"),
			"token":          []byte("opaquelocktoken:rel"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt/"),
			"token":          []byte("opaquelocktoken:slash"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:bad\ntoken"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:ok"),
			"owner":          []byte("ali\x00ce"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:ok"),
			"owner":          []byte("alice"),
			"comment":        []byte("hi\x00there"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
	} {
		if _, pErr := parseLock(badProps); !errors.Is(pErr, svn.ErrFSCorrupt) {
			t.Fatalf("parseLock(%v) = %v, want ErrFSCorrupt", badProps["path"], pErr)
		}
	}

	// Corrupting an on-disk lock leaf surfaces ErrFSCorrupt on GetLock / GetLocks.
	bDigest := lockDigest("/trunk/b.txt")
	if err = writeLockFile(fsys.lockPath(bDigest), svn.Props{
		"path":           []byte("/trunk/b.txt"),
		"token":          []byte("opaquelocktoken:bad\rtoken"),
		"owner":          []byte("alice"),
		"is_dav_comment": []byte("0"),
		"creation_date":  created,
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, gErr := fsys.GetLock(ctx, "/trunk/b.txt"); !errors.Is(gErr, svn.ErrFSCorrupt) {
		t.Fatalf("GetLock(corrupt token) = %v, want ErrFSCorrupt", gErr)
	}
	_ = os.Remove(fsys.lockPath(bDigest))

	// 2. updateLockIndexBatch(!add) is a no-op when the digest is absent from an
	// existing parent index (does not rewrite the parent file) AND when the
	// parent index file does not exist on disk.
	trunkIndexPath := fsys.lockPath(lockDigest("/trunk"))
	past := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC)
	if err = os.Chtimes(trunkIndexPath, past, past); err != nil {
		t.Fatal(err)
	}
	if err = updateLockIndexBatch(trunkIndexPath, []string{bDigest}, false, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(trunkIndexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("unchanged parent index rewritten: mtime=%v, want %v", info.ModTime(), past)
	}
	if err = updateLockIndexBatch(fsys.lockPath(lockDigest("/absent-dir")), []string{bDigest}, false, 0o600); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkLockGetUnlockCycle(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		b.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/readme.txt"); err != nil {
		b.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, lErr := fsys.Lock(ctx, "/trunk/readme.txt", "opaquelocktoken:bench", "alice", "bench", time.Time{}, true); lErr != nil {
			b.Fatal(lErr)
		}
		if _, gErr := fsys.GetLock(ctx, "/trunk/readme.txt"); gErr != nil {
			b.Fatal(gErr)
		}
		if uErr := fsys.Unlock(ctx, "/trunk/readme.txt", "opaquelocktoken:bench", false); uErr != nil {
			b.Fatal(uErr)
		}
	}
}
