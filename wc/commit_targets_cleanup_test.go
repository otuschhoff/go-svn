package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitTargetsCanceledLogReleasesSecondary(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const url = "memory://cancel-log"
	repo := inmem.NewRepository(url, "cancel-log-uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"f": inmem.File([]byte("base"))})})
	session, err := repo.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	primary, err := Checkout(ctx, session, filepath.Join(t.TempDir(), "primary"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, primary)
	secondary, err := Checkout(ctx, session, filepath.Join(t.TempDir(), "secondary"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, secondary)
	if err = os.WriteFile(filepath.Join(secondary.wcRoot, "f"), []byte("changed"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("log canceled")
	_, err = primary.CommitTargets(ctx, session, []string{primary.wcRoot, secondary.wcRoot, secondary.wcRoot}, CommitOptions{
		Depth: svn.DepthInfinity,
		LogMessage: func() (string, error) {
			cancel()
			return "", stop
		},
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct callback error, got %v", err)
	}
	files, err := filepath.Glob(filepath.Join(secondary.wcRoot, ".svn", "tmp", "commit-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("staged files after cancellation: %v, %v", files, err)
	}
	lock, err := secondary.AcquireLock(t.Context(), secondary.wcRoot, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
}
