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

func tryRawRevpropFSetlk(f *os.File) error {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	return unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func unlockRawRevpropFSetlk(f *os.File) {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	_ = unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}

func TestRevpropsAndUUIDBackupNoFollowPreserveRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_REVPROP_RAW_FSETLK"); probePath != "" {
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

	repoDir := filepath.Join(t.TempDir(), "revprop-raw-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	uuidPath := filepath.Join(dbDir, "uuid")
	savedUUIDInfo, err := os.Lstat(uuidPath)
	if err != nil {
		t.Fatalf("Lstat(uuid): %v", err)
	}
	if err = os.Remove(uuidPath); err != nil {
		t.Fatalf("Remove(uuid): %v", err)
	}
	if err = os.Symlink("write-lock", uuidPath); err != nil {
		t.Fatalf("Symlink(uuid -> write-lock): %v", err)
	}

	r0PropPath := fsys.unpackedRevpropPath(0)
	_ = os.Chmod(r0PropPath, 0o600)
	_ = os.Remove(r0PropPath)
	if err = os.Symlink("../../write-lock", r0PropPath); err != nil {
		t.Fatalf("Symlink(r0 revprop -> ../../write-lock): %v", err)
	}

	// Acquire a raw process-owned POSIX F_SETLK lock directly (without flock or
	// Linux F_OFD_SETLK) so any open+close of write-lock immediately drops it.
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

	if _, rpErr := fsys.readLooseRevpropBytes(ctx, filepath.Join("revprops", "0", "0"), 0); !errors.Is(rpErr, svn.ErrFSCorrupt) {
		t.Fatalf("readLooseRevpropBytes(symlink -> ../../write-lock) = %v, want ErrFSCorrupt", rpErr)
	}
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	if _, bakErr := prepareUUIDBackupInRoot(dbRoot, savedUUIDInfo, "corrupt", nil); !errors.Is(bakErr, svn.ErrFSCorrupt) {
		_ = dbRoot.Close()
		t.Fatalf("prepareUUIDBackupInRoot(uuid -> write-lock) = %v, want ErrFSCorrupt", bakErr)
	}
	_ = dbRoot.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRevpropsAndUUIDBackupNoFollowPreserveRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_REVPROP_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}

func TestUUIDHardLinkToWriteLockPreservesRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_UUID_HARDLINK_FSETLK"); probePath != "" {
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

	repoDir := filepath.Join(t.TempDir(), "uuid-hardlink-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	uuidPath := filepath.Join(dbDir, "uuid")
	wlPath := filepath.Join(dbDir, "write-lock")
	if err = os.Remove(uuidPath); err != nil {
		t.Fatalf("Remove(uuid): %v", err)
	}
	if err = os.Link(wlPath, uuidPath); err != nil {
		t.Fatalf("Link(write-lock -> uuid): %v", err)
	}

	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // test lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevpropFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevpropFSetlk(parent): %v", err)
	}
	defer unlockRawRevpropFSetlk(wlFile)

	var deferredCloses []*os.File
	defer func() {
		for _, f := range deferredCloses {
			_ = f.Close()
		}
	}()
	if wErr := writeUUIDInDBRoot(ctx, dbDir, []byte("22222222-3333-4444-5555-666666666666\n"), &deferredCloses); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("writeUUIDInDBRoot(uuid hard-linked to write-lock) = %v, want ErrFSCorrupt", wErr)
	}

	// Also verify deferred retention when db/uuid is hard-linked to an arbitrary
	// external lock file held via raw POSIX F_SETLK: backup read must not close
	// the descriptor before deferredCloses runs after the critical section.
	extLockPath := filepath.Join(dbDir, "external-fsetlk-target")
	if err = os.WriteFile(extLockPath, []byte("11111111-2222-3333-4444-555555555555\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(external-fsetlk-target): %v", err)
	}
	if err = os.Remove(uuidPath); err != nil {
		t.Fatalf("Remove(hard-linked uuid): %v", err)
	}
	if err = os.Link(extLockPath, uuidPath); err != nil {
		t.Fatalf("Link(external-fsetlk-target -> uuid): %v", err)
	}
	extFile, err := os.OpenFile(extLockPath, os.O_RDWR, 0) //nolint:gosec // test external F_SETLK target
	if err != nil {
		t.Fatalf("OpenFile(external-fsetlk-target): %v", err)
	}
	defer func() { _ = extFile.Close() }()
	if err = tryRawRevpropFSetlk(extFile); err != nil {
		t.Fatalf("tryRawRevpropFSetlk(extFile): %v", err)
	}
	defer unlockRawRevpropFSetlk(extFile)

	if wErr := writeUUIDInDBRoot(ctx, dbDir, []byte("22222222-3333-4444-5555-666666666666\n"), &deferredCloses); wErr != nil {
		t.Fatalf("writeUUIDInDBRoot(uuid hard-linked to external file): %v", wErr)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	for _, lockedPath := range []string{wlPath, extLockPath} {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUUIDHardLinkToWriteLockPreservesRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_UUID_HARDLINK_FSETLK="+lockedPath)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("child raw F_SETLK probe for %s failed (%v):\n%s", lockedPath, cErr, out)
		}
	}
}

