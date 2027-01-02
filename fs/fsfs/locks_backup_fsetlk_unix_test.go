//go:build !windows && !js && !wasip1

package fsfs

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func tryRawLockBackupFSetlk(f *os.File) error {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	return unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func unlockRawLockBackupFSetlk(f *os.File) {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	_ = unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}

func TestLockBackupLinkatPreservesRawPOSIXFSetlkAndPreservesOnRollbackFailure(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_LOCKBAK_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawLockBackupFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "lockbak-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	txnLockPath := filepath.Join(dbDir, "txn-current-lock")
	extTargetPath := filepath.Join(t.TempDir(), "cross-repo-locked-file")
	if err = os.WriteFile(extTargetPath, []byte("END\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(extTargetPath): %v", err)
	}

	for _, p := range []string{wlPath, txnLockPath, extTargetPath} {
		f, oErr := os.OpenFile(p, os.O_RDWR, 0) //nolint:gosec // raw F_SETLK lock target
		if oErr != nil {
			t.Fatalf("OpenFile(%s): %v", p, oErr)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err = tryRawLockBackupFSetlk(f); err != nil {
			t.Fatalf("tryRawLockBackupFSetlk(%s): %v", p, err)
		}
		t.Cleanup(func() { unlockRawLockBackupFSetlk(f) })
	}

	digest := lockDigest("/a.txt")
	relLock := lockRelPath(digest)
	absLock := fsys.lockPath(digest)
	if err = os.MkdirAll(filepath.Dir(absLock), 0o755); err != nil {
		t.Fatalf("MkdirAll(lock shard): %v", err)
	}

	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Hard links from lock file to write-lock or txn-current-lock are rejected
	// before touching any descriptor, preserving F_SETLK.
	for _, aliasTarget := range []string{wlPath, txnLockPath} {
		_ = os.Remove(absLock)
		if err = os.Link(aliasTarget, absLock); err != nil {
			t.Fatalf("Link(%s -> lock): %v", aliasTarget, err)
		}
		if wErr := writeLockFileInRoot(dbRoot, relLock, absLock, svn.Props{"children": []byte(digest + "\n")}, 0o600); !errors.Is(wErr, svn.ErrFSCorrupt) {
			t.Fatalf("writeLockFileInRoot(hardlink -> %s) = %v, want ErrFSCorrupt", aliasTarget, wErr)
		}
	}

	// 2. Hard link from lock file to a cross-repo / external file holding raw F_SETLK:
	// linkat-based backup replaces the lock entry without opening or closing the
	// old inode, keeping the external raw F_SETLK lock intact!
	_ = os.Remove(absLock)
	if err = os.Link(extTargetPath, absLock); err != nil {
		t.Fatalf("Link(extTargetPath -> lock): %v", err)
	}
	if wErr := writeLockFileInRoot(dbRoot, relLock, absLock, svn.Props{"children": []byte(digest + "\n")}, 0o600); wErr != nil {
		t.Fatalf("writeLockFileInRoot(hardlink -> extTargetPath): %v", wErr)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	for _, lockedPath := range []string{wlPath, txnLockPath, extTargetPath} {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestLockBackupLinkatPreservesRawPOSIXFSetlkAndPreservesOnRollbackFailure$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_LOCKBAK_RAW_FSETLK="+lockedPath)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("child raw F_SETLK probe for %s failed (%v):\n%s", lockedPath, cErr, out)
		}
	}

	// 3. Rollback failure (non-empty directory substitution and post-restore
	// substitution) preserves .lock-bak-* on disk and reports its recovery path.
	origLockBytes := testutil.ReadFile(t, absLock)
	prevInfo, bak, err := prepareLockBackupInRoot(dbRoot, relLock)
	if err != nil {
		t.Fatalf("prepareLockBackupInRoot: %v", err)
	}
	savedBakRel := bak.linkRel
	_ = os.Remove(absLock)
	if err = os.Mkdir(absLock, 0o700); err != nil {
		t.Fatalf("Mkdir(absLock): %v", err)
	}
	if err = os.WriteFile(filepath.Join(absLock, "occupant"), []byte("busy"), 0o600); err != nil {
		t.Fatalf("WriteFile(occupant): %v", err)
	}
	restoreErr := restoreLockBackupInRoot(dbRoot, relLock, &bak, prevInfo, "corrupt")
	if restoreErr == nil || !strings.Contains(restoreErr.Error(), savedBakRel) {
		t.Fatalf("restoreLockBackupInRoot(nonempty dir) = %v, want error mentioning %s", restoreErr, savedBakRel)
	}
	preservedBytes := testutil.ReadFile(t, filepath.Join(dbDir, savedBakRel))
	if !bytes.Equal(preservedBytes, origLockBytes) {
		t.Fatalf("preserved lock backup = %q, want %q", preservedBytes, origLockBytes)
	}

	// Also verify post-restore substitution before verifyStagedEntryInRoot preserves .lock-bak-*.
	_ = os.RemoveAll(absLock)
	if err = os.WriteFile(absLock, origLockBytes, 0o600); err != nil {
		t.Fatalf("restore absLock: %v", err)
	}
	prevInfo2, bak2, err := prepareLockBackupInRoot(dbRoot, relLock)
	if err != nil {
		t.Fatalf("prepareLockBackupInRoot(2): %v", err)
	}
	savedBakRel2 := bak2.linkRel
	_ = os.Remove(absLock)
	if err = os.WriteFile(absLock, []byte("corrupt1\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt1): %v", err)
	}
	subErr := restoreLockLinkBackupInRoot(dbRoot, relLock, &bak2, prevInfo2, "corrupt", func() {
		_ = os.Remove(absLock)
		_ = os.WriteFile(absLock, []byte("corrupt2\n"), 0o600)
	})
	bak2.close()
	if !errors.Is(subErr, svn.ErrFSCorrupt) || !strings.Contains(subErr.Error(), savedBakRel2) {
		t.Fatalf("restoreLockLinkBackupInRoot(post-restore substitution) = %v, want ErrFSCorrupt mentioning %s", subErr, savedBakRel2)
	}
	if !bytes.Equal(testutil.ReadFile(t, filepath.Join(dbDir, savedBakRel2)), origLockBytes) {
		t.Fatal("preserved2 lock backup mismatch")
	}

	// Missing/inaccessible .lock-bak-* during rollback still names bak.linkRel in the error.
	savedMissingRel := filepath.Join(filepath.Dir(relLock), ".lock-bak-missing")
	missingBak := lockBackup{root: dbRoot, linkRel: savedMissingRel}
	missingErr := restoreLockLinkBackupInRoot(dbRoot, relLock, &missingBak, prevInfo2, "corrupt", nil)
	if missingErr == nil || !strings.Contains(missingErr.Error(), savedMissingRel) {
		t.Fatalf("restoreLockLinkBackupInRoot(missing backup) = %v, want error mentioning %s", missingErr, savedMissingRel)
	}
}
