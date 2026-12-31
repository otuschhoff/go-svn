//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMetadataWriterlessFIFONonblockingConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Writerless FIFO at top-level "format" must not block open(2) and must
	// fail with ErrBadVersionFileFormat ("is not a regular file").
	fifoFormatRepo := filepath.Join(t.TempDir(), "fifo-format")
	if err := os.MkdirAll(fifoFormatRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(fifoFormatRepo, "format"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, openErr := Open(ctx, fifoFormatRepo)
	if !errors.Is(openErr, svn.ErrBadVersionFileFormat) || !strings.Contains(openErr.Error(), "is not a regular file") {
		t.Fatalf("Open(writerless FIFO at format) = %v, want ErrBadVersionFileFormat not a regular file", openErr)
	}

	// 2. Writerless FIFO at db/current must not block open(2) and must fail
	// with ErrFSCorrupt ("is not a regular file").
	repoDir := filepath.Join(t.TempDir(), "fifo-current")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	currentPath := filepath.Join(repoDir, "db", "current")
	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mkfifo(currentPath, 0o600); err != nil {
		t.Fatal(err)
	}
	_, curErr := fsys.YoungestRevision(ctx)
	if !errors.Is(curErr, svn.ErrFSCorrupt) || !strings.Contains(curErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(writerless FIFO at db/current) = %v, want ErrFSCorrupt not a regular file", curErr)
	}
}
