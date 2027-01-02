//go:build !windows && !js && !wasip1

package fsfs

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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

func TestUUIDHardLinksPreserveWriteTxnAndExternalPOSIXFSetlk(t *testing.T) {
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

	// Start a real BeginTxn first so txn-current-lock exists on disk, then abort it.
	tx0, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(setup): %v", err)
	}
	if err = tx0.Abort(ctx); err != nil {
		t.Fatalf("Abort(setup): %v", err)
	}
	txnLockPath := filepath.Join(dbDir, "txn-current-lock")

	wlFile, err := os.OpenFile(wlPath, os.O_RDWR, 0) //nolint:gosec // test lock target
	if err != nil {
		t.Fatalf("OpenFile(write-lock): %v", err)
	}
	defer func() { _ = wlFile.Close() }()
	if err = tryRawRevpropFSetlk(wlFile); err != nil {
		t.Fatalf("tryRawRevpropFSetlk(write-lock): %v", err)
	}
	defer unlockRawRevpropFSetlk(wlFile)

	// 1. Hard link db/uuid -> write-lock rejected without opening/closing write-lock.
	if err = os.Remove(uuidPath); err != nil {
		t.Fatalf("Remove(uuid): %v", err)
	}
	if err = os.Link(wlPath, uuidPath); err != nil {
		t.Fatalf("Link(write-lock -> uuid): %v", err)
	}
	if wErr := writeUUIDInDBRoot(ctx, dbDir, []byte("22222222-3333-4444-5555-666666666666\n")); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("writeUUIDInDBRoot(uuid -> write-lock) = %v, want ErrFSCorrupt", wErr)
	}

	// 2. Overlapping BeginTxn holding txn-current-lock while SetUUID runs against
	// a raced/pre-existing hard link to txn-current-lock preserves txn-current-lock's F_SETLK.
	txnEntered := make(chan struct{})
	releaseTxn := make(chan struct{})
	txnDone := make(chan error, 1)
	go func() {
		txnDone <- fsys.withDBLock(ctx, "txn-current-lock", func() error {
			close(txnEntered)
			<-releaseTxn
			return nil
		})
	}()
	<-txnEntered

	if err = os.Remove(uuidPath); err != nil {
		close(releaseTxn)
		t.Fatalf("Remove(uuid for txn-current-lock): %v", err)
	}
	if err = os.Link(txnLockPath, uuidPath); err != nil {
		close(releaseTxn)
		t.Fatalf("Link(txn-current-lock -> uuid): %v", err)
	}
	if wErr := writeUUIDInDBRoot(ctx, dbDir, []byte("22222222-3333-4444-5555-666666666666\n")); !errors.Is(wErr, svn.ErrFSCorrupt) {
		close(releaseTxn)
		t.Fatalf("writeUUIDInDBRoot(uuid -> txn-current-lock) = %v, want ErrFSCorrupt", wErr)
	}

	// 3. Hard link db/uuid -> arbitrary external file holding raw F_SETLK:
	// linkat-based backup opens and closes zero descriptors on the old inode, so
	// writeUUIDInDBRoot succeeds while external F_SETLK stays busy!
	extLockPath := filepath.Join(dbDir, "external-fsetlk-target")
	if err = os.WriteFile(extLockPath, []byte("11111111-2222-3333-4444-555555555555\n"), 0o600); err != nil {
		close(releaseTxn)
		t.Fatalf("WriteFile(external-fsetlk-target): %v", err)
	}
	extFile, err := os.OpenFile(extLockPath, os.O_RDWR, 0) //nolint:gosec // test external F_SETLK target
	if err != nil {
		close(releaseTxn)
		t.Fatalf("OpenFile(external-fsetlk-target): %v", err)
	}
	defer func() { _ = extFile.Close() }()
	if err = tryRawRevpropFSetlk(extFile); err != nil {
		close(releaseTxn)
		t.Fatalf("tryRawRevpropFSetlk(extFile): %v", err)
	}
	defer unlockRawRevpropFSetlk(extFile)

	if err = os.Remove(uuidPath); err != nil {
		close(releaseTxn)
		t.Fatalf("Remove(uuid for extLockPath): %v", err)
	}
	if err = os.Link(extLockPath, uuidPath); err != nil {
		close(releaseTxn)
		t.Fatalf("Link(external-fsetlk-target -> uuid): %v", err)
	}
	if wErr := writeUUIDInDBRoot(ctx, dbDir, []byte("22222222-3333-4444-5555-666666666666\n")); wErr != nil {
		close(releaseTxn)
		t.Fatalf("writeUUIDInDBRoot(uuid -> external-fsetlk-target): %v", wErr)
	}

	exe, err := os.Executable()
	if err != nil {
		close(releaseTxn)
		t.Fatalf("Executable: %v", err)
	}
	for _, lockedPath := range []string{wlPath, txnLockPath, extLockPath} {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestUUIDHardLinksPreserveWriteTxnAndExternalPOSIXFSetlk$") //nolint:gosec // self-exec test binary
		cmd.Env = append(os.Environ(), "GOSVN_PROBE_UUID_HARDLINK_FSETLK="+lockedPath)
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			close(releaseTxn)
			t.Fatalf("child raw F_SETLK probe for %s failed (%v):\n%s", lockedPath, cErr, out)
		}
	}
	close(releaseTxn)
	if err = <-txnDone; err != nil {
		t.Fatalf("concurrent txn-current-lock holder: %v", err)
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

func TestUUIDRollbackFailurePreservesHardLinkBackup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "uuid-preserve-backup")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	origUUIDBytes := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))

	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	dstInfo, targetPerm, hasExplicit, err := resolveUUIDTargetPerm(dbRoot)
	if err != nil {
		t.Fatalf("resolveUUIDTargetPerm: %v", err)
	}
	tmp, tmpRel, err := openDBRootTempFile(dbRoot, ".uuid-tmp-", txnTempFileMode)
	if err != nil {
		t.Fatalf("openDBRootTempFile: %v", err)
	}
	tmpInfo, err := stageUUIDTemp(tmp, []byte("ffffffff-eeee-4ddd-8ccc-bbbbbbbbbbbb\n"), targetPerm, hasExplicit)
	if err != nil {
		t.Fatalf("stageUUIDTemp: %v", err)
	}

	pubErr := publishPinnedUUIDInRoot(ctx, dbRoot, tmpRel, tmp, tmpInfo, dstInfo, func() {
		_ = os.Remove(filepath.Join(dbDir, "uuid"))
		_ = os.Mkdir(filepath.Join(dbDir, "uuid"), 0o700)
		_ = os.WriteFile(filepath.Join(dbDir, "uuid", "occupant"), []byte("busy"), 0o600)
	})
	if !errors.Is(pubErr, svn.ErrFSCorrupt) || !strings.Contains(pubErr.Error(), ".uuid-bak-") {
		t.Fatalf("publishPinnedUUIDInRoot(nonempty dir) = %v, want ErrFSCorrupt mentioning preserved .uuid-bak-* path", pubErr)
	}
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatalf("ReadDir(db): %v", err)
	}
	var foundBackup []byte
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".uuid-bak-") {
			foundBackup = testutil.ReadFile(t, filepath.Join(dbDir, ent.Name()))
		}
	}
	if !bytes.Equal(foundBackup, origUUIDBytes) {
		t.Fatalf("preserved backup = %q, want original %q", foundBackup, origUUIDBytes)
	}

	// Also verify post-restore-rename substitution preserves the .uuid-bak-* entry:
	// restoreUUIDLinkBackupInRoot stages through a separate .uuid-restore-* link,
	// so even if "uuid" is substituted again before verification, .uuid-bak-* survives.
	repoDir2 := filepath.Join(t.TempDir(), "uuid-preserve-after-restore-sub")
	fsys2, err := Create(ctx, repoDir2, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repo2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys2) })

	dbDir2 := filepath.Join(repoDir2, "db")
	orig2 := testutil.ReadFile(t, filepath.Join(dbDir2, "uuid"))
	dbRoot2, err := os.OpenRoot(dbDir2)
	if err != nil {
		t.Fatalf("OpenRoot(db2): %v", err)
	}
	defer func() { _ = dbRoot2.Close() }()

	dstInfo2, _, _, err := resolveUUIDTargetPerm(dbRoot2)
	if err != nil {
		t.Fatalf("resolveUUIDTargetPerm(2): %v", err)
	}
	bak2, err := prepareUUIDBackupInRoot(dbRoot2, dstInfo2, "corrupt")
	if err != nil {
		t.Fatalf("prepareUUIDBackupInRoot(2): %v", err)
	}
	savedBakRel := bak2.linkRel
	// Replace uuid with a distinct inode so restoreUUIDLinkBackupInRoot runs,
	// then substitute uuid again right after the restore rename before verification.
	_ = dbRoot2.Remove("uuid")
	if err = dbRoot2.WriteFile("uuid", []byte("corrupt1\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt1): %v", err)
	}
	restoreErr := restoreUUIDLinkBackupInRoot(ctx, dbRoot2, &bak2, dstInfo2, "corrupt", func() {
		_ = dbRoot2.Remove("uuid")
		_ = dbRoot2.WriteFile("uuid", []byte("corrupt2\n"), 0o600)
	})
	cleanupUUIDBackupInRoot(dbRoot2, &bak2, dstInfo2)
	if !errors.Is(restoreErr, svn.ErrFSCorrupt) || !strings.Contains(restoreErr.Error(), savedBakRel) {
		t.Fatalf("restoreUUIDLinkBackupInRoot(post-restore substitution) = %v, want ErrFSCorrupt mentioning %s", restoreErr, savedBakRel)
	}
	preserved2 := testutil.ReadFile(t, filepath.Join(dbDir2, savedBakRel))
	if !bytes.Equal(preserved2, orig2) {
		t.Fatalf("preserved2 = %q, want %q", preserved2, orig2)
	}
}

func TestRevpropSymlinkAncestorPreservesPermissionError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory search permissions")
	}
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "revprop-sym-perm")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	lockedDir := filepath.Join(dbDir, "revprops", "unreadable-shard")
	if err = os.MkdirAll(lockedDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(lockedDir): %v", err)
	}
	if err = os.WriteFile(filepath.Join(lockedDir, "0"), []byte("END\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(0): %v", err)
	}
	if err = os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatalf("Chmod(0000): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

	shard0 := filepath.Join(dbDir, "revprops", "0")
	if err = os.RemoveAll(shard0); err != nil {
		t.Fatalf("RemoveAll(shard0): %v", err)
	}
	if err = os.Symlink("unreadable-shard", shard0); err != nil {
		t.Fatalf("Symlink(shard0): %v", err)
	}

	_, rErr := fsys.RevisionProps(ctx, 0)
	if !errors.Is(rErr, os.ErrPermission) || errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionProps(symlinked unreadable shard) = %v, want os.ErrPermission without ErrFSCorrupt", rErr)
	}
}
