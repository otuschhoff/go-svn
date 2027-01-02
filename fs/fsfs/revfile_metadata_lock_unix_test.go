//go:build !windows && !js && !wasip1

package fsfs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func assertChildRepoLockStillHeld(ctx context.Context, t *testing.T, lockPath string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUnixRepoLocksPreservedAcrossReaderOpensAndCloses$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REPO_LOCK="+lockPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child lock probe failed (%v):\n%s", cErr, out)
	}
}

func TestUnixRepoLocksPreservedAcrossReaderOpensAndCloses(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REPO_LOCK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's go-svn lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryLockFile(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent go-svn lock on %s to remain busy, got %v", probePath, lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo-lock-preserved")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. Warm revFileCache on revs/0/0 AND open metadata handle on db/current,
	// then hard-link revs/0/0 -> db/write-lock and db/current -> db/txn-current-lock,
	// acquire go-svn locks via withDBLock, and close the reader handles WHILE
	// those go-svn locks are active: closeReaderPreservingProcessLocks defers
	// close(2) until unlockFile so cross-process advisory locks remain busy,
	// and drains deferred descriptors cleanly once unlockFile runs.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	dbDir := filepath.Join(repoDir, "db")
	curPath := filepath.Join(dbDir, "current")
	metaF, _, metaClose, _, err := openVerifiedMetadataPlatformOnce(dbDir, curPath, 0)
	if err != nil {
		t.Fatalf("openVerifiedMetadataPlatformOnce(current): %v", err)
	}
	_ = metaF

	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	wlPath := filepath.Join(dbDir, "write-lock")
	_ = os.Remove(wlPath)
	if err = os.Link(r0Path, wlPath); err != nil {
		t.Fatalf("Link(r0 -> write-lock): %v", err)
	}
	txnLockPath := filepath.Join(dbDir, "txn-current-lock")
	_ = os.Remove(txnLockPath)
	if err = os.Link(curPath, txnLockPath); err != nil {
		t.Fatalf("Link(current -> txn-current-lock): %v", err)
	}

	err = fsys.withDBLock(ctx, "write-lock", func() error {
		return fsys.withDBLock(ctx, "txn-current-lock", func() error {
			// New opens while aliased to active lock files fail closed with ErrFSCorrupt.
			if _, rErr := fsys.RevisionRoot(ctx, 0); !errors.Is(rErr, svn.ErrFSCorrupt) {
				t.Fatalf("RevisionRoot(0) while hard-linked to write-lock = %v, want ErrFSCorrupt", rErr)
			}
			if _, yErr := fsys.YoungestRevision(ctx); !errors.Is(yErr, svn.ErrFSCorrupt) {
				t.Fatalf("YoungestRevision while hard-linked to txn-current-lock = %v, want ErrFSCorrupt", yErr)
			}
			// Closing cached revision and open metadata handles while go-svn holds
			// locks on their inodes must NOT drop either OS lock.
			if cErr := fsys.Close(); cErr != nil {
				t.Fatalf("fsys.Close inside withDBLock: %v", cErr)
			}
			if cErr := metaClose(); cErr != nil {
				t.Fatalf("metaClose inside withDBLock: %v", cErr)
			}
			assertChildRepoLockStillHeld(ctx, t, wlPath)
			assertChildRepoLockStillHeld(ctx, t, txnLockPath)
			return nil
		})
	})
	if err != nil {
		t.Fatalf("withDBLock: %v", err)
	}

	// 2. Single-link go-svn transaction lock renamed onto db/current or revs/0/0
	// is rejected by isProcessLockedStatUnix without dropping the lock.
	repo2Dir := filepath.Join(tmpDir, "renamed-txn-lock")
	fs2, err := Create(ctx, repo2Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repo2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fs2) })
	db2 := filepath.Join(repo2Dir, "db")
	protoRel := filepath.Join("txn-protorevs", "9-9.rev-lock")
	protoAbs := filepath.Join(db2, protoRel)
	if err = os.WriteFile(protoAbs, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(9-9.rev-lock): %v", err)
	}
	cur2 := filepath.Join(db2, "current")
	err = fs2.withDBLock(ctx, protoRel, func() error {
		if rErr := os.Rename(protoAbs, cur2); rErr != nil {
			t.Fatalf("Rename(9-9.rev-lock -> current): %v", rErr)
		}
		if _, yErr := fs2.YoungestRevision(ctx); !errors.Is(yErr, svn.ErrFSCorrupt) {
			t.Fatalf("YoungestRevision(renamed active go-svn lock) = %v, want ErrFSCorrupt", yErr)
		}
		assertChildRepoLockStillHeld(ctx, t, cur2)
		return nil
	})
	if err != nil {
		t.Fatalf("withDBLock(protoRel): %v", err)
	}
}

func TestSearchOnlyShardAndRelocatedSymlinkShardUnix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0111 directory read permission checks")
	}
	t.Parallel()
	ctx := t.Context()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "search-only-shard")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	shardDir := filepath.Join(repoDir, "db", "revs", "0")
	if err = os.Chmod(shardDir, 0o111); err != nil {
		t.Fatalf("Chmod(revs/0 0111): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o700) })

	for range 2 {
		root, rErr := fsys.RevisionRoot(ctx, 0)
		if rErr != nil {
			t.Fatalf("RevisionRoot(0) under mode 0111 shard: %v", rErr)
		}
		entries, dErr := root.DirEntries(ctx, "/")
		if dErr != nil || len(entries) != 0 {
			t.Fatalf("DirEntries(/) under mode 0111 shard = (%v, %v), want empty", entries, dErr)
		}
	}
	_ = os.Chmod(shardDir, 0o700)

	// Relocating a warm cached shard outside db/ and replacing db/revs/0 with a
	// symlink must fail revFileCache revalidation with ErrFSCorrupt.
	relocShard := filepath.Join(tmpDir, "relocated-shard-0")
	if err = os.Rename(shardDir, relocShard); err != nil {
		t.Fatalf("Rename(revs/0 -> relocated): %v", err)
	}
	if err = os.Symlink(relocShard, shardDir); err != nil {
		t.Fatalf("Symlink(revs/0 -> relocated): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0) with symlinked shard = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(shardDir)
	_ = os.Rename(relocShard, shardDir)
}
