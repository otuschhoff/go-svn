//go:build windows || js || wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestLstatRegularPermViaOpenRootRejectsAncestorSwapBetweenLstatAndOpenRoot(t *testing.T) {
	t.Parallel()

	dbDir := filepath.Join(t.TempDir(), "db")
	origShard := filepath.Join(dbDir, "revs", "0")
	decoyShard := filepath.Join(dbDir, "revs", "decoy-shard")
	movedShard := filepath.Join(dbDir, "revs", "0-orig")
	if err := os.MkdirAll(origShard, 0o750); err != nil {
		t.Fatalf("MkdirAll(origShard): %v", err)
	}
	if err := os.MkdirAll(decoyShard, 0o750); err != nil {
		t.Fatalf("MkdirAll(decoyShard): %v", err)
	}
	if err := os.WriteFile(filepath.Join(origShard, "0"), []byte("orig"), 0o444); err != nil {
		t.Fatalf("WriteFile(origShard/0): %v", err)
	}
	if err := os.WriteFile(filepath.Join(decoyShard, "0"), []byte("decoy"), 0o666); err != nil {
		t.Fatalf("WriteFile(decoyShard/0): %v", err)
	}

	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot(dbDir): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// Swap revs/0 for a symlink to decoy-shard (or rename decoy-shard into place
	// when unprivileged symlink creation is disabled) right between Lstat and OpenRoot.
	swapped := false
	_, permErr := lstatRegularPermViaOpenRoot(dbRoot, filepath.Join("revs", "0", "0"), "previous revision is not a regular file", func(seg string) {
		if seg != "0" || swapped {
			return
		}
		if rErr := os.Rename(origShard, movedShard); rErr != nil {
			t.Errorf("Rename(origShard -> movedShard): %v", rErr)
			return
		}
		if sErr := os.Symlink("decoy-shard", origShard); sErr != nil {
			if rErr := os.Rename(decoyShard, origShard); rErr != nil {
				t.Errorf("fallback Rename(decoyShard -> origShard): %v", rErr)
				return
			}
		}
		swapped = true
	})
	if !swapped {
		t.Fatal("expected beforeOpen hook to swap revs/0")
	}
	if !errors.Is(permErr, svn.ErrFSCorrupt) {
		t.Fatalf("lstatRegularPermViaOpenRoot(swapped ancestor) = %v, want ErrFSCorrupt", permErr)
	}
}
