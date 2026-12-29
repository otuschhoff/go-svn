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

	// Opening repoA through a symlink must share the SAME in-process lockGate
	// while fsA holds write-lock so POSIX F_SETLK cannot be split across handles.
	symlinkPath := filepath.Join(baseTmp, "repoA-link")
	if symErr := os.Symlink(repoADir, symlinkPath); symErr == nil {
		fsLink, openErr := Open(ctx, symlinkPath)
		if openErr != nil {
			close(releaseA)
			t.Fatalf("Open(symlink): %v", openErr)
		}
		t.Cleanup(func() { testutil.Close(t, fsLink) })
		tryErr := fsLink.withRepoLock(ctx, "write-lock", true, func() error { return nil })
		if !errors.Is(tryErr, svn.ErrFSRepBeingWritten) {
			close(releaseA)
			t.Fatalf("symlink handle did not share lockGate with real handle: %v", tryErr)
		}
	}

	close(releaseA)
	if lockErr := <-errACh; lockErr != nil {
		t.Fatalf("repoA lock holder: %v", lockErr)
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
