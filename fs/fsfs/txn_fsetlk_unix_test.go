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

func tryRawTxnFSetlk(f *os.File) error {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	return unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
}

func unlockRawTxnFSetlk(f *os.File) {
	fd := f.Fd()
	defer runtime.KeepAlive(f)
	_ = unix.FcntlFlock(fd, unix.F_SETLK, &unix.Flock_t{Type: unix.F_UNLCK})
}

func TestTxnAndPinNoFollowPreserveRawPOSIXFSetlk(t *testing.T) {
	if probePath := os.Getenv("GOSVN_PROBE_TXN_RAW_FSETLK"); probePath != "" {
		f, err := os.OpenFile(probePath, os.O_RDWR, 0) //nolint:gosec // child process probes parent's raw F_SETLK lock
		if err != nil {
			t.Fatalf("probe OpenFile: %v", err)
		}
		defer func() { _ = f.Close() }()
		if lockErr := tryRawTxnFSetlk(f); !lockBusy(lockErr) {
			t.Fatalf("expected parent process-wide F_SETLK lock to remain busy, got %v", lockErr)
		}
		return
	}
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "txn-raw-fsetlk")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIfc, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tx := txIfc.(*Transaction)
	defer func() { _ = tx.Abort(ctx) }()

	node0Path := tx.path("node.0.0")
	_ = os.Remove(node0Path)
	if err = os.Symlink("../../write-lock", node0Path); err != nil {
		t.Fatalf("Symlink(node.0.0 -> ../../write-lock): %v", err)
	}
	propsPath := tx.path("props")
	_ = os.Remove(propsPath)
	if err = os.Symlink("../../write-lock", propsPath); err != nil {
		t.Fatalf("Symlink(props -> ../../write-lock): %v", err)
	}
	pinSym := filepath.Join(repoDir, "db", ".pin-sym")
	if err = os.Symlink("write-lock", pinSym); err != nil {
		t.Fatalf("Symlink(.pin-sym -> write-lock): %v", err)
	}

	// Acquire a raw process-owned POSIX F_SETLK lock directly (without flock or
	// Linux F_OFD_SETLK masking) so any open+close of write-lock drops it.
	wlPath := filepath.Join(repoDir, "db", "write-lock")
	wlInfo, err := os.Stat(wlPath)
	if err != nil {
		t.Fatalf("Stat(write-lock): %v", err)
	}
	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // test lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawTxnFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawTxnFSetlk(parent): %v", err)
	}
	defer unlockRawTxnFSetlk(wlFile)

	if _, rErr := tx.readTxnFile(ctx.Done(), ctx.Err, "read node", tx.txnFileRelative("node.0.0"), maxTxnNodeFileBytes); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("readTxnFile(symlink -> ../../write-lock) = %v, want ErrFSCorrupt", rErr)
	}
	if _, pErr := tx.readPropertiesUnlocked(ctx); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("readPropertiesUnlocked(symlink -> ../../write-lock) = %v, want ErrFSCorrupt", pErr)
	}
	if wErr := tx.overwriteTxnFileInDB(tx.txnFileRelative("node.0.0"), []byte("x")); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("overwriteTxnFileInDB(symlink -> ../../write-lock) = %v, want ErrFSCorrupt", wErr)
	}
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	if _, pinErr := openPinHandleInRoot(dbRoot, ".pin-sym", wlInfo, "corrupt"); !errors.Is(pinErr, svn.ErrFSCorrupt) {
		_ = dbRoot.Close()
		t.Fatalf("openPinHandleInRoot(.pin-sym -> write-lock) = %v, want ErrFSCorrupt", pinErr)
	}
	_ = dbRoot.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestTxnAndPinNoFollowPreserveRawPOSIXFSetlk$") //nolint:gosec // self-exec test binary
	cmd.Env = append(os.Environ(), "GOSVN_PROBE_TXN_RAW_FSETLK="+wlPath)
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("child raw F_SETLK probe failed (%v):\n%s", cErr, out)
	}
}
