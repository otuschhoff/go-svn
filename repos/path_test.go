package repos

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestRejectBackpaths(t *testing.T) {
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "r"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ed, err := repo.GetCommitEditor(ctx, CommitOptions{BasePath: "/base"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if abortErr := ed.AbortEdit(ctx); abortErr != nil {
			t.Errorf("abort edit: %v", abortErr)
		}
	}()
	root, err := ed.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	bad := "../outside"
	_, add := root.AddFile(ctx, bad, nil)
	_, open := root.OpenFile(ctx, bad, 0)
	_, addDir := root.AddDirectory(ctx, bad, nil)
	_, openDir := root.OpenDirectory(ctx, bad, 0)
	for op, err := range map[string]error{
		"add": add, "open": open, "addDir": addDir, "openDir": openDir,
		"delete": root.DeleteEntry(ctx, bad, 0),
		"lock":   repo.LockMany(ctx, "base", map[string]svn.Revnum{bad: 0}, "user", "", false, nil),
		"unlock": repo.UnlockMany(ctx, "base", map[string]string{bad: ""}, true, nil),
	} {
		if !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("%s: %v", op, err)
		}
	}
}
