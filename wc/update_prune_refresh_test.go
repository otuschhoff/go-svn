package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestPruneDepthRollbackAndNotifications(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://prune", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"dir":       inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte("data"))}),
		"dir-other": inmem.File(nil),
	})})
	session, err := repo.Open("memory://prune")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	root := t.TempDir()
	db, err := Checkout(ctx, session, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if _, err = db.sql.ExecContext(ctx, `CREATE TRIGGER block_prune BEFORE DELETE ON NODES
		WHEN OLD.local_relpath='dir/child' BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	record := func(n notify.Notify) {
		if n.Action != notify.ActionUpdateDelete {
			t.Fatalf("unexpected notification: %+v", n)
		}
		deleted = append(deleted, n.Path)
	}
	err = db.pruneDepth(ctx, "", svn.DepthEmpty, nil, record)
	if err == nil || !strings.Contains(err.Error(), "dir/child") || !strings.Contains(err.Error(), "blocked") || len(deleted) != 0 {
		t.Fatalf("prune error = %v, deleted = %v", err, deleted)
	}
	dir := filepath.Join(root, "dir")
	if _, err = db.Info(ctx, dir); err != nil {
		t.Fatalf("parent not rolled back: %v", err)
	}
	if got := string(testutil.ReadFile(t, filepath.Join(dir, "child"))); got != "data" {
		t.Fatalf("child after rollback = %q", got)
	}
	if _, err = db.sql.ExecContext(ctx, "DROP TRIGGER block_prune"); err != nil {
		t.Fatal(err)
	}
	if err = db.pruneDepth(ctx, "", svn.DepthEmpty, nil, record); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, []string{dir, filepath.Join(root, "dir-other")}) {
		t.Fatalf("top-level deletions = %v", deleted)
	}
}

func TestPruneDepthKeepsUnknownContent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	dir := filepath.Join(db.RootPath(), "dir")
	if err := os.Mkdir(dir, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, dir, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "unversioned")
	if err := os.WriteFile(keep, []byte("keep"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	err := db.pruneDepth(ctx, "", svn.DepthEmpty, nil, nil)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !strings.Contains(err.Error(), "remove pruned working copy path") {
		t.Fatalf("prune error = %v, want contextual path error", err)
	}
	if _, err = db.Info(ctx, dir); err != nil {
		t.Fatalf("directory not rolled back: %v", err)
	}
	if got := string(testutil.ReadFile(t, keep)); got != "keep" {
		t.Fatalf("unversioned content = %q", got)
	}
}

type inheritedFailureSession struct {
	ra.Session
	requested string
}

func (s *inheritedFailureSession) GetInheritedProps(context.Context, string, svn.Revnum) ([]ra.InheritedProps, error) {
	s.requested = s.URL()
	return nil, svn.ErrFSNotFound
}

func TestRefreshInheritedRestoresSessionOnFailure(t *testing.T) {
	t.Parallel()
	const url = "memory://inherited"
	repo := inmem.NewRepository(url, "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"trunk": inmem.Directory(nil)})})
	session, err := repo.Open(url + "/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	ctx := t.Context()
	db, err := Checkout(ctx, session, t.TempDir(), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if err = session.Reparent(ctx, url); err != nil {
		t.Fatal(err)
	}
	wrapped := &inheritedFailureSession{Session: session}
	err = db.refreshInherited(ctx, wrapped, "", 1, svn.DepthEmpty)
	if !errors.Is(err, svn.ErrFSNotFound) || errors.Unwrap(err) != nil || wrapped.requested != url+"/trunk" || session.URL() != url {
		t.Fatalf("refresh error = %v, requested %q, restored to %q", err, wrapped.requested, session.URL())
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = db.refreshInherited(canceled, wrapped, "", 1, svn.DepthEmpty); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled query = %v", err)
	}
}
