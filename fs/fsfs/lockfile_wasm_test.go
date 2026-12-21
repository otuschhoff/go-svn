package fsfs

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestWasmLock(t *testing.T) {
	name := filepath.Join(t.TempDir(), "lock")
	try := func() error {
		return withKeyedLock(t.Context(), name, name, true, func() error { return nil })
	}
	err := withKeyedLock(t.Context(), name, name, false, try)
	if !errors.Is(err, svn.ErrFSRepBeingWritten) {
		t.Fatalf("contended lock: %v", err)
	}
	if err := try(); err != nil {
		t.Fatal(err)
	}
}
