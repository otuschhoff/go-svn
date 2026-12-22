package wc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMergeMarkerCollisionAndCleanup(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	info := &Info{Path: filepath.Join(db.RootPath(), "file"), Kind: svn.NodeFile}
	marker := info.Path + ".mine"
	if err := os.WriteFile(marker, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force the second marker to fail after the first picked a collision suffix.
	err := db.recordMergeMarkers(t.Context(), info, ConflictVersion{}, ConflictVersion{}, "text",
		[]string{"file.mine", "missing/child"}, [][]byte{[]byte("mine"), nil})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("create marker: %v", err)
	}
	if got := testutil.ReadFile(t, marker); string(got) != "existing" {
		t.Fatalf("existing marker changed to %q", got)
	}
	if _, statErr := os.Lstat(marker + ".1"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temporary marker was not removed: %v", statErr)
	}
}
