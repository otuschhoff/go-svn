package repos

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitAuthz(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{Format: 8})
	check(err)
	check(commitHookFile(repo, nil))
	type request struct {
		path             string
		write, recursive bool
	}
	var calls []request
	var denied request
	var failure error
	opts := CommitOptions{RepositoryURL: repo.URL(), Authz: func(_ context.Context, path string, write, recursive bool) (bool, error) {
		r := request{path, write, recursive}
		calls = append(calls, r)
		return r != denied, failure
	}}
	expect := func(want ...request) {
		t.Helper()
		if !slices.Equal(calls, want) {
			t.Fatalf("checks %+v, want %+v", calls, want)
		}
		calls = nil
	}
	global := request{"", true, false}
	parent := request{"/", true, false}
	denied = global
	if _, getCommitEditorErr := repo.GetCommitEditor(ctx, opts); !errors.Is(getCommitEditorErr, svn.ErrAuthzUnwritable) {
		t.Fatalf("global: %v", getCommitEditorErr)
	}
	expect(global)
	denied = request{}
	ed, err := repo.GetCommitEditor(ctx, opts)
	check(err)
	defer func() {
		if abortErr := ed.AbortEdit(ctx); abortErr != nil {
			t.Errorf("abort edit: %v", abortErr)
		}
	}()
	root, err := ed.OpenRoot(ctx, 1)
	check(err)
	expect(global)
	file, err := root.OpenFile(ctx, "file", 1)
	check(err)
	check(file.ChangeProp(ctx, "test:p", []byte("value")))
	handler, err := file.ApplyTextDelta(ctx, nil)
	check(err)
	check(handler.Close())
	check(file.Close(ctx, nil))
	expect(request{"/file", false, false}, request{"/file", true, false})
	dir, err := root.AddDirectory(ctx, "dir", nil)
	check(err)
	check(dir.ChangeProp(ctx, "test:p", []byte("value")))
	check(dir.Close(ctx))
	expect(request{"/dir", true, false}, parent)
	check(root.DeleteEntry(ctx, "dir", svn.InvalidRevnum))
	expect(request{"/dir", true, true}, parent)
	denied = request{"/", false, true}
	src := &delta.CopySource{Path: repo.URL(), Rev: 1}
	if _, err := root.AddDirectory(ctx, "copy", src); !errors.Is(err, svn.ErrAuthzUnreadable) {
		t.Fatalf("copy: %v", err)
	}
	expect(request{"/copy", true, true}, parent, denied)
	if _, err := root.AddFile(ctx, "copy", src); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("directory via AddFile: %v", err)
	}
	expect(request{"/copy", true, false}, parent, request{"/", false, false})
	denied = request{"/file", false, false}
	if _, err := root.AddDirectory(ctx, "copy", src); !errors.Is(err, svn.ErrAuthzUnreadable) {
		t.Fatalf("root copy with unreadable child: %v", err)
	}
	expect(request{"/copy", true, true}, parent, request{"/", false, true}, denied)
	denied = parent
	if _, err := root.AddFile(ctx, "new", nil); !errors.Is(err, svn.ErrAuthzUnwritable) {
		t.Fatalf("parent: %v", err)
	}
	expect(request{"/new", true, false}, parent)
	failure = errors.New("authz failed")
	if err := root.ChangeProp(ctx, "test:p", nil); !errors.Is(err, failure) {
		t.Fatalf("callback error: %v", err)
	}
	expect(parent)
}
