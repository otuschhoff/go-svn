package repos

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

// The messages are those of libsvn_repos/commit.c: out_of_date.
func TestCommitEditorOutOfDate(t *testing.T) {
	ctx := t.Context()
	r, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	commit := func(edit func(delta.DirEditor) error) error {
		editor, openErr := r.GetCommitEditor(ctx, CommitOptions{RepositoryURL: r.URL()})
		if openErr != nil {
			t.Fatal(openErr)
		}
		root, openErr := editor.OpenRoot(ctx, svn.InvalidRevnum)
		if openErr != nil {
			t.Fatal(openErr)
		}
		if editErr := edit(root); editErr != nil {
			_ = editor.AbortEdit(ctx)
			return editErr
		}
		return editor.CloseEdit(ctx)
	}
	if err = commit(func(root delta.DirEditor) error {
		if _, addErr := root.AddDirectory(ctx, "d", nil); addErr != nil {
			return addErr
		}
		_, addErr := root.AddFile(ctx, "f", nil)
		return addErr
	}); err != nil {
		t.Fatal(err)
	}
	for want, edit := range map[string]func(delta.DirEditor) error{
		"File '/f' is out of date":      func(root delta.DirEditor) error { return root.DeleteEntry(ctx, "f", 0) },
		"Directory '/d' is out of date": func(root delta.DirEditor) error { return root.DeleteEntry(ctx, "d", 0) },
		"'/none' is out of date":        func(root delta.DirEditor) error { return root.DeleteEntry(ctx, "none", 0) },
		"File '/f' is out of date ":     func(root delta.DirEditor) error { _, openErr := root.OpenFile(ctx, "f", 0); return openErr },
		"Directory '/d' is out of date ": func(root delta.DirEditor) error { // a copy over it
			_, addErr := root.AddDirectory(ctx, "d", &delta.CopySource{Path: r.URL() + "/d", Rev: 1})
			return addErr
		},
	} {
		err = commit(edit)
		code, _ := svn.ErrorCode(err)
		if code != svn.ErrFSTxnOutOfDate || err.Error() != svn.NewError(svn.ErrFSTxnOutOfDate, strings.TrimSpace(want)).Error() {
			t.Errorf("got %v, want %s", err, want)
		}
	}
}
