//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMetadataSpecialFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Writerless FIFO at top-level "format" must not block open(2) and must
	// fail with ErrBadVersionFileFormat ("is not a regular file").
	fifoFormatRepo := filepath.Join(t.TempDir(), "ff")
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
	repoDir := filepath.Join(t.TempDir(), "fc")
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

	// 3. Unix domain socket (where open(2) fails with EOPNOTSUPP/ENXIO before
	// returning a descriptor) at "format" and symlinked at "db/current" must
	// report ErrBadVersionFileFormat and ErrFSCorrupt ("not a regular file").
	sockDir := filepath.Join(t.TempDir(), "s")
	if err = os.MkdirAll(sockDir, 0o750); err != nil {
		t.Fatal(err)
	}
	sockFormatPath := filepath.Join(sockDir, "format")
	ln, err := net.Listen("unix", sockFormatPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, sockOpenErr := Open(ctx, sockDir)
	if !errors.Is(sockOpenErr, svn.ErrBadVersionFileFormat) || !strings.Contains(sockOpenErr.Error(), "is not a regular file") {
		t.Fatalf("Open(Unix socket at format) = %v, want ErrBadVersionFileFormat not a regular file", sockOpenErr)
	}

	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(sockFormatPath, currentPath); err != nil {
		t.Fatal(err)
	}
	_, sockCurErr := fsys.YoungestRevision(ctx)
	if !errors.Is(sockCurErr, svn.ErrFSCorrupt) || !strings.Contains(sockCurErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(Unix socket symlink at db/current) = %v, want ErrFSCorrupt not a regular file", sockCurErr)
	}

	// Unix socket symlinked into a ".."-named directory ("r..b/format") must
	// also report ErrBadVersionFileFormat ("not a regular file").
	dotsSockRepo := filepath.Join(t.TempDir(), "r..b")
	if err = os.MkdirAll(dotsSockRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(sockFormatPath, filepath.Join(dotsSockRepo, "format")); err != nil {
		t.Fatal(err)
	}
	_, dotsSockErr := Open(ctx, dotsSockRepo)
	if !errors.Is(dotsSockErr, svn.ErrBadVersionFileFormat) || !strings.Contains(dotsSockErr.Error(), "is not a regular file") {
		t.Fatalf("Open(Unix socket symlink in r..b/format) = %v, want ErrBadVersionFileFormat not a regular file", dotsSockErr)
	}
}
