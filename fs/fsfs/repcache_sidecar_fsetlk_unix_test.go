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

	repoDir := filepath.Join(t.TempDir(), "uuid-repcache-hardlink")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Open rep-cache.db via the repository VFS so an active repCacheHostDB owns the inode.
	fsys.cacheMu.Lock()
	err = fsys.openRepCache(ctx)
	fsys.cacheMu.Unlock()
	if err != nil {
		t.Fatalf("openRepCache: %v", err)
	}

	dbDir := filepath.Join(repoDir, "db")
	repCachePath := filepath.Join(dbDir, "rep-cache.db")
	uuidPath := filepath.Join(dbDir, "uuid")

	// Acquire a raw process-owned POSIX F_SETLK write lock on rep-cache.db via
	// the active VFS descriptor (without opening a disposable fd).
	canonDir, err := canonicalizeRepCacheDir(dbDir)
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	inst := activeRepCacheVFSForRepo(canonDir)
	if inst == nil {
		t.Fatal("expected active repCacheRootVFS instance")
	}
	inst.mu.Lock()
	hostDB := inst.dbs[filepath.Join(canonDir, "rep-cache.db")]
	inst.mu.Unlock()
	if hostDB == nil {
		t.Fatal("expected active repCacheHostDB entry")
	}
	if err = tryRawRevpropFSetlk(hostDB.f); err != nil {
		t.Fatalf("tryRawRevpropFSetlk(rep-cache.db): %v", err)
	}
	defer unlockRawRevpropFSetlk(hostDB.f)

	// 1. Pre-existing hard link db/uuid -> rep-cache.db is rejected by SetUUID
	// without opening or closing rep-cache.db.
	if err = os.Remove(uuidPath); err != nil {
		t.Fatalf("Remove(uuid): %v", err)
	}
	if err = os.Link(repCachePath, uuidPath); err != nil {
		t.Fatalf("Link(rep-cache.db -> uuid): %v", err)
	}
	if setErr := fsys.SetUUID(ctx, "22222222-3333-4444-5555-666666666666"); !errors.Is(setErr, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(uuid hard-linked to rep-cache.db) = %v, want ErrFSCorrupt", setErr)
	}

	// 2. Even if a raced descriptor opened rep-cache.db, closeRetainedDBHandle
	// transfers it to hostDB.extraPins while hostDB.refs > 0 instead of closing
	// it and dropping active SQLite F_SETLK locks.
	racedDup, err := os.OpenFile(repCachePath, os.O_RDONLY, 0) //nolint:gosec // simulated raced alias descriptor
	if err != nil {
		t.Fatalf("OpenFile(racedDup): %v", err)
	}
	if err = closeRetainedDBHandle(dbDir, racedDup); err != nil {
		t.Fatalf("closeRetainedDBHandle: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUUIDHardLinkToRepCachePreservesActiveSQLiteFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REPCACHE_HARDLINK_FSETLK="+repCachePath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child rep-cache.db F_SETLK probe failed (%v):\n%s", cErr, out)
	}

	// Closing the repository retires hostDB and closes extraPins cleanly.
	unlockRawRevpropFSetlk(hostDB.f)
	if err = fsys.Close(); err != nil {
		t.Fatalf("fsys.Close: %v", err)
	}
	if closeErr := racedDup.Close(); !errors.Is(closeErr, os.ErrClosed) {
		t.Fatalf("racedDup.Close() after fsys.Close() = %v, want os.ErrClosed", closeErr)
	}
}
