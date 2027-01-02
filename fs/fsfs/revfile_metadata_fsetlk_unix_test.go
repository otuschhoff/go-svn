//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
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
	if os.Getenv("GOSVN_PROBE_REVMETA_RAW_FSETLK_FD3") == "1" {
		if lockErr := unix.FcntlFlock(3, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock on inherited fd 3 to remain busy, got %v", lockErr)
		}
		return
	}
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

func assertChildInheritedFD3FSetlkStillHeld(t *testing.T, f *os.File) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRevfileAndMetadataAliasesPreserveRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REVMETA_RAW_FSETLK_FD3=1")
	cmd.ExtraFiles = []*os.File{f}
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child inherited-fd3 F_SETLK probe failed (%v):\n%s", cErr, out)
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

func drainTestQuarantineTail(origParkedLen, origParkedFilesLen int) {
	_ = reclaimUnlockedQuarantineFDs()
	_ = reclaimUnlockedQuarantineFiles()
	racedAliasQuarantine.reclaimMu.Lock()
	defer racedAliasQuarantine.reclaimMu.Unlock()
	racedAliasQuarantine.mu.Lock()
	var extraFDs []parkedFDEntry
	if origParkedLen < len(racedAliasQuarantine.parked) {
		extraFDs = append([]parkedFDEntry(nil), racedAliasQuarantine.parked[origParkedLen:]...)
		racedAliasQuarantine.parked = racedAliasQuarantine.parked[:origParkedLen]
	}
	var extraFiles []parkedFileEntry
	if origParkedFilesLen < len(racedAliasQuarantine.parkedFiles) {
		extraFiles = append([]parkedFileEntry(nil), racedAliasQuarantine.parkedFiles[origParkedFilesLen:]...)
		racedAliasQuarantine.parkedFiles = racedAliasQuarantine.parkedFiles[:origParkedFilesLen]
	}
	for _, e := range extraFDs {
		delete(racedAliasQuarantine.quarantinedFDs, e.fd)
	}
	for _, e := range extraFiles {
		if e.file != nil {
			delete(racedAliasQuarantine.quarantinedFDs, int(e.file.Fd()))
		}
	}
	racedAliasQuarantine.mu.Unlock()
	for _, e := range extraFDs {
		_ = unix.Close(e.fd)
	}
	for _, e := range extraFiles {
		if e.file != nil {
			_ = e.file.Close()
		}
	}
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
	racedAliasQuarantine.parked = make([]parkedFDEntry, maxParkedRacedAliasFDs)
	racedAliasQuarantine.mu.Unlock()
	defer func() {
		racedAliasQuarantine.mu.Lock()
		racedAliasQuarantine.parked = origParked
		racedAliasQuarantine.mu.Unlock()
	}()

	var emptyReserved reservedInodeSet
	_, _, openErr := openPinnedLeafDirectUnix(parentFD, "write-lock", wlPath, &wlStat, &emptyReserved, false, nil, nil)
	if !errors.Is(openErr, errAliasQuarantineFull) {
		t.Fatalf("openPinnedLeafDirectUnix(quarantine full) = %v, want errAliasQuarantineFull", openErr)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestStalePreStatPinningAndQuarantinePreservesFSetlk(t *testing.T) {
	// Exercises post-preSt replacement handling across both openPinnedLeafReadOnly
	// (Linux O_PATH pinning) and openPinnedLeafDirectUnix (slot-reserved quarantine).
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})
	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "stale-prest-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	wlFile, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevMetaFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlFile)

	extLockPath := filepath.Join(tmpDir, "external-locked")
	if err = os.WriteFile(extLockPath, []byte("locked\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(external-locked): %v", err)
	}
	extFile, err := os.OpenFile(extLockPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(external-locked): %v", err)
	}
	defer func() { _ = extFile.Close() }()
	if err = tryRawRevMetaFSetlk(extFile); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(external-locked): %v", err)
	}
	defer unlockRawRevMetaFSetlk(extFile)

	dbFD, _, reserved, err := openPinnedDBFixedReserved(dbDir)
	if err != nil {
		t.Fatalf("openPinnedDBFixedReserved: %v", err)
	}
	_ = unix.Close(dbFD)

	seedPath := filepath.Join(tmpDir, "seed-regular")
	if err = os.WriteFile(seedPath, []byte("seed\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(seed): %v", err)
	}
	var stalePreSt unix.Stat_t
	if err = unix.Stat(seedPath, &stalePreSt); err != nil {
		t.Fatalf("Stat(seed): %v", err)
	}

	type leafOpener struct {
		name string
		fn   func(int, string, string, *unix.Stat_t, *reservedInodeSet, bool, func(*unix.Stat_t) error, *bool) (*os.File, os.FileInfo, error)
	}
	openers := []leafOpener{
		{name: "pinnedReadOnly", fn: openPinnedLeafReadOnly},
		{name: "directQuarantine", fn: openPinnedLeafDirectUnix},
	}

	slotPath := filepath.Join(dbDir, "raced-leaf")
	for _, op := range openers {
		// 1. Swapped to reserved write-lock (both retryOnReplace modes reject).
		_ = os.Remove(slotPath)
		if err = os.Link(wlPath, slotPath); err != nil {
			t.Fatalf("Link(write-lock): %v", err)
		}
		for _, allowSingle := range []bool{false, true} {
			pFD, oErr := openDirSearchUnix(dbDir)
			if oErr != nil {
				t.Fatalf("openDirSearchUnix: %v", oErr)
			}
			_, _, rErr := op.fn(pFD, "raced-leaf", slotPath, &stalePreSt, &reserved, allowSingle, nil, nil)
			if !errors.Is(rErr, errNotRegularMetadataFile) {
				t.Fatalf("%s(reserved swap, allowSingle=%v) = %v, want errNotRegularMetadataFile", op.name, allowSingle, rErr)
			}
			assertChildRawFSetlkStillHeld(t, wlPath)
		}

		// 2. Swapped to multi-link non-reserved locked file (Nlink == 2 -> both modes reject).
		_ = os.Remove(slotPath)
		if err = os.Link(extLockPath, slotPath); err != nil {
			t.Fatalf("Link(extLockPath): %v", err)
		}
		for _, allowSingle := range []bool{false, true} {
			pFD, oErr := openDirSearchUnix(dbDir)
			if oErr != nil {
				t.Fatalf("openDirSearchUnix: %v", oErr)
			}
			_, _, rErr := op.fn(pFD, "raced-leaf", slotPath, &stalePreSt, &reserved, allowSingle, nil, nil)
			if !errors.Is(rErr, errNotRegularMetadataFile) {
				t.Fatalf("%s(multi-link swap, allowSingle=%v) = %v, want errNotRegularMetadataFile", op.name, allowSingle, rErr)
			}
			assertChildRawFSetlkStillHeld(t, extLockPath)
		}

		// 3. Swapped to single-link non-reserved regular file (Nlink == 1, no open FD):
		// rejected for revisions (retryOnReplace=false), retried for metadata (retryOnReplace=true).
		_ = os.Remove(slotPath)
		if err = os.WriteFile(slotPath, []byte("fresh\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(fresh): %v", err)
		}
		pFDFalse, oErr := openDirSearchUnix(dbDir)
		if oErr != nil {
			t.Fatalf("openDirSearchUnix: %v", oErr)
		}
		if _, _, rErr := op.fn(pFDFalse, "raced-leaf", slotPath, &stalePreSt, &reserved, false, nil, nil); !errors.Is(rErr, errNotRegularMetadataFile) {
			t.Fatalf("%s(single-link swap, retryOnReplace=false) = %v, want errNotRegularMetadataFile", op.name, rErr)
		}

		pFDTrue, oErr := openDirSearchUnix(dbDir)
		if oErr != nil {
			t.Fatalf("openDirSearchUnix: %v", oErr)
		}
		if _, _, rErr := op.fn(pFDTrue, "raced-leaf", slotPath, &stalePreSt, &reserved, true, nil, nil); !errors.Is(rErr, errMetadataReplacedRetry) {
			t.Fatalf("%s(single-link swap, retryOnReplace=true) = %v, want errMetadataReplacedRetry", op.name, rErr)
		}
	}
}

