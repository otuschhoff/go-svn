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
	if _, bakErr := prepareUUIDBackupInRoot(dbRoot, savedUUIDInfo, "corrupt"); !errors.Is(bakErr, svn.ErrFSCorrupt) {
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

func TestRevpropsReadableUnderSearchOnlyShard(t *testing.T) {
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
