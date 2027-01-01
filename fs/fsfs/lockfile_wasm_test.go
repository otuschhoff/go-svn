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
		return withKeyedDBLockPostUnlock(t.Context(), key, dir, "lock", true, nil, func() error { return nil })
	}
	err := withKeyedDBLockPostUnlock(t.Context(), key, dir, "lock", false, nil, try)
	if !errors.Is(err, svn.ErrFSRepBeingWritten) {
		t.Fatalf("contended lock: %v", err)
	}
	if err := try(); err != nil {
		t.Fatal(err)
	}
}