func TestTxnLockAliasesPreserveRawPOSIXFSetlk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "txn-lock-alias-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	protoLock := filepath.Join(dbDir, "txn-protorevs", "0-1.rev-lock")
	legacyTxnDir := filepath.Join(dbDir, "transactions", "0-2.txn")
	if err = os.MkdirAll(legacyTxnDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(legacyTxnDir): %v", err)
	}
	legacyLock := filepath.Join(legacyTxnDir, "rev-lock")

	for _, lkPath := range []string{protoLock, legacyLock} {
		f, oErr := os.OpenFile(lkPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
		if oErr != nil {
			t.Fatalf("OpenFile(%s): %v", lkPath, oErr)
		}
		defer func(f *os.File) { _ = f.Close() }(f)
		if lErr := tryRawRevMetaFSetlk(f); lErr != nil {
			t.Fatalf("tryRawRevMetaFSetlk(%s): %v", lkPath, lErr)
		}
		defer unlockRawRevMetaFSetlk(f)
	}

	curPath := filepath.Join(dbDir, "current")
	curOrig := testutil.ReadFile(t, curPath)
	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	r0Orig := testutil.ReadFile(t, r0Path)
	_ = os.Chmod(r0Path, 0o600)

	for _, lkPath := range []string{protoLock, legacyLock} {
		// Metadata symlink and hard link to transaction lock must fail before open.
		_ = os.Remove(curPath)
		if err = os.Symlink(lkPath, curPath); err != nil {
			t.Fatalf("Symlink(current -> %s): %v", lkPath, err)
		}
		if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("YoungestRevision(symlink -> %s) = %v, want ErrFSCorrupt", lkPath, err)
		}
		assertChildRawFSetlkStillHeld(t, lkPath)

		_ = os.Remove(curPath)
		if err = os.Link(lkPath, curPath); err != nil {
			t.Fatalf("Link(%s -> current): %v", lkPath, err)
		}
		if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("YoungestRevision(hardlink -> %s) = %v, want ErrFSCorrupt", lkPath, err)
		}
		assertChildRawFSetlkStillHeld(t, lkPath)

		// Revision hard link to transaction lock must also fail before open.
		_ = os.Remove(r0Path)
		if err = os.Link(lkPath, r0Path); err != nil {
			t.Fatalf("Link(%s -> revs/0/0): %v", lkPath, err)
		}
		if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("RevisionRoot(hardlink -> %s) = %v, want ErrFSCorrupt", lkPath, err)
		}
		assertChildRawFSetlkStillHeld(t, lkPath)
		_ = os.Remove(r0Path)
		if err = os.WriteFile(r0Path, r0Orig, 0o600); err != nil {
			t.Fatalf("restore r0: %v", err)
		}
	}
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, curOrig, 0o600); err != nil {
		t.Fatalf("restore current: %v", err)
	}
}

func TestRevFileCacheRevalidationRetiresSwitchedDBLockAliasWithoutClosing(t *testing.T) {
	// Not parallel: cleans up parkedFiles entry after child lock verification.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "switched-db-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, fsys)

	dbA := filepath.Join(tmpDir, "db-A")
	dbLink := filepath.Join(repoDir, "db")
	if err = os.Rename(dbLink, dbA); err != nil {
		t.Fatalf("Rename(db -> db-A): %v", err)
	}
	if err = os.Symlink(dbA, dbLink); err != nil {
		t.Fatalf("Symlink(db -> db-A): %v", err)
	}

	fsys, err = Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(db -> db-A): %v", err)
	}

	// Warm revFileCache with db-A/revs/0/0.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}

	// Build db-B whose revs/0/0 AND write-lock are hard links to db-A/revs/0/0's
	// exact inode (preserving Dev, Ino, Size, and ModTime), and acquire raw F_SETLK.
	dbB := filepath.Join(tmpDir, "db-B")
	if err = os.MkdirAll(filepath.Join(dbB, "revs", "0"), 0o700); err != nil {
		t.Fatalf("MkdirAll(db-B/revs/0): %v", err)
	}
	srcR0 := filepath.Join(dbA, "revs", "0", "0")
	srcStat, err := os.Stat(srcR0)
	if err != nil {
		t.Fatalf("Stat(srcR0): %v", err)
	}
	_ = os.Chmod(srcR0, 0o600)
	if err = os.Chtimes(srcR0, srcStat.ModTime(), srcStat.ModTime()); err != nil {
		t.Fatalf("Chtimes(srcR0): %v", err)
	}
	bR0 := filepath.Join(dbB, "revs", "0", "0")
	bWL := filepath.Join(dbB, "write-lock")
	if err = os.Link(srcR0, bR0); err != nil {
		t.Fatalf("Link(srcR0 -> db-B/revs/0/0): %v", err)
	}
	if err = os.Link(srcR0, bWL); err != nil {
		t.Fatalf("Link(srcR0 -> db-B/write-lock): %v", err)
	}

	wlFile, err := os.OpenFile(bWL, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(db-B/write-lock): %v", err)
	}
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevMetaFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(db-B/write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlFile)

	// Atomically switch <repo>/db from db-A to db-B.
	dbTmpLink := filepath.Join(repoDir, "db.next")
	if err = os.Symlink(dbB, dbTmpLink); err != nil {
		t.Fatalf("Symlink(db.next -> db-B): %v", err)
	}
	if err = os.Rename(dbTmpLink, dbLink); err != nil {
		t.Fatalf("Rename(db.next -> db): %v", err)
	}

	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0) after db switch to locked alias = %v, want ErrFSCorrupt", err)
	}
	if err = fsys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	runtime.GC()
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, bWL)
}

