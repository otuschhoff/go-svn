//go:build !windows && !js && !wasip1

package fsfs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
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
	metaF, _, metaClose, _, err := openVerifiedMetadataPlatformOnce(ctx.Err, dbDir, curPath, 0)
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

	// 3. Warm Cache.repos, move db/uuid to a transaction lock path, acquire a
	// go-svn lock there, and rename back to db/uuid while held: OpenWithCache
	// must reject the active lock inode rather than serving the cached stamp.
	cache := NewCache(DefaultCacheConfig())
	repo3Dir := filepath.Join(tmpDir, "cached-stamp-rename-back")
	fs3, err := Create(ctx, repo3Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repo3): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fs3) })
	warmFS, err := OpenWithCache(ctx, repo3Dir, cache)
	if err != nil {
		t.Fatalf("OpenWithCache(warm): %v", err)
	}
	_ = warmFS.Close()

	db3 := filepath.Join(repo3Dir, "db")
	uuidPath := filepath.Join(db3, "uuid")
	uuidTxnRel := filepath.Join("txn-protorevs", "10-10.rev-lock")
	uuidTxnAbs := filepath.Join(db3, uuidTxnRel)
	if err = os.Rename(uuidPath, uuidTxnAbs); err != nil {
		t.Fatalf("Rename(uuid -> 10-10.rev-lock): %v", err)
	}
	err = fs3.withDBLock(ctx, uuidTxnRel, func() error {
		if rErr := os.Rename(uuidTxnAbs, uuidPath); rErr != nil {
			t.Fatalf("Rename(10-10.rev-lock -> uuid): %v", rErr)
		}
		if _, oErr := OpenWithCache(ctx, repo3Dir, cache); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("OpenWithCache(active lock renamed back onto uuid) = %v, want ErrFSCorrupt", oErr)
		}
		assertChildRepoLockStillHeld(ctx, t, uuidPath)
		return nil
	})
	if err != nil {
		t.Fatalf("withDBLock(uuidTxnRel): %v", err)
	}

	// 4. Multi-link metadata open propagates context cancellation directly.
	extraLink := filepath.Join(db3, "uuid-extra")
	if err = os.Link(uuidPath, extraLink); err != nil {
		t.Fatalf("Link(uuid -> uuid-extra): %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, cErr := openMetadataDescriptorInDB(canceledCtx.Done(), canceledCtx.Err, db3, uuidPath); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("openMetadataDescriptorInDB(canceled) = %v, want context.Canceled", cErr)
	}
	_ = os.Remove(extraLink)
}

func verifyWarmRevisionUnderSearchOnlyShard(ctx context.Context, t *testing.T, fsys *FS, shardDir string) {
	t.Helper()
	if !supportsSearchOnlyDirOpen || os.Geteuid() == 0 {
		if _, err := fsys.RevisionRoot(ctx, 0); err != nil {
			t.Fatalf("RevisionRoot(0) warm: %v", err)
		}
		return
	}
	if err := os.Chmod(shardDir, 0o111); err != nil {
		t.Fatalf("Chmod(revs/0 0111): %v", err)
	}
	defer func() { _ = os.Chmod(shardDir, 0o700) }()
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
}

func TestSearchOnlyShardAndRelocatedSymlinkShardUnix(t *testing.T) {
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
	verifyWarmRevisionUnderSearchOnlyShard(ctx, t, fsys, shardDir)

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

func TestExternalMetadataSymlinkSkipsUnreadableTxnDirsWhenSingleLink(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	ctx := t.Context()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "symlink-meta-ro-txn")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Point db/current at a single-link regular file outside db/ while making
	// db/txn-protorevs and db/transactions unreadable (simulating a read-only
	// repository reader whose ACL excludes private transaction directories).
	sharedCurrent := filepath.Join(tmpDir, "shared-current")
	if err = os.WriteFile(sharedCurrent, []byte("0\n"), 0o444); err != nil {
		t.Fatalf("WriteFile(sharedCurrent): %v", err)
	}
	currentPath := filepath.Join(repoDir, "db", "current")
	if err = os.Remove(currentPath); err != nil {
		t.Fatalf("Remove(current): %v", err)
	}
	if err = os.Symlink(sharedCurrent, currentPath); err != nil {
		t.Fatalf("Symlink(current -> sharedCurrent): %v", err)
	}
	for _, dirName := range []string{"txn-protorevs", "transactions"} {
		dirPath := filepath.Join(repoDir, "db", dirName)
		if err = os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dirName, err)
		}
		if err = os.Chmod(dirPath, 0o000); err != nil {
			t.Fatalf("Chmod(%s, 0000): %v", dirName, err)
		}
		t.Cleanup(func() { _ = os.Chmod(dirPath, 0o700) })
	}

	rev, err := fsys.YoungestRevision(ctx)
	if err != nil || rev != 0 {
		t.Fatalf("YoungestRevision(single-link external symlink with unreadable txn dirs) = (%d, %v), want (0, nil)", rev, err)
	}
}

