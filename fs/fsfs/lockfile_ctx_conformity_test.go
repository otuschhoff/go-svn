package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