func TestPrivateTxnDirsReadOnlyAndRepoStampHardLinkSafety(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0000 directory permissions")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "private-txn-dirs")
	sharedCache := NewCache(DefaultCacheConfig())
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, fsys)

	dbDir := filepath.Join(repoDir, "db")
	protoDir := filepath.Join(dbDir, "txn-protorevs")
	txnsDir := filepath.Join(dbDir, "transactions")
	protoLock := filepath.Join(protoDir, "0-1.rev-lock")
	protoF, err := os.OpenFile(protoLock, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(protoLock): %v", err)
	}
	defer func() { _ = protoF.Close() }()
	if err = tryRawRevMetaFSetlk(protoF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(protoLock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(protoF)

	// Make both transaction directories completely inaccessible (mode 0000).
	for _, d := range []string{protoDir, txnsDir} {
		if cErr := os.Chmod(d, 0o000); cErr != nil {
			t.Fatalf("Chmod(%s, 0000): %v", d, cErr)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(protoDir, 0o700)
		_ = os.Chmod(txnsDir, 0o700)
	})

	// Ordinary Open (including shared Cache stamp checks), YoungestRevision,
	// committed RevisionRoot reads (cold + revFileCache hit), and Close succeed.
	roFS, err := OpenWithOptions(ctx, repoDir, OpenOptions{Cache: sharedCache})
	if err != nil {
		t.Fatalf("OpenWithOptions(private txn dirs): %v", err)
	}
	if _, oErr := OpenWithOptions(ctx, repoDir, OpenOptions{Cache: sharedCache}); oErr != nil {
		t.Fatalf("OpenWithOptions(warm shared cache, private txn dirs): %v", oErr)
	}
	if rev, yErr := roFS.YoungestRevision(ctx); yErr != nil || rev != 0 {
		t.Fatalf("YoungestRevision = (%d, %v), want (0, nil)", rev, yErr)
	}
	for range 2 {
		if _, rErr := roFS.RevisionRoot(ctx, 0); rErr != nil {
			t.Fatalf("RevisionRoot(0) with private txn dirs: %v", rErr)
		}
	}
	if err = roFS.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Alias-capable candidate (symlink at db/current) fails closed when
	// transaction directories cannot be enumerated, preserving F_SETLK.
	curPath := filepath.Join(dbDir, "current")
	curOrig := testutil.ReadFile(t, curPath)
	_ = os.Remove(curPath)
	if err = os.Symlink(protoLock, curPath); err != nil {
		t.Fatalf("Symlink(current -> protoLock): %v", err)
	}
	if _, err = OpenWithOptions(ctx, repoDir, OpenOptions{Cache: sharedCache}); err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	roFS2, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, roFS2) })
	if _, err = roFS2.YoungestRevision(ctx); err == nil {
		t.Fatal("YoungestRevision(symlink current with mode 0000 txn-protorevs) succeeded, want error")
	}
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, curOrig, 0o600); err != nil {
		t.Fatalf("restore current: %v", err)
	}
	_ = os.Chmod(protoDir, 0o700)
	_ = os.Chmod(txnsDir, 0o700)
	assertChildRawFSetlkStillHeld(t, protoLock)

	// Replacing txn-protorevs with a hard link to write-lock while validating
	// an alias-capable stamp must also preserve F_SETLK on write-lock.
	wlPath := filepath.Join(dbDir, "write-lock")
	wlF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	_ = os.RemoveAll(protoDir)
	if err = os.Link(wlPath, protoDir); err != nil {
		t.Fatalf("Link(write-lock -> txn-protorevs): %v", err)
	}
	extUUID := filepath.Join(repoDir, "ext-uuid")
	if err = os.WriteFile(extUUID, testutil.ReadFile(t, filepath.Join(dbDir, "uuid")), 0o600); err != nil {
		t.Fatalf("WriteFile(ext-uuid): %v", err)
	}
	_ = os.Remove(filepath.Join(dbDir, "uuid"))
	if err = os.Symlink(filepath.Join("..", "ext-uuid"), filepath.Join(dbDir, "uuid")); err != nil {
		t.Fatalf("Symlink(db/uuid -> ../ext-uuid): %v", err)
	}
	f3, err := OpenWithOptions(ctx, repoDir, OpenOptions{Cache: sharedCache})
	if err == nil {
		testutil.Close(t, f3)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestReservedOverflowRetentionBudgetAndFailedScanRetirement(t *testing.T) {
	// Not parallel: exercises racedAliasQuarantine retention slots and parkedFiles.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	origOpenSlots := racedAliasQuarantine.openRevSlots
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "overflow-and-retire")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	dbDir := filepath.Join(repoDir, "db")
	// 1. Populate 24 distinct .rev-lock files (> 16 inline capacity) to exercise
	// O(1) hashed overflow deduplication and membership checks.
	var lastLock string
	var lastLockFile *os.File
	for i := range 24 {
		lk := filepath.Join(dbDir, "txn-protorevs", fmt.Sprintf("0-%d.rev-lock", i+1))
		f, oErr := os.OpenFile(lk, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
		if oErr != nil {
			t.Fatalf("OpenFile(%s): %v", lk, oErr)
		}
		if i == 23 {
			lastLock = lk
			lastLockFile = f
			if lErr := tryRawRevMetaFSetlk(f); lErr != nil {
				_ = f.Close()
				t.Fatalf("tryRawRevMetaFSetlk(lastLock): %v", lErr)
			}
		} else {
			_ = f.Close()
		}
	}
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
		racedAliasQuarantine.mu.Lock()
		racedAliasQuarantine.openRevSlots = origOpenSlots
		racedAliasQuarantine.mu.Unlock()
	})
	defer func() { _ = lastLockFile.Close() }()
	defer unlockRawRevMetaFSetlk(lastLockFile)

	curPath := filepath.Join(dbDir, "current")
	curOrig := testutil.ReadFile(t, curPath)
	_ = os.Remove(curPath)
	if err = os.Link(lastLock, curPath); err != nil {
		t.Fatalf("Link(lastLock -> current): %v", err)
	}
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(24th overflow txn lock) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, lastLock)
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, curOrig, 0o600); err != nil {
		t.Fatalf("restore current: %v", err)
	}

	// 2. Exhausting openRevSlots fails openRevisionPlatformOnce BEFORE opening
	// on both Linux (O_PATH) and non-Linux Unix.
	racedAliasQuarantine.mu.Lock()
	savedSlots := racedAliasQuarantine.openRevSlots
	racedAliasQuarantine.openRevSlots = maxParkedAliasedFiles
	racedAliasQuarantine.mu.Unlock()
	_, _, _, _, _, exErr := openRevisionPlatformOnce(dbDir, filepath.Join("revs", "0", "0"), 0)
	racedAliasQuarantine.mu.Lock()
	racedAliasQuarantine.openRevSlots = savedSlots
	racedAliasQuarantine.mu.Unlock()
	if !errors.Is(exErr, errAliasQuarantineFull) {
		t.Fatalf("openRevisionPlatformOnce(retention full) = %v, want errAliasQuarantineFull", exErr)
	}

	// 3. Failed reserved-inode scan during retirement (e.g. cached revfile now has
	// Nlink == 2 aliasing write-lock while txn-protorevs is mode 0000) retains
	// the handle instead of closing it, preserving F_SETLK.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	wlPath := filepath.Join(dbDir, "write-lock")
	_ = os.Remove(wlPath)
	if err = os.Link(r0Path, wlPath); err != nil {
		t.Fatalf("Link(r0 -> write-lock): %v", err)
	}
	wlF, err := os.OpenFile(wlPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	protoDir := filepath.Join(dbDir, "txn-protorevs")
	if os.Geteuid() != 0 {
		if err = os.Chmod(protoDir, 0o000); err != nil {
			t.Fatalf("Chmod(txn-protorevs, 0000): %v", err)
		}
		defer func() { _ = os.Chmod(protoDir, 0o700) }()
	}
	if err = fsys.Close(); err != nil {
		t.Fatalf("Close(with aliased revfile + unreadable txn-protorevs): %v", err)
	}
	runtime.GC()
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestSlotReleaseSameInodeLinkGrowthAndSwitchedDBOldLockPreservation(t *testing.T) {
	// Not parallel: inspects process-wide racedAliasQuarantine.openRevSlots and parkedFiles.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "slot-and-link-growth")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	readOpenSlots := func() int {
		racedAliasQuarantine.mu.Lock()
		defer racedAliasQuarantine.mu.Unlock()
		return racedAliasQuarantine.openRevSlots
	}

	// 1. Verify (verifyPack) releases its retention slot on completion.
	slotsBeforeVerify := readOpenSlots()
	if err = fsys.Verify(ctx, 0, 0); err != nil {
		t.Fatalf("Verify(0, 0): %v", err)
	}
	if got := readOpenSlots(); got != slotsBeforeVerify {
		t.Fatalf("openRevSlots after Verify = %d, want %d", got, slotsBeforeVerify)
	}

	// 2. openRevisionUncachedAt readIndex failure releases its retention slot.
	r0Path := filepath.Join(repoDir, "db", "revs", "0", "0")
	r0Orig := testutil.ReadFile(t, r0Path)
	_ = os.Chmod(r0Path, 0o600)
	if err = os.WriteFile(r0Path, []byte("corrupt-revision-no-footer\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt r0): %v", err)
	}
	slotsBeforeBadOpen := readOpenSlots()
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(corrupt r0) = %v, want ErrFSCorrupt", err)
	}
	if got := readOpenSlots(); got != slotsBeforeBadOpen {
		t.Fatalf("openRevSlots after readIndex failure = %d, want %d", got, slotsBeforeBadOpen)
	}
	if err = os.WriteFile(r0Path, r0Orig, 0o600); err != nil {
		t.Fatalf("restore r0: %v", err)
	}
	testutil.Close(t, fsys)

	// 3. Same-inode link-count growth between preSt (Nlink == 1) and pinning
	// (e.g. write-lock hard-linked to current after preSt) is rejected without
	// releasing the new write-lock's F_SETLK.
	dbDir := filepath.Join(repoDir, "db")
	curPath := filepath.Join(dbDir, "current")
	var preStSingle unix.Stat_t
	if err = unix.Stat(curPath, &preStSingle); err != nil {
		t.Fatalf("Stat(current): %v", err)
	}
	wlPath := filepath.Join(dbDir, "write-lock")
	_ = os.Remove(wlPath)
	if err = os.Link(curPath, wlPath); err != nil {
		t.Fatalf("Link(current -> write-lock): %v", err)
	}
	wlF, err := os.OpenFile(wlPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	var emptyReserved reservedInodeSet
	for _, allowSingle := range []bool{false, true} {
		pFD1, oErr := openDirSearchUnix(dbDir)
		if oErr != nil {
			t.Fatalf("openDirSearchUnix: %v", oErr)
		}
		if _, _, rErr := openPinnedLeafReadOnly(pFD1, "current", curPath, &preStSingle, &emptyReserved, allowSingle, nil, nil); !errors.Is(rErr, errNotRegularMetadataFile) {
			t.Fatalf("openPinnedLeafReadOnly(Nlink growth, allowSingle=%v) = %v, want errNotRegularMetadataFile", allowSingle, rErr)
		}
		assertChildRawFSetlkStillHeld(t, wlPath)

		pFD2, oErr := openDirSearchUnix(dbDir)
		if oErr != nil {
			t.Fatalf("openDirSearchUnix: %v", oErr)
		}
		if _, _, rErr := openPinnedLeafDirectUnix(pFD2, "current", curPath, &preStSingle, &emptyReserved, allowSingle, nil, nil); !errors.Is(rErr, errNotRegularMetadataFile) {
			t.Fatalf("openPinnedLeafDirectUnix(Nlink growth, allowSingle=%v) = %v, want errNotRegularMetadataFile", allowSingle, rErr)
		}
		assertChildRawFSetlkStillHeld(t, wlPath)
	}

	// 4. Cached revision in db-A hard-linked to db-A/write-lock BEFORE <repo>/db
	// switches to an unrelated valid db-B retains the db-A handle on eviction/Close
	// without releasing db-A/write-lock's F_SETLK.
	switchRepo := filepath.Join(tmpDir, "switch-old-lock-repo")
	sFS, err := Create(ctx, switchRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(switchRepo): %v", err)
	}
	testutil.Close(t, sFS)
	otherRepo := filepath.Join(tmpDir, "other-valid-repo")
	oFS, err := Create(ctx, otherRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(otherRepo): %v", err)
	}
	testutil.Close(t, oFS)

	dbA := filepath.Join(tmpDir, "old-db-A")
	dbB := filepath.Join(otherRepo, "db")
	dbLink := filepath.Join(switchRepo, "db")
	if err = os.Rename(dbLink, dbA); err != nil {
		t.Fatalf("Rename(db -> dbA): %v", err)
	}
	if err = os.Symlink(dbA, dbLink); err != nil {
		t.Fatalf("Symlink(db -> dbA): %v", err)
	}
	sFS, err = Open(ctx, switchRepo)
	if err != nil {
		t.Fatalf("Open(switchRepo): %v", err)
	}
	if _, err = sFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm dbA: %v", err)
	}

	aR0 := filepath.Join(dbA, "revs", "0", "0")
	aWL := filepath.Join(dbA, "write-lock")
	_ = os.Chmod(aR0, 0o600)
	_ = os.Remove(aWL)
	if err = os.Link(aR0, aWL); err != nil {
		t.Fatalf("Link(aR0 -> aWL): %v", err)
	}
	aWLF, err := os.OpenFile(aWL, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(aWL): %v", err)
	}
	defer func() { _ = aWLF.Close() }()
	if err = tryRawRevMetaFSetlk(aWLF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(aWL): %v", err)
	}
	defer unlockRawRevMetaFSetlk(aWLF)

	nextLink := filepath.Join(switchRepo, "db.next")
	if err = os.Symlink(dbB, nextLink); err != nil {
		t.Fatalf("Symlink(db.next -> dbB): %v", err)
	}
	if err = os.Rename(nextLink, dbLink); err != nil {
		t.Fatalf("Rename(db.next -> db): %v", err)
	}
	if _, err = sFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) on valid dbB after switch: %v", err)
	}
	if err = sFS.Close(); err != nil {
		t.Fatalf("Close(sFS): %v", err)
	}
	runtime.GC()
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, aWL)
}

