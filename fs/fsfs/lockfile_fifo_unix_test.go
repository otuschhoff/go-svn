//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAdvisoryLocksRejectWriterlessFIFOsWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "fifo-lockfiles")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	runBoundedFIFO := func(fifoPath string, fn func() error) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case res := <-done:
			return res
		case <-time.After(3 * time.Second):
			// Wake any stranded open(2) on the FIFO before failing so the goroutine exits cleanly.
			if dirRoot, rErr := os.OpenRoot(filepath.Dir(fifoPath)); rErr == nil {
				if wake, wErr := dirRoot.OpenFile(filepath.Base(fifoPath), os.O_RDWR|unix.O_NONBLOCK, 0); wErr == nil {
					_ = wake.Close()
				}
				_ = dirRoot.Close()
			}
			<-done //nolint:errcheck // drain worker channel after waking FIFO so goroutine exits before Fatalf
			t.Fatalf("operation on FIFO %s blocked in open/lock", fifoPath)
			return nil
		}
	}

	// 1. Writerless FIFO at db/write-lock fails promptly with ErrFSCorrupt.
	writeLockFIFO := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLockFIFO)
	if err = unix.Mkfifo(writeLockFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo(write-lock): %v", err)
	}
	if lErr := runBoundedFIFO(writeLockFIFO, func() error {
		_, lockErr := fsys.Lock(ctx, "/fifo.txt", "", "alice", "", time.Time{}, false)
		return lockErr
	}); !errors.Is(lErr, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(FIFO at db/write-lock) = %v, want ErrFSCorrupt", lErr)
	}
	_ = os.Remove(writeLockFIFO)

	// 2. Writerless FIFO at standalone withWriteLock target fails promptly with ErrFSCorrupt.
	standaloneFIFO := filepath.Join(t.TempDir(), "standalone-lock")
	if err = unix.Mkfifo(standaloneFIFO, 0o600); err != nil {
		t.Fatalf("Mkfifo(standalone): %v", err)
	}
	if wErr := runBoundedFIFO(standaloneFIFO, func() error {
		return withWriteLock(ctx, standaloneFIFO, func() error { return nil })
	}); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("withWriteLock(FIFO) = %v, want ErrFSCorrupt", wErr)
	}
}

