//go:build unix

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenRejectsMetadataAndFSFSConfFIFOsAndCharDevices(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, relTarget := range []string{"db/fs-type", "db/format", "db/fsfs.conf"} {
		t.Run(relTarget, func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo")
			created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			testutil.Close(t, created)

			full := filepath.Join(repoDir, filepath.FromSlash(relTarget))
			_ = os.Remove(full)
			if err = syscall.Mkfifo(full, 0o600); err != nil {
				t.Skipf("mkfifo unsupported on temp fs: %v", err)
			}

			done := make(chan error, 1)
			go func() {
				f, openErr := Open(ctx, repoDir)
				if f != nil {
					_ = f.Close()
				}
				done <- openErr
			}()
			select {
			case openErr := <-done:
				if !errors.Is(openErr, svn.ErrFSCorrupt) || !strings.Contains(openErr.Error(), "not a regular file") {
					t.Fatalf("Open(FIFO at %s) = %v, want ErrFSCorrupt not a regular file", relTarget, openErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("Open hung on writerless FIFO at %s", relTarget)
			}

			// Symlink to /dev/zero must also fail upfront as non-regular without reading 64 KiB / 1 MiB.
			_ = os.Remove(full)
			if err = os.Symlink("/dev/zero", full); err != nil {
				t.Fatalf("Symlink(/dev/zero -> %s): %v", relTarget, err)
			}
			_, devErr := Open(ctx, repoDir)
			if !errors.Is(devErr, svn.ErrFSCorrupt) || !strings.Contains(devErr.Error(), "not a regular file") {
				t.Fatalf("Open(/dev/zero at %s) = %v, want ErrFSCorrupt not a regular file", relTarget, devErr)
			}
		})
	}
}