func TestValidationFailureMetadataMidReadAndLookupLinkGrowthPreserveFSetlk(t *testing.T) {
	// Not parallel: installs metadataBeforeCloseHook and cleans up parkedFiles.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "val-meta-lookup-race")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")

	// 1. provablyUnaliasedSingleLinkRev rejects Nlink growth between the initial
	// Fstat snapshot (liveSt.Nlink == 1) and lookupRelKeyStatNoFollow (st.Nlink == 2).
	var dbStat unix.Stat_t
	if err = unix.Stat(dbDir, &dbStat); err != nil {
		t.Fatalf("Stat(db): %v", err)
	}
	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	var preGrowthLiveSt unix.Stat_t
	if err = unix.Stat(r0Path, &preGrowthLiveSt); err != nil || preGrowthLiveSt.Nlink != 1 {
		t.Fatalf("Stat(r0 before link) = (Nlink=%d, err=%v), want Nlink=1", preGrowthLiveSt.Nlink, err)
	}
	protoLock := filepath.Join(dbDir, "txn-protorevs", "9-9.rev-lock")
	if err = os.Link(r0Path, protoLock); err != nil {
		t.Fatalf("Link(r0 -> protoLock): %v", err)
	}
	protoF, err := os.OpenFile(protoLock, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(protoLock): %v", err)
	}
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})
	defer func() { _ = protoF.Close() }()
	if err = tryRawRevMetaFSetlk(protoF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(protoLock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(protoF)

	if provablyUnaliasedSingleLinkRevRevalidate(dbDir, filepath.Join("revs", "0", "0"), statU64(dbStat.Dev), statU64(dbStat.Ino), &preGrowthLiveSt) ||
		provablyUnaliasedSingleLinkRevClose(dbDir, filepath.Join("revs", "0", "0"), statU64(dbStat.Dev), statU64(dbStat.Ino), &preGrowthLiveSt) {
		t.Fatal("provablyUnaliasedSingleLinkRev* returned true despite disk Nlink growing to 2")
	}

	// 2. Post-open hard link + lock BEFORE validateOpenedRevisionHandle fails
	// (e.g. out-of-bounds manifest start offset) retires via retireRevFileHandlePlatform
	// instead of closing raw reader and dropping F_SETLK.
	unlockRawRevMetaFSetlk(protoF)
	_ = protoF.Close()
	_ = os.Remove(protoLock)
	reader, rDBDev, rDBIno, rHasSlot, rErr := fsys.openRevisionHandleInDB(ctx, filepath.Join("revs", "0", "0"))
	if rErr != nil {
		t.Fatalf("openRevisionHandleInDB: %v", rErr)
	}
	wlPath := filepath.Join(dbDir, "write-lock")
	_ = os.Remove(wlPath)
	if err = os.Link(r0Path, wlPath); err != nil {
		t.Fatalf("Link(r0 -> write-lock): %v", err)
	}
	wlF, err := os.OpenFile(wlPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	if _, _, vErr := validateOpenedRevisionHandle(reader, 0, filepath.Join("revs", "0", "0"), 1000, 1<<30, 1<<30+10); !errors.Is(vErr, svn.ErrFSCorrupt) {
		t.Fatalf("validateOpenedRevisionHandle(bad offset) = %v, want ErrFSCorrupt", vErr)
	}
	if err = retireRevFileHandlePlatform(dbDir, filepath.Join("revs", "0", "0"), rDBDev, rDBIno, reader, false, rHasSlot); err != nil {
		t.Fatalf("retireRevFileHandlePlatform: %v", err)
	}
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, wlPath)

	// 3. Metadata inode hard-linked to txn-current-lock and locked AFTER pin
	// validation (both mid-read and oversized exit) retains the handle on close
	// without dropping F_SETLK.
	curPath := filepath.Join(dbDir, "current")
	txnLockPath := filepath.Join(dbDir, "txn-current-lock")
	var midReadFile *os.File
	metadataBeforeCloseHook = func(_ string, _ *os.File) {
		_ = os.Remove(txnLockPath)
		if lErr := os.Link(curPath, txnLockPath); lErr != nil {
			t.Errorf("Link(current -> txn-current-lock): %v", lErr)
			return
		}
		var oErr error
		midReadFile, oErr = os.OpenFile(txnLockPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
		if oErr != nil {
			t.Errorf("OpenFile(txn-current-lock): %v", oErr)
			return
		}
		if kErr := tryRawRevMetaFSetlk(midReadFile); kErr != nil {
			t.Errorf("tryRawRevMetaFSetlk(txn-current-lock): %v", kErr)
		}
	}
	defer func() {
		metadataBeforeCloseHook = nil
		if midReadFile != nil {
			unlockRawRevMetaFSetlk(midReadFile)
			_ = midReadFile.Close()
		}
	}()

	rev, err := fsys.YoungestRevision(ctx)
	metadataBeforeCloseHook = nil
	if err != nil || rev != 0 {
		t.Fatalf("YoungestRevision(mid-read link+lock) = (%d, %v), want (0, nil)", rev, err)
	}
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, txnLockPath)

	// Also verify oversized metadata exit path (limit=1 on "0\n") when hard-linked
	// to pack-lock after openMetadataDescriptorInDB returns.
	bigMeta := filepath.Join(dbDir, "oversized-meta")
	if err = os.WriteFile(bigMeta, []byte("0123456789\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(oversized-meta): %v", err)
	}
	metaF, metaInfo, metaClose, err := openMetadataDescriptorInDB(ctx.Done(), ctx.Err, dbDir, bigMeta)
	if err != nil || metaF == nil || metaInfo.Size() <= 1 {
		t.Fatalf("openMetadataDescriptorInDB(oversized-meta) = (%v, %v, %v)", metaF, metaInfo, err)
	}
	packLockPath := filepath.Join(dbDir, "pack-lock")
	_ = os.Remove(packLockPath)
	if err = os.Link(bigMeta, packLockPath); err != nil {
		t.Fatalf("Link(oversized-meta -> pack-lock): %v", err)
	}
	packF, err := os.OpenFile(packLockPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(pack-lock): %v", err)
	}
	defer func() { _ = packF.Close() }()
	if err = tryRawRevMetaFSetlk(packF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(pack-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(packF)

	if err = metaClose(); err != nil {
		t.Fatalf("metaClose(oversized aliased): %v", err)
	}
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, packLockPath)
}

func TestConstantNlinkSwapTxnRenameSymlinkLocksAndCacheRace(t *testing.T) {
	// Not parallel: exercises racedAliasQuarantine parked FDs.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "const-nlink-and-rename")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	var dbStat unix.Stat_t
	if err = unix.Stat(dbDir, &dbStat); err != nil {
		t.Fatalf("Stat(db): %v", err)
	}

	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})

	// 1. Same-inode swap keeping Nlink == 2 unchanged (remove second link, hard-link
	// write-lock, lock before post-pin check) is rejected via post-pin re-scan.
	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	spareLink := filepath.Join(tmpDir, "r0-second-link")
	if err = os.Link(r0Path, spareLink); err != nil {
		t.Fatalf("Link(r0 -> spareLink): %v", err)
	}
	var preStTwo unix.Stat_t
	if err = unix.Stat(r0Path, &preStTwo); err != nil || preStTwo.Nlink != 2 {
		t.Fatalf("Stat(r0 two-link) = (Nlink=%d, err=%v), want 2", preStTwo.Nlink, err)
	}
	// Swap second link from spareLink to write-lock (Nlink stays 2, Dev/Ino unchanged!).
	_ = os.Remove(spareLink)
	wlPath := filepath.Join(dbDir, "write-lock")
	_ = os.Remove(wlPath)
	if err = os.Link(r0Path, wlPath); err != nil {
		t.Fatalf("Link(r0 -> write-lock): %v", err)
	}
	wlF, err := os.OpenFile(wlPath, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	var staleEmpty reservedInodeSet
	verifyRev := func(postSt *unix.Stat_t) error {
		return verifyPinnedRevisionInDB(dbDir, dbDir, filepath.Join("revs", "0", "0"), &dbStat, &preStTwo, postSt)
	}
	shardFD1, err := openDirSearchUnix(filepath.Join(dbDir, "revs", "0"))
	if err != nil {
		t.Fatalf("openDirSearchUnix(shard): %v", err)
	}
	if _, _, oErr := openPinnedLeafReadOnly(shardFD1, "0", r0Path, &preStTwo, &staleEmpty, false, verifyRev, nil); !errors.Is(oErr, errNotRegularMetadataFile) {
		t.Fatalf("openPinnedLeafReadOnly(constant Nlink==2 swap) = %v, want errNotRegularMetadataFile", oErr)
	}
	shardFD2, err := openDirSearchUnix(filepath.Join(dbDir, "revs", "0"))
	if err != nil {
		t.Fatalf("openDirSearchUnix(shard): %v", err)
	}
	if _, _, oErr := openPinnedLeafDirectUnix(shardFD2, "0", r0Path, &preStTwo, &staleEmpty, false, verifyRev, nil); !errors.Is(oErr, errNotRegularMetadataFile) {
		t.Fatalf("openPinnedLeafDirectUnix(constant Nlink==2 swap) = %v, want errNotRegularMetadataFile", oErr)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)

	// 2. Concurrent rename moving a locked single-link txn-protorevs/*.rev-lock
	// onto db/current after preSt (preSt.Nlink == 1 -> postSt.Nlink == 1) is
	// rejected as errNotRegularMetadataFile and recorded in process-wide rejectedInodes.
	curPath := filepath.Join(dbDir, "current")
	var preStCur unix.Stat_t
	if err = unix.Stat(curPath, &preStCur); err != nil {
		t.Fatalf("Stat(current): %v", err)
	}
	txnLock := filepath.Join(dbDir, "txn-protorevs", "7-7.rev-lock")
	txnF, err := os.OpenFile(txnLock, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(7-7.rev-lock): %v", err)
	}
	defer func() { _ = txnF.Close() }()
	if err = tryRawRevMetaFSetlk(txnF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(7-7.rev-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(txnF)

	if err = os.Rename(txnLock, curPath); err != nil {
		t.Fatalf("Rename(7-7.rev-lock -> current): %v", err)
	}
	pinCtx := metadataDBPinContext{dbDir: dbDir, dbRealDir: dbDir, hasDB: true, dbStat: dbStat}
	verifyMeta := func(postSt *unix.Stat_t) error {
		return pinCtx.verifyAfterPin(curPath, false, &preStCur, postSt)
	}
	pFD1, err := openDirSearchUnix(dbDir)
	if err != nil {
		t.Fatalf("openDirSearchUnix: %v", err)
	}
	if _, _, mErr := openPinnedLeafReadOnly(pFD1, "current", curPath, &preStCur, &staleEmpty, true, verifyMeta, nil); !errors.Is(mErr, errNotRegularMetadataFile) {
		t.Fatalf("openPinnedLeafReadOnly(renamed locked txn lock) = %v, want errNotRegularMetadataFile", mErr)
	}
	pFD2, err := openDirSearchUnix(dbDir)
	if err != nil {
		t.Fatalf("openDirSearchUnix: %v", err)
	}
	if _, _, mErr := openPinnedLeafDirectUnix(pFD2, "current", curPath, &preStCur, &staleEmpty, true, verifyMeta, nil); !errors.Is(mErr, errNotRegularMetadataFile) {
		t.Fatalf("openPinnedLeafDirectUnix(renamed locked txn lock) = %v, want errNotRegularMetadataFile", mErr)
	}
	assertChildRawFSetlkStillHeld(t, curPath)

	// 3. Symlinked db/locks directory fails closed during reserved-inode scan.
	realLocks := filepath.Join(tmpDir, "real-locks")
	if err = os.MkdirAll(realLocks, 0o700); err != nil {
		t.Fatalf("MkdirAll(real-locks): %v", err)
	}
	locksDir := filepath.Join(dbDir, "locks")
	_ = os.RemoveAll(locksDir)
	if err = os.Symlink(realLocks, locksDir); err != nil {
		t.Fatalf("Symlink(db/locks -> real-locks): %v", err)
	}
	if _, err = fsys.YoungestRevision(ctx); err == nil {
		t.Fatal("YoungestRevision with symlinked db/locks succeeded, want fail-closed error")
	}

	// 4. revFileCache.get preserves a newer entry e2 if candidate e1 was replaced
	// concurrently while c.mu was unlocked.
	cleanRepo := filepath.Join(tmpDir, "cache-race-repo")
	cFS, err := Create(ctx, cleanRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(cleanRepo): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, cFS) })
	cleanDB := filepath.Join(cleanRepo, "db")
	cleanR0 := filepath.Join(cleanDB, "revs", "0", "0")
	f2, err := os.Open(cleanR0) //nolint:gosec // test file
	if err != nil {
		t.Fatalf("Open(cleanR0): %v", err)
	}
	info2, err := f2.Stat()
	if err != nil {
		_ = f2.Close()
		t.Fatalf("Stat(f2): %v", err)
	}
	var cleanDBStat unix.Stat_t
	if err = unix.Stat(cleanDB, &cleanDBStat); err != nil {
		_ = f2.Close()
		t.Fatalf("Stat(cleanDB): %v", err)
	}
	var cache revFileCache
	e2 := cache.put(&cachedRevFile{
		dbDir: cleanDB,
		dbDev: statU64(cleanDBStat.Dev),
		dbIno: statU64(cleanDBStat.Ino),
		key:   filepath.Join("revs", "0", "0"),
		file:  f2,
		info:  info2,
		size:  info2.Size(),
	})
	_ = cache.release(e2)
	got := cache.get(cleanDB, filepath.Join("revs", "0", "0"))
	if got != e2 {
		t.Fatalf("cache.get = %v, want %v", got, e2)
	}
	_ = cache.release(got)
	cache.closeAll()
}

func TestRenameOpenRevToTxnLockBeforeRetireAndIdleCacheSlotReclamation(t *testing.T) {
	// Not parallel: exercises global racedAliasQuarantine slots and parkedFiles.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	origOpenSlots := racedAliasQuarantine.openRevSlots
	racedAliasQuarantine.mu.Unlock()

	tmpDir := t.TempDir()

	// 1. Renaming an already-open cached revision into txn-protorevs/<id>.rev-lock
	// (Nlink stays 1!) and locking it BEFORE FS.Close() retains the handle on
	// retirement without releasing F_SETLK.
	renameRepo := filepath.Join(tmpDir, "rename-rev-to-txnlock")
	rFS, err := Create(ctx, renameRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(renameRepo): %v", err)
	}
	if _, err = rFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	r0Path := filepath.Join(renameRepo, "db", "revs", "0", "0")
	_ = os.Chmod(r0Path, 0o600)
	movedTxnLock := filepath.Join(renameRepo, "db", "txn-protorevs", "8-8.rev-lock")
	if err = os.Rename(r0Path, movedTxnLock); err != nil {
		t.Fatalf("Rename(r0 -> 8-8.rev-lock): %v", err)
	}
	movedF, err := os.OpenFile(movedTxnLock, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(8-8.rev-lock): %v", err)
	}
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
		racedAliasQuarantine.mu.Lock()
		racedAliasQuarantine.openRevSlots = origOpenSlots
		racedAliasQuarantine.mu.Unlock()
	})
	defer func() { _ = movedF.Close() }()
	if err = tryRawRevMetaFSetlk(movedF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(8-8.rev-lock): %v", err)
	}
	defer unlockRawRevMetaFSetlk(movedF)

	if err = rFS.Close(); err != nil {
		t.Fatalf("Close(rFS): %v", err)
	}
	runtime.GC()
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, movedTxnLock)

	// 2. Idle cached revision handles in revFileCache are automatically reclaimed
	// when the global retention budget fills, allowing subsequent YoungestRevision
	// and Open calls to succeed without errAliasQuarantineFull.
	reclaimRepo := filepath.Join(tmpDir, "reclaim-idle-cache")
	idleFS, err := Create(ctx, reclaimRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(reclaimRepo): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, idleFS) })

	// Warm 1 idle cached revision handle (refs == 0, hasSlot == true).
	if _, err = idleFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm idleFS: %v", err)
	}

	// Artificially fill the remaining budget up to maxParkedAliasedFiles so only
	// reclaiming idleFS's cached handle frees a slot.
	racedAliasQuarantine.mu.Lock()
	added := maxParkedAliasedFiles - len(racedAliasQuarantine.parkedFiles) - racedAliasQuarantine.openRevSlots
	if added > 0 {
		racedAliasQuarantine.openRevSlots += added
	}
	racedAliasQuarantine.mu.Unlock()
	defer func() {
		if added > 0 {
			racedAliasQuarantine.mu.Lock()
			racedAliasQuarantine.openRevSlots -= added
			racedAliasQuarantine.mu.Unlock()
		}
	}()

	rev, err := idleFS.YoungestRevision(ctx)
	if err != nil || rev != 0 {
		t.Fatalf("YoungestRevision(after reclaiming idle revFileCache slot) = (%d, %v), want (0, nil)", rev, err)
	}
	reopened, err := Open(ctx, reclaimRepo)
	if err != nil {
		t.Fatalf("Open(after reclaiming idle revFileCache slot): %v", err)
	}
	testutil.Close(t, reopened)
}

