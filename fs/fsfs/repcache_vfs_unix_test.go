//go:build !gosvn_no_modernc && unix

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestRepCacheWALProbeRejectsIdleWriterFIFO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fifoPath := filepath.Join(canonDir, "rep-cache.db")
	if err = syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("mkfifo unsupported on temp fs: %v", err)
	}
	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// Keep an idle writer open on the FIFO: reading from an O_NONBLOCK fd via
	// Go's runtime poller would block forever if f.Stat().Mode().IsRegular()
	// were not checked prior to io.ReadFull.
	idleWriter, err := dbRoot.OpenFile("rep-cache.db", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open idle writer on FIFO: %v", err)
	}
	defer func() { _ = idleWriter.Close() }()

	dirInfo, err := os.Stat(canonDir)
	if err != nil {
		t.Fatalf("Stat(canonDir): %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, probeErr := hasWALRepCacheLocked(canonDir, dirInfo)
		done <- probeErr
	}()
	select {
	case probeErr := <-done:
		if !errors.Is(probeErr, svn.ErrFSCorrupt) {
			t.Fatalf("hasWALRepCacheLocked(idle-writer FIFO) = %v, want ErrFSCorrupt", probeErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hasWALRepCacheLocked hung on idle-writer FIFO")
	}

	// Also exercise verifyOpenedRepCacheHandle directly on a non-blocking read fd
	// opened after Lstat (the post-Lstat / pre-OpenFile replacement race window).
	fifoReadFD, err := dbRoot.OpenFile("rep-cache.db", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("OpenFile(FIFO O_NONBLOCK): %v", err)
	}
	if _, err = verifyOpenedRepCacheHandle(fifoReadFD, "rep-cache.db", nil); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("verifyOpenedRepCacheHandle(FIFO fd) = %v, want ErrFSCorrupt", err)
	}
}

func TestRepCacheVFSDeleteSyncDirUsesVerifiedRootDespiteDBFIFOSwap(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dbDir := filepath.Join(parent, "db")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	canonDir, err := filepath.EvalSymlinks(dbDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dirInfo, dbID, err := statRepCacheDirIdentity(canonDir)
	if err != nil {
		t.Fatalf("statRepCacheDirIdentity: %v", err)
	}
	inst, err := acquireRepoVFS(canonDir, dbID, dirInfo)
	if err != nil {
		t.Fatalf("acquireRepoVFS: %v", err)
	}
	defer func() { _ = releaseRepoVFS(inst) }()

	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if err = dbRoot.WriteFile("rep-cache.db-journal", []byte("journal"), 0o600); err != nil {
		t.Fatalf("WriteFile(journal): %v", err)
	}
	if err = inst.Delete(filepath.Join(canonDir, "rep-cache.db-journal"), true); err != nil {
		t.Fatalf("Delete(journal, syncDir=true): %v", err)
	}

	// Replace canonDir pathname with a writerless FIFO while dbRoot stays open:
	// syncRepCacheRootDir must fsync via the open dbRoot handle without blocking on canonDir.
	movedDir := filepath.Join(filepath.Dir(canonDir), "db-moved")
	if err = os.Rename(canonDir, movedDir); err != nil {
		t.Fatalf("Rename(canonDir): %v", err)
	}
	defer func() {
		_ = os.Remove(canonDir)
		_ = os.Rename(movedDir, canonDir)
	}()
	if err = syscall.Mkfifo(canonDir, 0o600); err != nil {
		t.Skipf("mkfifo unsupported on temp fs: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- syncRepCacheRootDir(dbRoot)
	}()
	select {
	case syncErr := <-done:
		if syncErr != nil {
			t.Fatalf("syncRepCacheRootDir with FIFO at pathname: %v", syncErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("syncRepCacheRootDir hung on FIFO planted at directory pathname")
	}
}