func TestPostUnlockDrainsRetainedDescriptorsBeforeGateHandoff(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_HANDOFF_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes second holder's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawRevpropFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected second holder's process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "uuid-gate-handoff")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	wlPath := filepath.Join(repoDir, "db", "write-lock")
	g1Entered := make(chan struct{})
	releaseG1 := make(chan struct{})
	g1Returned := make(chan error, 1)
	var retainedAlias *os.File

	go func() {
		var deferredCloses []*os.File
		drainDeferred := func() {
			for _, f := range deferredCloses {
				_ = f.Close()
			}
			deferredCloses = nil
		}
		defer drainDeferred()
		lErr := fsys.withWriteLockPostUnlock(ctx, drainDeferred, func() error {
			dup, oErr := os.OpenFile(wlPath, os.O_RDONLY, 0) //nolint:gosec // simulated retained mismatch descriptor to write-lock
			if oErr != nil {
				return oErr
			}
			retainedAlias = dup
			deferredCloses = append(deferredCloses, dup)
			close(g1Entered)
			<-releaseG1
			return nil
		})
		g1Returned <- lErr
	}()

	<-g1Entered
	g2Done := make(chan error, 1)
	go func() {
		g2Done <- fsys.withDBLock(ctx, "write-lock", func() error {
			// By the time goroutine 2 acquires gate.busy, goroutine 1's postUnlock
			// must already have closed retainedAlias so it cannot release goroutine 2's
			// process-owned F_SETLK lock after handoff.
			if closeErr := retainedAlias.Close(); !errors.Is(closeErr, os.ErrClosed) {
				t.Errorf("retainedAlias.Close() = %v on gate handoff, want os.ErrClosed", closeErr)
			}
			holderFD, oErr := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // raw F_SETLK holder in goroutine 2
			if oErr != nil {
				return oErr
			}
			defer func() { _ = holderFD.Close() }()
			if fErr := tryRawRevpropFSetlk(holderFD); fErr != nil {
				return fErr
			}
			defer unlockRawRevpropFSetlk(holderFD)

			// Wait for goroutine 1 to finish all outer defers, then confirm
			// goroutine 2's raw POSIX F_SETLK lock is still held across processes.
			if g1Err := <-g1Returned; g1Err != nil {
				return g1Err
			}
			exe, exErr := os.Executable()
			if exErr != nil {
				return exErr
			}
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestPostUnlockDrainsRetainedDescriptorsBeforeGateHandoff$") //nolint:gosec // self-exec test binary
			cmd.Env = append(os.Environ(), "GOSVN_PROBE_HANDOFF_RAW_FSETLK="+wlPath)
			if out, cErr := cmd.CombinedOutput(); cErr != nil {
				t.Errorf("child raw F_SETLK probe after handoff failed (%v):\n%s", cErr, out)
			}
			return nil
		})
	}()

	// Give goroutine 2 a moment to queue on gate.busy, then release goroutine 1.
	if err = fsys.withRepoLock(ctx, "write-lock", true, func() error { return nil }); !errors.Is(err, svn.ErrFSRepBeingWritten) {
		t.Fatalf("expected gate.busy to be held by goroutine 1, got %v", err)
	}
	close(releaseG1)
	if err = <-g2Done; err != nil {
		t.Fatalf("goroutine 2 withDBLock: %v", err)
	}
}

func TestRevpropsReadableUnderSearchOnlyShard(t *testing.T) {
	if !supportsSearchOnlyDirOpen {
		t.Skip("platform lacks O_SEARCH/O_PATH search-only directory descriptors")
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "revprop-search-only-shard")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	shardDir := filepath.Join(repoDir, "db", "revprops", "0")
	r0PropPath := fsys.unpackedRevpropPath(0)
	if err = os.Chmod(r0PropPath, 0o444); err != nil {
		t.Fatalf("Chmod(r0 revprop 0444): %v", err)
	}
	if err = os.Chmod(shardDir, 0o111); err != nil {
		t.Fatalf("Chmod(revprops/0 0111): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(shardDir, 0o700) })

	props, err := fsys.RevisionProps(ctx, 0)
	if err != nil {
		t.Fatalf("RevisionProps(0) under mode 0111 shard: %v", err)
	}
	if len(props["svn:date"]) == 0 {
		t.Fatalf("expected svn:date in RevisionProps(0), got %v", props)
	}
}