func TestOrdinaryCurrentReplacementNoQuarantineLeakAndLockedRenameFullRetryLifecycle(t *testing.T) {
	// Not parallel: installs metadataAfterPreStatHook and inspects racedAliasQuarantine.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()
	t.Cleanup(func() {
		metadataAfterPreStatHook = nil
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "replace-and-rename-lifecycle")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	curPath := filepath.Join(dbDir, "current")

	// 1. 200 consecutive races (> maxParkedRacedAliasFDs == 128) with ordinary
	// atomic current updates (closed tmp renamed onto db/current right after preSt)
	// succeed via retry without permanently consuming any quarantine slots.
	for iter := range 200 {
		swappedOnce := false
		metadataAfterPreStatHook = func(cleanName string) {
			if swappedOnce || cleanName != curPath {
				return
			}
			swappedOnce = true
			tmpCur := filepath.Join(dbDir, fmt.Sprintf("current.tmp.%d", iter))
			if wErr := os.WriteFile(tmpCur, []byte("0\n"), 0o600); wErr != nil {
				t.Errorf("WriteFile(tmpCur): %v", wErr)
				return
			}
			if rErr := os.Rename(tmpCur, curPath); rErr != nil {
				t.Errorf("Rename(tmpCur -> current): %v", rErr)
			}
		}
		rev, yErr := fsys.YoungestRevision(ctx)
		metadataAfterPreStatHook = nil
		if yErr != nil || rev != 0 {
			t.Fatalf("iter %d YoungestRevision(atomic current race) = (%d, %v), want (0, nil)", iter, rev, yErr)
		}
	}
	_ = reclaimUnlockedQuarantineFDs()
	racedAliasQuarantine.mu.Lock()
	gotParkedAfterOrdinary := len(racedAliasQuarantine.parked)
	racedAliasQuarantine.mu.Unlock()
	if gotParkedAfterOrdinary > origParkedLen+1 {
		t.Fatalf("parked count after 200 ordinary atomic current updates = %d, want <= %d (at most the single still-linked latest current)", gotParkedAfterOrdinary, origParkedLen+1)
	}

	// Relocating a warm cached shard outside db/ and replacing db/revs/0 with a
	// symlink to that relocated shard must fail revFileCache revalidation via
	// descriptor-relative O_NOFOLLOW traversal.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	relocShard := filepath.Join(tmpDir, "relocated-shard-0")
	origShard := filepath.Join(dbDir, "revs", "0")
	if err = os.Rename(origShard, relocShard); err != nil {
		t.Fatalf("Rename(revs/0 -> relocated): %v", err)
	}
	if err = os.Symlink(relocShard, origShard); err != nil {
		t.Fatalf("Symlink(revs/0 -> relocated): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0) with relocated symlinked shard = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(origShard)
	if err = os.Rename(relocShard, origShard); err != nil {
		t.Fatalf("restore revs/0: %v", err)
	}

	// 2. Full YoungestRevision retry/read/close lifecycle when a locked single-link
	// transaction lock (containing valid "0\n" text so an unguarded retry would read
	// and close it!) is renamed over db/current right after preSt: BOTH the racing
	// call AND a subsequent YoungestRevision call before unlocking reject with
	// ErrFSCorrupt and preserve the process-wide POSIX F_SETLK lock.
	txnLock := filepath.Join(dbDir, "txn-protorevs", "11-11.rev-lock")
	if err = os.WriteFile(txnLock, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(11-11.rev-lock): %v", err)
	}
	txnF, err := os.OpenFile(txnLock, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(11-11.rev-lock): %v", err)
	}
	closedTxnF := false
	defer func() {
		if !closedTxnF {
			unlockRawRevMetaFSetlk(txnF)
			_ = txnF.Close()
		}
	}()
	if err = tryRawRevMetaFSetlk(txnF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(11-11.rev-lock): %v", err)
	}

	renamedOnce := false
	metadataAfterPreStatHook = func(cleanName string) {
		if renamedOnce || cleanName != curPath {
			return
		}
		renamedOnce = true
		if rErr := os.Rename(txnLock, curPath); rErr != nil {
			t.Errorf("Rename(11-11.rev-lock -> current): %v", rErr)
		}
	}
	_, err = fsys.YoungestRevision(ctx)
	metadataAfterPreStatHook = nil
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(locked txn-lock renamed over current, call 1) = %v, want ErrFSCorrupt", err)
	}
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(locked txn-lock renamed over current, call 2 before unlock) = %v, want ErrFSCorrupt", err)
	}
	runtime.GC()
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, curPath)

	// 3. Once the lock holder closes its descriptor AND the unlinked inode has
	// Nlink == 0 (cannot be reopened by raw callers), newly created files on the
	// same filesystem (including LIFO inode-reusing Linux tmpfs) remain readable
	// and reclaimUnlockedQuarantineFDs safely closes all quarantined descriptors.
	unlockRawRevMetaFSetlk(txnF)
	_ = txnF.Close()
	closedTxnF = true
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(restored current): %v", err)
	}
	if rev, yErr := fsys.YoungestRevision(ctx); yErr != nil || rev != 0 {
		t.Fatalf("YoungestRevision(after rejected-inode unlink+recreate) = (%d, %v), want (0, nil)", rev, yErr)
	}
	_ = reclaimUnlockedQuarantineFDs()
	racedAliasQuarantine.mu.Lock()
	gotParkedAfterUnlock := len(racedAliasQuarantine.parked)
	racedAliasQuarantine.mu.Unlock()
	if gotParkedAfterUnlock != origParkedLen {
		t.Fatalf("parked count after unlink + lock holder closed = %d, want %d", gotParkedAfterUnlock, origParkedLen)
	}
	freshRepoAfterReject := filepath.Join(tmpDir, "fresh-repo-after-reject")
	freshFS, cErr := Create(ctx, freshRepoAfterReject, CreateOptions{Format: 8})
	if cErr != nil {
		t.Fatalf("Create(fresh-repo-after-reject): %v", cErr)
	}
	_ = freshFS.Close()
}

