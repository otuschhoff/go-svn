package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLookupRepCacheWrappedCancelPreservation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// classifyRepCacheLookupErr preserves wrapped context.Canceled and
	// context.DeadlineExceeded even when the transaction's own ctx is still live
	// and FailStop is false.
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.Canceled)); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped Canceled) = %v, want context.Canceled", got)
	}
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.DeadlineExceeded)); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped DeadlineExceeded) = %v, want context.DeadlineExceeded", got)
	}
}

func TestSetUUIDPostRenameRollbackPreservesUUIDAndInstanceID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "uuid-rollback")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	origUUIDBytes := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))

	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	dstInfo, targetPerm, hasExplicit, err := resolveUUIDTargetPerm(dbRoot)
	if err != nil {
		t.Fatalf("resolveUUIDTargetPerm: %v", err)
	}
	tmp, tmpRel, err := openDBRootTempFile(dbRoot, ".uuid-tmp-", txnTempFileMode)
	if err != nil {
		t.Fatalf("openDBRootTempFile: %v", err)
	}
	newData := []byte("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee\n" + fsys.InstanceID() + "\n")
	tmpInfo, err := stageUUIDTemp(tmp, newData, targetPerm, hasExplicit)
	if err != nil {
		t.Fatalf("stageUUIDTemp: %v", err)
	}

	pubErr := publishPinnedUUIDInRoot(ctx, dbRoot, tmpRel, tmp, tmpInfo, dstInfo, func() {
		_ = dbRoot.Remove("uuid")
		_ = dbRoot.WriteFile("uuid", []byte("corrupt-substituted-uuid\n"), 0o600)
	})
	if !errors.Is(pubErr, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedUUIDInRoot(post-rename substitution) = %v, want ErrFSCorrupt", pubErr)
	}
	restored := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))
	if !bytes.Equal(restored, origUUIDBytes) {
		t.Fatalf("restored db/uuid = %q, want %q", restored, origUUIDBytes)
	}
}

func TestRevpropsNoFollowPreservesPOSIXWriteLock(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REVPROP_WRITELOCK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's F_SETLK write-lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryLockFile(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent F_SETLK write-lock to remain busy, got %v", lockErr)
		}
		return
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("POSIX F_SETLK test")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "revprop-nofollow")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	r0PropPath := fsys.unpackedRevpropPath(0)
	_ = os.Chmod(r0PropPath, 0o600)
	_ = os.Remove(r0PropPath)
	if err = os.Symlink("../../write-lock", r0PropPath); err != nil {
		t.Fatalf("Symlink(r0 revprop -> ../../write-lock): %v", err)
	}

	journalSym := filepath.Join(repoDir, "db", "rep-cache.db-journal")
	if err = os.Symlink("write-lock", journalSym); err != nil {
		t.Fatalf("Symlink(rep-cache.db-journal -> write-lock): %v", err)
	}

	wlPath := filepath.Join(repoDir, "db", "write-lock")
	err = fsys.withDBLock(ctx, "write-lock", func() error {
		// Reading r0 revprop or rep-cache sidecar symlink while holding write-lock
		// must fail with ErrFSCorrupt via O_NOFOLLOW without opening/closing
		// write-lock and dropping F_SETLK.
		if _, rpErr := fsys.readLooseRevpropBytes(ctx, filepath.Join("revprops", "0", "0"), 0); !errors.Is(rpErr, svn.ErrFSCorrupt) {
			t.Fatalf("readLooseRevpropBytes(symlink -> ../../write-lock) = %v, want ErrFSCorrupt", rpErr)
		}
		dbRoot, rErr := fsys.openDBRoot()
		if rErr != nil {
			t.Fatalf("openDBRoot: %v", rErr)
		}
		if _, oErr := openNoFollowInRoot(dbRoot, "rep-cache.db-journal", os.O_RDWR); !errors.Is(oErr, svn.ErrFSCorrupt) {
			_ = dbRoot.Close()
			t.Fatalf("openNoFollowInRoot(rep-cache.db-journal -> write-lock) = %v, want ErrFSCorrupt", oErr)
		}
		_ = dbRoot.Close()

		exe, exErr := os.Executable()
		if exErr != nil {
			t.Fatalf("Executable: %v", exErr)
		}
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRevpropsNoFollowPreservesPOSIXWriteLock$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_REVPROP_WRITELOCK="+wlPath)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("child F_SETLK probe failed (%v):\n%s", cErr, out)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withDBLock: %v", err)
	}
}