// Not parallel because unix.Umask is process-wide.
func TestWriteLockFileZeroPermUnderOwnerMaskingUmask(t *testing.T) {
	dir := t.TempDir()
	zeroLock := filepath.Join(dir, "locks", "abc", "abcdef0123456789abcdef0123456789")
	if err := os.MkdirAll(filepath.Dir(zeroLock), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	oldMask := unix.Umask(0o477)
	err := writeLockFile(zeroLock, svn.Props{"path": []byte("/umask-zero.txt")}, 0)
	unix.Umask(oldMask)
	if err != nil {
		t.Fatalf("writeLockFile(perm=0, umask=0477): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(zeroLock, 0o600) })

	st, err := os.Stat(zeroLock)
	if err != nil || st.Mode().Perm() != 0 {
		t.Fatalf("Stat(zeroLock) mode = (%v, %v), want 0000", st, err)
	}
}

func TestStagedLockSymlinkSwapDoesNotReleaseActivePOSIXWriteLock(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_WRITELOCK_PATH"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // test child probes parent's advisory lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryLockFile(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent F_SETLK write-lock to remain busy, got tryLockFile=%v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	dbDir := t.TempDir()
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	wlPath := filepath.Join(dbDir, "write-lock")
	if err = os.WriteFile(wlPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(write-lock): %v", err)
	}

	// Hold an active POSIX F_SETLK exclusive lock on db/write-lock while
	// swapping a staged lock temp file for an in-root symlink ../../write-lock.
	err = withWriteLock(ctx, wlPath, func() error {
		const dstRel = "locks/abc/abcdef0123456789abcdef0123456789"
		tmp, tmpRel, oErr := openLockTempFileInRoot(dbRoot, filepath.Dir(dstRel), 0o600)
		if oErr != nil {
			t.Fatalf("openLockTempFileInRoot: %v", oErr)
		}
		tmpInfo, sErr := stageLockTemp(tmp, []byte("staged\n"), 0o444)
		if sErr != nil {
			t.Fatalf("stageLockTemp: %v", sErr)
		}
		// Replace the staged pathname with an in-root symlink to ../../write-lock.
		if rErr := dbRoot.Remove(tmpRel); rErr != nil {
			_ = tmp.Close()
			t.Fatalf("Remove(tmpRel): %v", rErr)
		}
		if symErr := os.Symlink("../../write-lock", filepath.Join(dbDir, tmpRel)); symErr != nil {
			_ = tmp.Close()
			t.Fatalf("Symlink(tmpRel -> ../../write-lock): %v", symErr)
		}
		pubErr := publishPinnedLockInRoot(dbRoot, &lockPublishState{
			tmpRel:  tmpRel,
			relPath: dstRel,
			tmp:     tmp,
			tmpInfo: tmpInfo,
			perm:    0o444,
		})
		if !errors.Is(pubErr, svn.ErrFSCorrupt) {
			t.Fatalf("publishPinnedLockInRoot(swapped leaf symlink) = %v, want ErrFSCorrupt", pubErr)
		}

		// Also verify reading an in-root leaf symlink (locks/abc/<digest> -> ../../write-lock)
		// via readLockBytesInRoot rejects with ErrFSCorrupt WITHOUT opening/closing write-lock.
		if symErr := os.Symlink("../../write-lock", filepath.Join(dbDir, dstRel)); symErr != nil {
			t.Fatalf("Symlink(dstRel -> ../../write-lock): %v", symErr)
		}
		if _, rdErr := readLockBytesInRoot(nil, nil, dbRoot, dstRel, dstRel); !errors.Is(rdErr, svn.ErrFSCorrupt) {
			t.Fatalf("readLockBytesInRoot(leaf symlink -> ../../write-lock) = %v, want ErrFSCorrupt", rdErr)
		}

		// Also verify parent-shard swaps (symlink ../write-lock and writerless FIFO)
		// inside openNoFollowSubdir never open write-lock or block.
		rootDirFile, rErr := dbRoot.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
		if rErr != nil {
			t.Fatalf("OpenFile(.): %v", rErr)
		}
		defer func() { _ = rootDirFile.Close() }()

		shardPath := filepath.Join(dbDir, "locks", "abc")
		if rmErr := os.RemoveAll(shardPath); rmErr != nil {
			t.Fatalf("RemoveAll(locks/abc): %v", rmErr)
		}
		if symErr := os.Symlink("../write-lock", shardPath); symErr != nil {
			t.Fatalf("Symlink(locks/abc -> ../write-lock): %v", symErr)
		}
		if _, _, subErr := openNoFollowSubdir(int(rootDirFile.Fd()), "locks/abc", "corrupt"); !errors.Is(subErr, svn.ErrFSCorrupt) {
			t.Fatalf("openNoFollowSubdir(parent symlink -> ../write-lock) = %v, want ErrFSCorrupt", subErr)
		}
		_ = os.Remove(shardPath)
		if fifoErr := unix.Mkfifo(shardPath, 0o600); fifoErr != nil {
			t.Fatalf("Mkfifo(locks/abc): %v", fifoErr)
		}
		if _, _, subErr := openNoFollowSubdir(int(rootDirFile.Fd()), "locks/abc", "corrupt"); !errors.Is(subErr, svn.ErrFSCorrupt) {
			t.Fatalf("openNoFollowSubdir(parent FIFO) = %v, want ErrFSCorrupt", subErr)
		}

		// Spawn a child process to prove the parent's F_SETLK lock on write-lock
		// is STILL held (was never opened and closed via leaf or parent symlink).
		exe, exErr := os.Executable()
		if exErr != nil {
			t.Fatalf("Executable: %v", exErr)
		}
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestStagedLockSymlinkSwapDoesNotReleaseActivePOSIXWriteLock$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_WRITELOCK_PATH="+wlPath)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("child F_SETLK probe failed (%v):\n%s", cErr, out)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withWriteLock: %v", err)
	}
}
