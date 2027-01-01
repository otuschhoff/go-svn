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

func tryRawOriginFSetlk(f *os.File) error {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	return unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func unlockRawOriginFSetlk(f *os.File) {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	_ = unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}

func TestNodeOriginsNoFollowPreservesRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_ORIGIN_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawOriginFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "origin-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format 2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	shardPath := filepath.Join(repoDir, "db", "node-origins", "0")
	_ = os.Remove(shardPath)
	if err = os.Symlink("../write-lock", shardPath); err != nil {
		t.Fatalf("Symlink(node-origins/0 -> ../write-lock): %v", err)
	}

	// Acquire a raw process-owned POSIX F_SETLK record lock directly (without
	// flock or Linux F_OFD_SETLK masking) so any open+close of write-lock drops it.
	wlPath := filepath.Join(repoDir, "db", "write-lock")
	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // test lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawOriginFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawOriginFSetlk(parent): %v", err)
	}
	defer unlockRawOriginFSetlk(wlFile)

	pErr := persistNodeOriginWithCtx(ctx.Done(), ctx.Err, shardPath, "1", "1.0.r1/10")
	if !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("persistNodeOriginWithCtx(in-root symlink -> ../write-lock) = %v, want ErrFSCorrupt", pErr)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNodeOriginsNoFollowPreservesRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_ORIGIN_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}
