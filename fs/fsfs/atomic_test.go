//go:build !windows

// Package fsfs implements Subversion’s filesystem-backed repository format.
package fsfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicReplacementMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file")
	for _, write := range []func() error{
		func() error { return writeHashAtomic(p, nil) },
		func() error { return writeFileAtomic(p, nil, 0o666) },
	} {
		if err := os.WriteFile(p, nil, 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
		if err := write(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Errorf("mode: %v", info.Mode())
		}
	}
}
