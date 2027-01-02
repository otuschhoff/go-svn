//go:build linux

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLinuxProcFSUnavailableFallbackReadsAndPreservesFSetlk(t *testing.T) {
	// Not parallel: overrides procSelfFDPrefix to simulate a procfs-less chroot.
	ctx := t.Context()

	origPrefix := procSelfFDPrefix
	origFDDirs := processFDDirs
	procSelfFDPrefix = filepath.Join(t.TempDir(), "missing-proc", "self", "fd") + "/"
	processFDDirs = []string{
		filepath.Join(t.TempDir(), "missing-proc", "self", "fd"),
		filepath.Join(t.TempDir(), "missing-dev", "fd"),
	}
	defer func() {
		procSelfFDPrefix = origPrefix
		processFDDirs = origFDDirs
	}()

	repoDir := filepath.Join(t.TempDir(), "linux-no-procfs")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	youngest, err := fsys.YoungestRevision(ctx)
	if err != nil || youngest != 0 {
		t.Fatalf("YoungestRevision without procfs = (%d, %v), want (0, nil)", youngest, err)
	}
	root, err := fsys.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatalf("RevisionRoot(0) without procfs: %v", err)
	}
	entries, err := root.DirEntries(ctx, "/")
	if err != nil || len(entries) != 0 {
		t.Fatalf("DirEntries(/) without procfs = (%v, %v), want empty", entries, err)
	}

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
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(hardlink -> write-lock without procfs) = %v, want ErrFSCorrupt", err)
	}
	assertChildRawFSetlkStillHeld(t, wlPath)
}