func TestLoweredRlimitLockHolderAndConcurrentReclaimSerialization(t *testing.T) {
	// Not parallel: temporarily adjusts soft RLIMIT_NOFILE and exercises reclaimers.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "lowered-rlimit-lock")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	lowF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	highFD, err := unix.FcntlInt(lowF.Fd(), unix.F_DUPFD_CLOEXEC, 96)
	_ = lowF.Close()
	if err != nil {
		t.Fatalf("F_DUPFD_CLOEXEC(>=96): %v", err)
	}
	defer func() {
		_ = unix.FcntlFlock(uintptr(highFD), unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
		_ = unix.Close(highFD)
	}()
	if err = unix.FcntlFlock(uintptr(highFD), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		t.Fatalf("FcntlFlock(highFD): %v", err)
	}

	var wlStat unix.Stat_t
	if err = unix.Fstat(highFD, &wlStat); err != nil {
		t.Fatalf("Fstat(highFD): %v", err)
	}

	// Lower soft RLIMIT_NOFILE below highFD (e.g. Cur = 48 < 96) while highFD
	// remains open and holds F_SETLK.
	var origRlim unix.Rlimit
	if err = unix.Getrlimit(unix.RLIMIT_NOFILE, &origRlim); err != nil {
		t.Fatalf("Getrlimit: %v", err)
	}
	lowered := origRlim
	if lowered.Max >= 64 {
		lowered.Cur = 48
		if sErr := unix.Setrlimit(unix.RLIMIT_NOFILE, &lowered); sErr == nil {
			if !processMayHoldLockOnInode(-1, statU64(wlStat.Dev), statU64(wlStat.Ino)) {
				_ = unix.Setrlimit(unix.RLIMIT_NOFILE, &origRlim)
				t.Fatalf("processMayHoldLockOnInode returned false for highFD=%d above lowered Cur=%d", highFD, lowered.Cur)
			}
			_ = unix.Setrlimit(unix.RLIMIT_NOFILE, &origRlim)
		}
	}

	// Park an alias FD for wlPath and hammer concurrent reclaimers while highFD
	// holds F_SETLK: none may close or drop the lock.
	dupAliasFD, err := unix.Open(wlPath, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open(wlPath alias): %v", err)
	}
	if !reserveAliasQuarantineSlot() {
		_ = unix.Close(dupAliasFD)
		t.Fatal("reserveAliasQuarantineSlot failed")
	}
	commitAliasQuarantineSlot(dupAliasFD, statU64(wlStat.Dev), statU64(wlStat.Ino))

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 8 {
				_ = reclaimUnlockedQuarantineFDs()
				_ = reclaimUnlockedQuarantineFiles()
			}
		})
	}
	wg.Wait()
	assertChildRawFSetlkStillHeld(t, wlPath)
}

