package fsfs

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestWasmLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := filepath.Join(dir, "lock")
	try := func() error {
		return withKeyedDBLock(t.Context(), key, dir, "lock", true, func() error { return nil })
	}
	err := withKeyedDBLock(t.Context(), key, dir, "lock", false, try)
	if !errors.Is(err, svn.ErrFSRepBeingWritten) {
		t.Fatalf("contended lock: %v", err)
	}
	if err := try(); err != nil {
		t.Fatal(err)
	}
}
