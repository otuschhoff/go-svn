//go:build !gosvn_no_modernc && !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenExistingRepCacheEntryNoFollowPreservesRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REPCACHE_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawRevpropFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repcache-sidecar-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// Capture a regular sidecar's FileInfo, then replace the pathname with an
	// in-root symlink to write-lock before calling openExistingRepCacheEntry.
	if err = dbRoot.WriteFile("rep-cache.db-journal", []byte("regular-sidecar"), 0o600); err != nil {
		t.Fatalf("WriteFile(sidecar): %v", err)
	}
	savedSidecarInfo, err := dbRoot.Lstat("rep-cache.db-journal")
	if err != nil {
		t.Fatalf("Lstat(sidecar): %v", err)
	}
	if err = dbRoot.Remove("rep-cache.db-journal"); err != nil {
		t.Fatalf("Remove(sidecar): %v", err)
	}
	if err = os.Symlink("write-lock", filepath.Join(dbDir, "rep-cache.db-journal")); err != nil {
		t.Fatalf("Symlink(sidecar -> write-lock): %v", err)
	}

	wlPath := filepath.Join(dbDir, "write-lock")
	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // test lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevpropFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevpropFSetlk(parent): %v", err)
	}
	defer unlockRawRevpropFSetlk(wlFile)

	if _, oErr := openExistingRepCacheEntry(dbRoot, "rep-cache.db-journal", savedSidecarInfo, os.O_RDWR, 0o600); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("openExistingRepCacheEntry(swapped symlink -> write-lock) = %v, want ErrFSCorrupt", oErr)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOpenExistingRepCacheEntryNoFollowPreservesRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REPCACHE_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}

func TestOpenExistingRepCacheEntrySearchOnlyDB(t *testing.T) {
	if !supportsSearchOnlyDirOpen {
		t.Skip("platform lacks O_SEARCH/O_PATH search-only directory descriptors")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repcache-search-only-db")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	regularSidecar := filepath.Join(dbDir, "rep-cache.db-shm")
	if err = os.WriteFile(regularSidecar, []byte("shm"), 0o600); err != nil {
		t.Fatalf("WriteFile(shm): %v", err)
	}
	shmInfo, err := os.Lstat(regularSidecar)
	if err != nil {
		t.Fatalf("Lstat(shm): %v", err)
	}
	if err = os.Chmod(dbDir, 0o111); err != nil {
		t.Fatalf("Chmod(db 0111): %v", err)
	}
	defer func() { _ = os.Chmod(dbDir, 0o700) }()

	shmFile, err := openExistingRepCacheEntry(dbRoot, "rep-cache.db-shm", shmInfo, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("openExistingRepCacheEntry under mode 0111 db: %v", err)
	}
	_ = shmFile.Close()
}

func TestUUIDHardLinkToRepCachePreservesActiveSQLiteFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REPCACHE_HARDLINK_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's SQLite F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawRevpropFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent rep-cache.db F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	base := t.TempDir()
	repoADir := filepath.Join(base, "repo-a")
	repoBDir := filepath.Join(base, "repo-b")
	fsysA, err := Create(ctx, repoADir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repoA): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsysA) })

	fsysB, err := Create(ctx, repoBDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repoB): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsysB) })

	for _, fsInst := range []*FS{fsysA, fsysB} {
		fsInst.cacheMu.Lock()
		oErr := fsInst.openRepCache(ctx)
		fsInst.cacheMu.Unlock()
		if oErr != nil {
			t.Fatalf("openRepCache: %v", oErr)
		}
	}

	repCacheAPath := filepath.Join(repoADir, "db", "rep-cache.db")
	repCacheBPath := filepath.Join(repoBDir, "db", "rep-cache.db")
	uuidAPath := filepath.Join(repoADir, "db", "uuid")

	// Hold raw process-owned POSIX F_SETLK write locks on BOTH repo A's and
	// repo B's active rep-cache.db VFS descriptors.
	for _, tc := range []struct {
		dir  string
		path string
	}{
		{filepath.Join(repoADir, "db"), repCacheAPath},
		{filepath.Join(repoBDir, "db"), repCacheBPath},
	} {
		canonDir, cErr := canonicalizeRepCacheDir(tc.dir)
		if cErr != nil {
			t.Fatalf("canonicalizeRepCacheDir(%s): %v", tc.dir, cErr)
		}
		inst := activeRepCacheVFSForRepo(canonDir)
		if inst == nil {
			t.Fatalf("expected active repCacheRootVFS for %s", tc.dir)
		}
		inst.mu.Lock()
		hostDB := inst.dbs[filepath.Join(canonDir, "rep-cache.db")]
		inst.mu.Unlock()
		if hostDB == nil {
			t.Fatalf("expected active repCacheHostDB for %s", tc.dir)
		}
		if err = tryRawRevpropFSetlk(hostDB.f); err != nil {
			t.Fatalf("tryRawRevpropFSetlk(%s): %v", tc.path, err)
		}
		t.Cleanup(func() { unlockRawRevpropFSetlk(hostDB.f) })
	}

	// 1. Same-repository hard link repoA/db/uuid -> repoA/db/rep-cache.db is
	// rejected with ErrFSCorrupt without opening or closing rep-cache.db.
	if err = os.Remove(uuidAPath); err != nil {
		t.Fatalf("Remove(uuidA): %v", err)
	}
	if err = os.Link(repCacheAPath, uuidAPath); err != nil {
		t.Fatalf("Link(repCacheA -> uuidA): %v", err)
	}
	if setErr := fsysA.SetUUID(ctx, "22222222-3333-4444-5555-666666666666"); !errors.Is(setErr, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(uuidA -> repCacheA) = %v, want ErrFSCorrupt", setErr)
	}

	// 2. Cross-repository hard link repoA/db/uuid -> repoB/db/rep-cache.db:
	// SetUUID backs up and replaces uuidA via linkat/renameat/unlinkat without
	// opening or closing repoB's rep-cache.db inode, so repoB's active SQLite
	// POSIX F_SETLK lock remains held throughout!
	if err = os.Remove(uuidAPath); err != nil {
		t.Fatalf("Remove(uuidA for repoB): %v", err)
	}
	if err = os.Link(repCacheBPath, uuidAPath); err != nil {
		t.Fatalf("Link(repCacheB -> uuidA): %v", err)
	}
	if setErr := fsysA.SetUUID(ctx, "33333333-4444-5555-6666-777777777777"); setErr != nil {
		t.Fatalf("SetUUID(uuidA hard-linked to repoB rep-cache.db): %v", setErr)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	for _, p := range []string{repCacheAPath, repCacheBPath} {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUUIDHardLinkToRepCachePreservesActiveSQLiteFSetlk$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_REPCACHE_HARDLINK_FSETLK="+p)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("child rep-cache.db F_SETLK probe for %s failed (%v):\n%s", p, cErr, out)
		}
	}
}