func TestUnlinkedCloseRenameBackAndPreStatLockedTxnPreserveFSetlk(t *testing.T) {
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})

	tmpDir := t.TempDir()

	// 1. Closing a cached revision reader or open metadata handle whose inode has
	// already been unlinked (Nlink == 0) while an open lock descriptor in this
	// process still holds F_SETLK on that inode must retain the handle without
	// calling close(2).
	unlinkRepo := filepath.Join(tmpDir, "unlinked-close-repo")
	unlinkFS, err := Create(ctx, unlinkRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(unlinked-close-repo): %v", err)
	}
	if _, err = unlinkFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	unlinkDB := filepath.Join(unlinkRepo, "db")
	unlinkR0 := filepath.Join(unlinkDB, "revs", "0", "0")
	_ = os.Chmod(unlinkR0, 0o600)
	unlinkRevLockF, err := os.OpenFile(unlinkR0, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(unlinkR0): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(unlinkRevLockF)
		_ = unlinkRevLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(unlinkRevLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(unlinkR0): %v", err)
	}
	if err = os.Remove(unlinkR0); err != nil {
		t.Fatalf("Remove(unlinkR0): %v", err)
	}

	unlinkCur := filepath.Join(unlinkDB, "current")
	metaF, _, metaCloseFn, _, err := openVerifiedMetadataPlatformOnce(unlinkDB, unlinkCur, 0)
	if err != nil {
		t.Fatalf("openVerifiedMetadataPlatformOnce(unlinkCur): %v", err)
	}
	_ = metaF
	unlinkCurLockF, err := os.OpenFile(unlinkCur, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(unlinkCur): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(unlinkCurLockF)
		_ = unlinkCurLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(unlinkCurLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(unlinkCur): %v", err)
	}
	if err = os.Remove(unlinkCur); err != nil {
		t.Fatalf("Remove(unlinkCur): %v", err)
	}

	if err = unlinkFS.Close(); err != nil {
		t.Fatalf("unlinkFS.Close: %v", err)
	}
	if err = metaCloseFn(); err != nil {
		t.Fatalf("metaCloseFn(unlinked current): %v", err)
	}
	runtime.GC()
	assertChildInheritedFD3FSetlkStillHeld(t, unlinkRevLockF)
	assertChildInheritedFD3FSetlkStillHeld(t, unlinkCurLockF)

	// 2. Rename-to-txn-lock, acquire F_SETLK, and rename BACK to original single-link
	// revision/metadata path (Nlink == 1 at canonical path): closing the cached
	// revision or open metadata handle must retain it rather than taking the
	// single-link close fast path.
	rbRepo := filepath.Join(tmpDir, "rename-back-repo")
	rbFS, err := Create(ctx, rbRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(rename-back-repo): %v", err)
	}
	if _, err = rbFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0) warm: %v", err)
	}
	rbDB := filepath.Join(rbRepo, "db")
	rbR0 := filepath.Join(rbDB, "revs", "0", "0")
	_ = os.Chmod(rbR0, 0o600)
	rbCur := filepath.Join(rbDB, "current")
	rbMetaF, _, rbMetaClose, _, err := openVerifiedMetadataPlatformOnce(rbDB, rbCur, 0)
	if err != nil {
		t.Fatalf("openVerifiedMetadataPlatformOnce(rbCur): %v", err)
	}
	_ = rbMetaF

	rbRevTxn := filepath.Join(rbDB, "txn-protorevs", "21-21.rev-lock")
	if err = os.Rename(rbR0, rbRevTxn); err != nil {
		t.Fatalf("Rename(r0 -> 21-21.rev-lock): %v", err)
	}
	rbRevLockF, err := os.OpenFile(rbRevTxn, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(21-21.rev-lock): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(rbRevLockF)
		_ = rbRevLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(rbRevLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(21-21.rev-lock): %v", err)
	}
	if err = os.Rename(rbRevTxn, rbR0); err != nil {
		t.Fatalf("Rename(21-21.rev-lock -> r0): %v", err)
	}

	rbCurTxn := filepath.Join(rbDB, "txn-protorevs", "22-22.rev-lock")
	if err = os.Rename(rbCur, rbCurTxn); err != nil {
		t.Fatalf("Rename(current -> 22-22.rev-lock): %v", err)
	}
	rbCurLockF, err := os.OpenFile(rbCurTxn, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(22-22.rev-lock): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(rbCurLockF)
		_ = rbCurLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(rbCurLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(22-22.rev-lock): %v", err)
	}
	if err = os.Rename(rbCurTxn, rbCur); err != nil {
		t.Fatalf("Rename(22-22.rev-lock -> current): %v", err)
	}

	if err = rbFS.Close(); err != nil {
		t.Fatalf("rbFS.Close: %v", err)
	}
	if err = rbMetaClose(); err != nil {
		t.Fatalf("rbMetaClose: %v", err)
	}
	runtime.GC()
	assertChildRawFSetlkStillHeld(t, rbR0)
	assertChildRawFSetlkStillHeld(t, rbCur)

	// 3. Locked single-link transaction file renamed onto a revision path, in-db
	// metadata path, or symlinked external metadata target BEFORE preSt (leaving
	// *.rev-lock absent and Nlink == 1) must be rejected before open/close.
	preRepo := filepath.Join(tmpDir, "prestat-locked-rename-repo")
	preFS, err := Create(ctx, preRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(prestat-locked-rename-repo): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, preFS) })

	preDB := filepath.Join(preRepo, "db")
	preR0 := filepath.Join(preDB, "revs", "0", "0")
	r0Bytes, err := os.ReadFile(preR0) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("ReadFile(preR0): %v", err)
	}
	preRevTxn := filepath.Join(preDB, "txn-protorevs", "31-31.rev-lock")
	if err = os.WriteFile(preRevTxn, r0Bytes, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatalf("WriteFile(31-31.rev-lock): %v", err)
	}
	preRevLockF, err := os.OpenFile(preRevTxn, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(31-31.rev-lock): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(preRevLockF)
		_ = preRevLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(preRevLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(31-31.rev-lock): %v", err)
	}
	_ = os.Chmod(preR0, 0o600)
	if err = os.Rename(preRevTxn, preR0); err != nil {
		t.Fatalf("Rename(31-31.rev-lock -> preR0): %v", err)
	}
	if _, err = preFS.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(pre-renamed locked txn on r0) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, preR0)

	preCur := filepath.Join(preDB, "current")
	preCurTxn := filepath.Join(preDB, "txn-protorevs", "32-32.rev-lock")
	if err = os.WriteFile(preCurTxn, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(32-32.rev-lock): %v", err)
	}
	preCurLockF, err := os.OpenFile(preCurTxn, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(32-32.rev-lock): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(preCurLockF)
		_ = preCurLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(preCurLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(32-32.rev-lock): %v", err)
	}
	if err = os.Rename(preCurTxn, preCur); err != nil {
		t.Fatalf("Rename(32-32.rev-lock -> preCur): %v", err)
	}
	if _, err = preFS.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(pre-renamed locked txn on current) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, preCur)

	sharedCur := filepath.Join(tmpDir, "shared-current")
	preExtTxn := filepath.Join(preDB, "txn-protorevs", "33-33.rev-lock")
	if err = os.WriteFile(preExtTxn, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(33-33.rev-lock): %v", err)
	}
	preExtLockF, err := os.OpenFile(preExtTxn, os.O_RDWR, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(33-33.rev-lock): %v", err)
	}
	defer func() {
		unlockRawRevMetaFSetlk(preExtLockF)
		_ = preExtLockF.Close()
	}()
	if err = tryRawRevMetaFSetlk(preExtLockF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk(33-33.rev-lock): %v", err)
	}
	if err = os.Rename(preExtTxn, sharedCur); err != nil {
		t.Fatalf("Rename(33-33.rev-lock -> shared-current): %v", err)
	}
	_ = os.Remove(preCur)
	if err = os.Symlink(sharedCur, preCur); err != nil {
		t.Fatalf("Symlink(current -> shared-current): %v", err)
	}
	if _, err = preFS.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(pre-renamed locked txn on symlinked shared-current) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, sharedCur)
}