func TestSymlinkedTxnDirsRejectMetadataSymlinkToLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	cases := []struct {
		name     string
		txnDir   string
		lockRel  string
		linkPath string
	}{
		{
			name:     "symlinked_txn_protorevs",
			txnDir:   "txn-protorevs",
			lockRel:  "1-1.rev-lock",
			linkPath: filepath.Join("txn-protorevs", "1-1.rev-lock"),
		},
		{
			name:     "symlinked_transactions",
			txnDir:   "transactions",
			lockRel:  filepath.Join("1-1.txn", "rev-lock"),
			linkPath: filepath.Join("transactions", "1-1.txn", "rev-lock"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			repoDir := filepath.Join(tmpDir, "repo")
			fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			t.Cleanup(func() { testutil.Close(t, fsys) })

			extDir := filepath.Join(tmpDir, "ext-"+tc.txnDir)
			lockFile := filepath.Join(extDir, tc.lockRel)
			if err = os.MkdirAll(filepath.Dir(lockFile), 0o700); err != nil {
				t.Fatalf("MkdirAll(lockFile): %v", err)
			}
			if err = os.WriteFile(lockFile, []byte("0\n"), 0o600); err != nil {
				t.Fatalf("WriteFile(lockFile): %v", err)
			}

			dbTxnDir := filepath.Join(repoDir, "db", tc.txnDir)
			_ = os.RemoveAll(dbTxnDir)
			if err = os.Symlink(extDir, dbTxnDir); err != nil {
				t.Fatalf("Symlink(%s): %v", tc.txnDir, err)
			}
			currentPath := filepath.Join(repoDir, "db", "current")
			if err = os.Remove(currentPath); err != nil {
				t.Fatalf("Remove(current): %v", err)
			}
			if err = os.Symlink(tc.linkPath, currentPath); err != nil {
				t.Fatalf("Symlink(current -> %s): %v", tc.linkPath, err)
			}

			if _, yErr := fsys.YoungestRevision(ctx); !errors.Is(yErr, svn.ErrFSCorrupt) {
				t.Fatalf("YoungestRevision(%s) = %v, want ErrFSCorrupt", tc.name, yErr)
			}
		})
	}

	t.Run("nested_symlinked_txn_subdir", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		repoDir := filepath.Join(tmpDir, "repo-nested")
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		t.Cleanup(func() { testutil.Close(t, fsys) })

		extTxn := filepath.Join(tmpDir, "external-1-1.txn")
		if err = os.MkdirAll(extTxn, 0o700); err != nil {
			t.Fatalf("MkdirAll(extTxn): %v", err)
		}
		if err = os.WriteFile(filepath.Join(extTxn, "rev-lock"), []byte("0\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(rev-lock): %v", err)
		}
		if err = os.Symlink(extTxn, filepath.Join(repoDir, "db", "transactions", "1-1.txn")); err != nil {
			t.Fatalf("Symlink(1-1.txn): %v", err)
		}
		curPath := filepath.Join(repoDir, "db", "current")
		_ = os.Remove(curPath)
		if err = os.Symlink(filepath.Join("transactions", "1-1.txn", "rev-lock"), curPath); err != nil {
			t.Fatalf("Symlink(current -> transactions/1-1.txn/rev-lock): %v", err)
		}
		if _, yErr := fsys.YoungestRevision(ctx); !errors.Is(yErr, svn.ErrFSCorrupt) {
			t.Fatalf("YoungestRevision(nested symlinked .txn) = %v, want ErrFSCorrupt", yErr)
		}
	})
}

func TestExternalMetadataSymlinkMovedToTxnLockBetweenOpenAndVerify(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "moved-to-lock")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	sharedCurrent := filepath.Join(tmpDir, "shared-current")
	if err = os.WriteFile(sharedCurrent, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(sharedCurrent): %v", err)
	}
	resolvedShared, err := filepath.EvalSymlinks(sharedCurrent)
	if err != nil {
		t.Fatalf("EvalSymlinks(sharedCurrent): %v", err)
	}
	currentPath := filepath.Join(repoDir, "db", "current")
	if err = os.Remove(currentPath); err != nil {
		t.Fatalf("Remove(current): %v", err)
	}
	if err = os.Symlink(sharedCurrent, currentPath); err != nil {
		t.Fatalf("Symlink(current -> sharedCurrent): %v", err)
	}
	protoDir := filepath.Join(repoDir, "db", "txn-protorevs")
	if err = os.MkdirAll(protoDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(protoDir): %v", err)
	}
	movedLock := filepath.Join(protoDir, "9-9.rev-lock")

	var moved atomic.Bool
	hookFn := func(resolvedPath string) {
		if resolvedPath != resolvedShared || !moved.CompareAndSwap(false, true) {
			return
		}
		if rErr := os.Rename(sharedCurrent, movedLock); rErr != nil {
			t.Errorf("Rename(sharedCurrent -> movedLock): %v", rErr)
			return
		}
		_ = os.Remove(currentPath)
		if sErr := os.Symlink(filepath.Join("txn-protorevs", "9-9.rev-lock"), currentPath); sErr != nil {
			t.Errorf("Symlink(current -> movedLock): %v", sErr)
		}
	}
	metadataAfterOpenHook.Store(&hookFn)
	t.Cleanup(func() { metadataAfterOpenHook.Store(nil) })

	if _, yErr := fsys.YoungestRevision(ctx); !errors.Is(yErr, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(moved to txn lock mid-open) = %v, want ErrFSCorrupt", yErr)
	}
	if !moved.Load() {
		t.Fatal("expected metadataAfterOpenHook to fire")
	}
}
