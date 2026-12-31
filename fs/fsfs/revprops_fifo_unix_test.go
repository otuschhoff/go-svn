//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func assertNonBlockingFIFOError(t *testing.T, fifoPath, opName string, wantCode svn.Code, fn func() error) {
	t.Helper()
	done := make(chan struct{})
	var err error
	go func() {
		err = fn()
		close(done)
	}()
	select {
	case <-done:
		if !errors.Is(err, wantCode) {
			t.Fatalf("%s on writerless FIFO = %v, want %v", opName, err, wantCode)
		}
		if wantCode != svn.ErrFSCorruptRevpropManifest && !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("%s error = %q, want 'not a regular file'", opName, err.Error())
		}
		if wantCode == svn.ErrFSCorruptRevpropManifest && !strings.Contains(err.Error(), "invalid revprop manifest file") {
			t.Fatalf("%s error = %q, want 'invalid revprop manifest file'", opName, err.Error())
		}
	case <-time.After(3 * time.Second):
		// Unblock any hung open(O_RDONLY) before failing the test so no goroutine leaks.
		if f, oErr := os.OpenFile(fifoPath, os.O_RDWR, 0); oErr == nil { //nolint:gosec // test temp FIFO cleanup
			_ = f.Close()
		}
		<-done
		t.Fatalf("%s hung on writerless FIFO %s", opName, fifoPath)
	}
}

func TestRevpropsRejectWriterlessFIFOsWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "fifo-revprops")
	fsys := createPackedShardRepo(t, repoDir, NewCache(DefaultCacheConfig()))
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")

	// 1. Writerless FIFO at loose revprop (db/revprops/0/0) for both RevisionProps and ChangeRevisionProp.
	r0Rel := filepath.Join("revprops", "0", "0")
	r0Full := filepath.Join(dbDir, r0Rel)
	savedR0 := mustReadInRootW12(t, dbDir, r0Rel)
	if err := os.Chmod(r0Full, 0o600); err != nil {
		t.Fatalf("Chmod(r0): %v", err)
	}
	if err := os.Remove(r0Full); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if mkErr := unix.Mkfifo(r0Full, 0o600); mkErr != nil {
		t.Skipf("mkfifo unsupported on temp filesystem: %v", mkErr)
	}
	assertNonBlockingFIFOError(t, r0Full, "RevisionProps(loose FIFO)", svn.ErrFSCorrupt, func() error {
		_, err := fsys.RevisionProps(ctx, 0)
		return err
	})
	assertNonBlockingFIFOError(t, r0Full, "ChangeRevisionProp(loose FIFO)", svn.ErrFSCorrupt, func() error {
		return fsys.ChangeRevisionProp(ctx, 0, "svn:log", []byte("x"), nil, true)
	})
	if err := os.Remove(r0Full); err != nil {
		t.Fatalf("Remove(r0 FIFO): %v", err)
	}
	mustWriteInRootW12(t, dbDir, r0Rel, savedR0, 0o600)

	// 2. Writerless FIFO at packed revprop chunk (db/revprops/0.pack/1.0) for both RevisionProps and ChangeRevisionProp.
	packRel := filepath.Join("revprops", "0.pack", "1.0")
	packFull := filepath.Join(dbDir, packRel)
	savedPack := mustReadInRootW12(t, dbDir, packRel)
	if err := os.Remove(packFull); err != nil {
		t.Fatalf("Remove(1.0): %v", err)
	}
	if err := unix.Mkfifo(packFull, 0o600); err != nil {
		t.Fatalf("Mkfifo(1.0): %v", err)
	}
	assertNonBlockingFIFOError(t, packFull, "RevisionProps(packed FIFO)", svn.ErrFSPackedRevpropReadFailure, func() error {
		_, err := fsys.RevisionProps(ctx, 1)
		return err
	})
	assertNonBlockingFIFOError(t, packFull, "ChangeRevisionProp(packed FIFO)", svn.ErrFSPackedRevpropReadFailure, func() error {
		return fsys.ChangeRevisionProp(ctx, 1, "svn:log", []byte("x"), nil, true)
	})
	if err := os.Remove(packFull); err != nil {
		t.Fatalf("Remove(1.0 FIFO): %v", err)
	}
	mustWriteInRootW12(t, dbDir, packRel, savedPack, 0o600)

	// 3. Writerless FIFO at packed revprop manifest (db/revprops/0.pack/manifest) for both RevisionProps and ChangeRevisionProp.
	manifestRel := filepath.Join("revprops", "0.pack", "manifest")
	manifestFull := filepath.Join(dbDir, manifestRel)
	savedManifest := mustReadInRootW12(t, dbDir, manifestRel)
	if err := os.Remove(manifestFull); err != nil {
		t.Fatalf("Remove(manifest): %v", err)
	}
	if err := unix.Mkfifo(manifestFull, 0o600); err != nil {
		t.Fatalf("Mkfifo(manifest): %v", err)
	}
	assertNonBlockingFIFOError(t, manifestFull, "RevisionProps(manifest FIFO)", svn.ErrFSCorruptRevpropManifest, func() error {
		_, err := fsys.RevisionProps(ctx, 1)
		return err
	})
	assertNonBlockingFIFOError(t, manifestFull, "ChangeRevisionProp(manifest FIFO)", svn.ErrFSCorruptRevpropManifest, func() error {
		return fsys.ChangeRevisionProp(ctx, 1, "svn:log", []byte("x"), nil, true)
	})
	if err := os.Remove(manifestFull); err != nil {
		t.Fatalf("Remove(manifest FIFO): %v", err)
	}
	mustWriteInRootW12(t, dbDir, manifestRel, savedManifest, 0o600)

	// 4. Relative symlink inside <repo>/db pointing through an unreadable directory
	// preserves errors.Is(err, os.ErrPermission) on both RevisionProps and ChangeRevisionProp.
	if os.Geteuid() == 0 {
		return
	}
	lockedSub := filepath.Join(dbDir, "revprops", "locked-sub")
	if err := os.MkdirAll(lockedSub, 0o700); err != nil {
		t.Fatalf("MkdirAll(lockedSub): %v", err)
	}
	mustWriteInRootW12(t, lockedSub, "target", savedR0, 0o600)
	if err := os.Chmod(lockedSub, 0o000); err != nil {
		t.Fatalf("Chmod(0000): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedSub, 0o700) })

	if err := os.Remove(r0Full); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "locked-sub", "target"), r0Full); err != nil {
		t.Fatalf("Symlink(relative r0): %v", err)
	}
	if _, err := fsys.RevisionProps(ctx, 0); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RevisionProps(unreadable relative symlink) = %v, want os.ErrPermission", err)
	}
	if err := fsys.ChangeRevisionProp(ctx, 0, "svn:log", []byte("x"), nil, true); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("ChangeRevisionProp(unreadable relative symlink) = %v, want os.ErrPermission", err)
	}
}