func TestStandaloneMetadataUnregistersOwnReaderFDAndMissingDescriptorDirsFallback(t *testing.T) {
	// Not parallel: overrides processFDDirs to simulate a chroot lacking both
	// /proc/self/fd and /dev/fd.
	ctx := t.Context()
	racedAliasQuarantine.mu.Lock()
	origParkedLen := len(racedAliasQuarantine.parked)
	origParkedFilesLen := len(racedAliasQuarantine.parkedFiles)
	racedAliasQuarantine.mu.Unlock()
	t.Cleanup(func() {
		drainTestQuarantineTail(origParkedLen, origParkedFilesLen)
	})

	tmpDir := t.TempDir()

	// 1. Standalone openMetadataDescriptor / readRevpropManifestFromDisk (dbDir == "")
	// must NOT leave its closed FD registered in ownReaderFDs; if the kernel
	// reuses that FD number for a raw F_SETLK lock holder, holder scans must
	// still detect it.
	manifestFile := filepath.Join(tmpDir, "manifest")
	if err := os.WriteFile(manifestFile, []byte("1.0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(manifest): %v", err)
	}
	mf, mfInfo, err := openMetadataDescriptor(manifestFile)
	if err != nil {
		t.Fatalf("openMetadataDescriptor: %v", err)
	}
	manifestFD := int(mf.Fd())
	racedAliasQuarantine.mu.Lock()
	_, leakedBeforeClose := racedAliasQuarantine.ownReaderFDs[manifestFD]
	racedAliasQuarantine.mu.Unlock()
	if leakedBeforeClose {
		_ = mf.Close()
		t.Fatalf("standalone openMetadataDescriptor left fd %d in ownReaderFDs", manifestFD)
	}
	if _, _, err = readBoundedRegularHandle(mf, mfInfo, maxPackManifestBytes); err != nil {
		t.Fatalf("readBoundedRegularHandle(manifest): %v", err)
	}
	if _, _, _, err = readRevpropManifestFromDisk(manifestFile); err != nil {
		t.Fatalf("readRevpropManifestFromDisk: %v", err)
	}
	reusedLockPath := filepath.Join(tmpDir, "reused-fd.lock")
	reusedF, err := os.OpenFile(reusedLockPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(reused-fd.lock): %v", err)
	}
	var reusedSt unix.Stat_t
	if err = unix.Fstat(int(reusedF.Fd()), &reusedSt); err != nil {
		_ = reusedF.Close()
		t.Fatalf("Fstat(reused-fd.lock): %v", err)
	}
	if !processMayHoldLockOnInode(-1, statU64(reusedSt.Dev), statU64(reusedSt.Ino)) {
		_ = reusedF.Close()
		t.Fatal("processMayHoldLockOnInode failed to detect reused descriptor after standalone manifest close")
	}
	_ = reusedF.Close()

	// 2. When BOTH /proc/self/fd and /dev/fd are unavailable (minimal chroot),
	// normal repository Open, YoungestRevision, and RevisionRoot still succeed
	// while named lock-file aliases still fail closed without dropping F_SETLK.
	origFDDirs := processFDDirs
	processFDDirs = []string{
		filepath.Join(tmpDir, "no-proc-self-fd"),
		filepath.Join(tmpDir, "no-dev-fd"),
	}
	defer func() { processFDDirs = origFDDirs }()

	repoDir := filepath.Join(tmpDir, "chroot-no-fddirs")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(chroot-no-fddirs): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open without descriptor dirs: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	youngest, err := reopened.YoungestRevision(ctx)
	if err != nil || youngest != 0 {
		t.Fatalf("YoungestRevision without descriptor dirs = (%d, %v), want (0, nil)", youngest, err)
	}
	root, err := reopened.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatalf("RevisionRoot(0) without descriptor dirs: %v", err)
	}
	if entries, dErr := root.DirEntries(ctx, "/"); dErr != nil || len(entries) != 0 {
		t.Fatalf("DirEntries(/) without descriptor dirs = (%v, %v), want empty", entries, dErr)
	}

	dbDir := filepath.Join(repoDir, "db")
	wlPath := filepath.Join(dbDir, "write-lock")
	wlF, err := os.OpenFile(wlPath, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test lock path
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlF.Close() }()
	if err = tryRawRevMetaFSetlk(wlF); err != nil {
		t.Fatalf("tryRawRevMetaFSetlk: %v", err)
	}
	defer unlockRawRevMetaFSetlk(wlF)

	curPath := filepath.Join(dbDir, "current")
	_ = os.Remove(curPath)
	if err = os.Link(wlPath, curPath); err != nil {
		t.Fatalf("Link(write-lock -> current): %v", err)
	}
	if _, err = reopened.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(hardlink -> write-lock without descriptor dirs) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}
