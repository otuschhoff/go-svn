package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

type shallowUpdateSession struct {
	ra.Session
	cancel      context.CancelFunc
	anchor, rel string
}

func (s *shallowUpdateSession) GetDir(ctx context.Context, rel string, _ svn.Revnum, _ svn.DirentFields) ([]svn.Dirent, svn.Revnum, svn.Props, error) {
	s.anchor, s.rel = s.URL(), rel
	s.cancel()
	return nil, svn.InvalidRevnum, nil, ctx.Err()
}

func (s *shallowUpdateSession) Reparent(ctx context.Context, url string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Session.Reparent(ctx, url)
}

func TestUpdateShallowCancellationRestoresAnchor(t *testing.T) {
	t.Parallel()
	const url = "memory://shallow"
	repo := inmem.NewRepository(url, "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"dir": inmem.Directory(map[string]*inmem.Node{"child": inmem.Directory(nil)}),
	})})
	session, err := repo.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	root := t.TempDir()
	db, err := Checkout(t.Context(), session, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrapped := &shallowUpdateSession{Session: session, cancel: cancel}
	rev, err := db.Update(ctx, wrapped, filepath.Join(root, "dir", "child"), 1, UpdateOptions{Depth: svn.DepthFiles})
	if rev != svn.InvalidRevnum || !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("update = %v, %v; want invalid revision and direct cancellation", rev, err)
	}
	if wrapped.anchor != url+"/dir" || wrapped.rel != "child" || session.URL() != url {
		t.Fatalf("GetDir(%q, %q), restored to %q", wrapped.anchor, wrapped.rel, session.URL())
	}
}

func TestUpdateSkipsAddedParent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	parent := filepath.Join(db.RootPath(), "added")
	if err := os.Mkdir(parent, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, parent, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "child")
	var events []notify.Notify
	rev, err := db.Update(ctx, failingReporterSession{}, target, 1, UpdateOptions{Notify: func(n notify.Notify) { events = append(events, n) }})
	if err != nil || rev != svn.InvalidRevnum || len(events) != 1 || events[0].Action != notify.ActionSkip || events[0].SkipReason != "Has no versioned parent" || events[0].Path != target {
		t.Fatalf("update = %v, %v; events = %+v", rev, err, events)
	}
}
