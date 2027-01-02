//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func tryRawRevMetaFSetlk(f *os.File) error {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	return unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func unlockRawRevMetaFSetlk(f *os.File) {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	_ = unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}

func TestRevfileAndMetadataAliasesPreserveRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REVMETA_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawRevMetaFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "revmeta-raw-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // raw F_SETLK lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevMetaFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(parent): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlFile)

	// 1. db/revs/0/0 symlink -> ../../write-lock rejected via O_NOFOLLOW without dropping F_SETLK.
	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	if err = os.Remove(r0Path); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if err = os.Symlink("../../write-lock", r0Path); err != nil {
		t.Fatalf("Symlink(r0 -> ../../write-lock): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(r0 -> ../../write-lock) = %v, want ErrFSCorrupt", err)
	}

	// 2. Symlinks and hard links from db/current, db/min-unpacked-rev, db/fsfs.conf,
	// db/uuid, and <repo>/format to write-lock are rejected before open(2) without dropping F_SETLK.
	curPath := filepath.Join(dbDir, "current")
	_ = os.Remove(curPath)
	if err = os.Symlink("write-lock", curPath); err != nil {
		t.Fatalf("Symlink(current -> write-lock): %v", err)
	}
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(current symlink -> write-lock) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(curPath)
	if err = os.Link(wlPath, curPath); err != nil {
		t.Fatalf("Link(write-lock -> current): %v", err)
	}
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(current hardlink -> write-lock) = %v, want ErrFSCorrupt", err)
	}

	minPath := filepath.Join(dbDir, "min-unpacked-rev")
	_ = os.Remove(minPath)
	if err = os.Symlink("write-lock", minPath); err != nil {
		t.Fatalf("Symlink(min-unpacked-rev -> write-lock): %v", err)
	}
	if _, err = readMinUnpackedRev(repoDir, fsys.Format()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("readMinUnpackedRev(symlink -> write-lock) = %v, want ErrFSCorrupt", err)
	}

	confPath := filepath.Join(dbDir, "fsfs.conf")
	_ = os.Remove(confPath)
	if err = os.Symlink("write-lock", confPath); err != nil {
		t.Fatalf("Symlink(fsfs.conf -> write-lock): %v", err)
	}
	if _, err = readConfig(confPath, 8); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("readConfig(symlink -> write-lock) = %v, want ErrFSCorrupt", err)
	}

	topFormat := filepath.Join(repoDir, "format")
	_ = os.Remove(topFormat)
	if err = os.Symlink(filepath.Join("db", "write-lock"), topFormat); err != nil {
		t.Fatalf("Symlink(format -> db/write-lock): %v", err)
	}
	if _, err = Open(ctx, repoDir); !errors.Is(err, svn.ErrBadVersionFileFormat) {
		t.Fatalf("Open(format -> db/write-lock) = %v, want ErrBadVersionFileFormat", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRevfileAndMetadataAliasesPreserveRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REVMETA_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}

func TestRevfileReadableUnderSearchOnlyShard(t *testing.T) {
	if !supportsSearchOnlyDirOpen {
		t.Skip("platform lacks O_SEARCH/O_PATH search-only directory descriptors")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "revfile-search-only-shard")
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
}

func assertChildRawFSetlkStillHeld(t *testing.T, wlPath string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRevfileAndMetadataAliasesPreserveRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REVMETA_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}

func TestSearchOnlyShardHardLinkAliasPreservesRawPOSIXFSetlk(t *testing.T) {
	if !supportsSearchOnlyDirOpen {
		t.Skip("platform lacks O_SEARCH/O_PATH search-only directory descriptors")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "revfile-0111-hardlink-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	lockF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = lockF.Close() }()
	if err = tryRawRevMetaFSetlk(lockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk: %v", err)
	}
	defer unlockRawRevMetaFSetlk(lockF)

	rev0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(rev0Path, 0o600)
	if err = os.Remove(rev0Path); err != nil {
		t.Fatalf("Remove(revs/0/0): %v", err)
	}
	if err = os.Link(wlPath, rev0Path); err != nil {
		t.Fatalf("Link(write-lock -> revs/0/0): %v", err)
	}
	shardDir := filepath.Join(dbDir, "revs", "0")
	if err = os.Chmod(shardDir, 0o111); err != nil {
		t.Fatalf("Chmod(revs/0 0111): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o700) })

	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0) under mode 0111 shard hard-linked to write-lock = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestSearchOnlyDBMetadataHardLinkAliasPreservesRawPOSIXFSetlk(t *testing.T) {
	if !supportsSearchOnlyDirOpen {
		t.Skip("platform lacks O_SEARCH/O_PATH search-only directory descriptors")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "metadata-0111-hardlink-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	lockF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = lockF.Close() }()
	if err = tryRawRevMetaFSetlk(lockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk: %v", err)
	}
	defer unlockRawRevMetaFSetlk(lockF)

	curPath := filepath.Join(dbDir, "current")
	if err = os.Remove(curPath); err != nil {
		t.Fatalf("Remove(current): %v", err)
	}
	if err = os.Link(wlPath, curPath); err != nil {
		t.Fatalf("Link(write-lock -> current): %v", err)
	}
	if err = os.Chmod(dbDir, 0o111); err != nil {
		t.Fatalf("Chmod(db 0111): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbDir, 0o700) })

	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision under mode 0111 db hard-linked to write-lock = %v, want ErrFSCorrupt", err)
	}
	_ = os.Chmod(dbDir, 0o700)
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestUnsearchableDBMetadataAliasCheckPropagatesPermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0000 directory permissions")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "metadata-0000-db-perm")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	if err = os.Chmod(dbDir, 0o000); err != nil {
		t.Fatalf("Chmod(db 0000): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbDir, 0o700) })

	_, err = Open(ctx, repoDir)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Open(repo) with mode 0000 db = %v, want os.ErrPermission", err)
	}
}

func TestRepoNamedDBFormatAliasPreservesRawPOSIXFSetlk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Repository directory itself is named "db" (e.g. /srv/db): top-level
	// <repo>/format must still inspect <repo>/db/write-lock rather than <repo>.
	repoDir := filepath.Join(t.TempDir(), "db")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	wlPath := filepath.Join(repoDir, "db", "write-lock")
	lockF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = lockF.Close() }()
	if err = tryRawRevMetaFSetlk(lockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk: %v", err)
	}
	defer unlockRawRevMetaFSetlk(lockF)

	topFormat := filepath.Join(repoDir, "format")
	if err = os.Remove(topFormat); err != nil {
		t.Fatalf("Remove(format): %v", err)
	}
	if err = os.Link(wlPath, topFormat); err != nil {
		t.Fatalf("Link(write-lock -> format): %v", err)
	}
	if _, err = Open(ctx, repoDir); !errors.Is(err, svn.ErrBadVersionFileFormat) {
		t.Fatalf("Open(repo named db with format -> db/write-lock) = %v, want ErrBadVersionFileFormat", err)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestAliasQuarantineExhaustionFailsBeforeOpenAndPreservesLock(t *testing.T) {
	// Not parallel: temporarily fills racedAliasQuarantine.parked.
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "quarantine-full-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	lockF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = lockF.Close() }()
	if err = tryRawRevMetaFSetlk(lockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk: %v", err)
	}
	defer unlockRawRevMetaFSetlk(lockF)

	var wlStat unix.Stat_t
	if err = unix.Stat(wlPath, &wlStat); err != nil {
		t.Fatalf("Stat(write-lock): %v", err)
	}
	parentFD, err := openDirSearchUnix(dbDir)
	if err != nil {
		t.Fatalf("openDirSearchUnix: %v", err)
	}

	racedAliasQuarantine.mu.Lock()
	origParked := racedAliasQuarantine.parked
	racedAliasQuarantine.parked = make([]int, maxParkedRacedAliasFDs)
	racedAliasQuarantine.mu.Unlock()
	defer func() {
		racedAliasQuarantine.mu.Lock()
		racedAliasQuarantine.parked = origParked
		if racedAliasQuarantine.cond != nil {
			racedAliasQuarantine.cond.Broadcast()
		}
		racedAliasQuarantine.mu.Unlock()
	}()

	var emptyReserved reservedInodeSet
	_, _, openErr := openPinnedLeafDirectUnix(parentFD, "write-lock", wlPath, &wlStat, &emptyReserved, false)
	if !errors.Is(openErr, errAliasQuarantineFull) {
		t.Fatalf("openPinnedLeafDirectUnix(quarantine full) = %v, want errAliasQuarantineFull", openErr)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}
