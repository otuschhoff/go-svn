package repos

import (
	"path/filepath"
	"strings"
	"testing"

	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// TestDirentPreservesVerbatimAuthorWhitespace verifies that Repository.Dirent
// preserves leading/trailing whitespace in svn:author verbatim (matching
// Apache Subversion's svn_repos_stat in libsvn_repos/fs-wrap.c) so list/stat
// responses over ra_svn and ra_local match log/blame/update entry properties.
func TestDirentPreservesVerbatimAuthorWhitespace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/hello.txt", strings.NewReader("hi\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	const rawAuthor = "fixture\n"
	if err = repo.WithRevpropHooks(false, false).ChangeRevisionProp(ctx, 1, svnprops.Author, []byte(rawAuthor), nil, false); err != nil {
		t.Fatal(err)
	}

	revRoot, _, err := repo.Root(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	dirent, err := repo.Dirent(ctx, revRoot, "/hello.txt", svn.DirentAll)
	if err != nil {
		t.Fatal(err)
	}
	if dirent.LastAuthor != rawAuthor {
		t.Fatalf("Dirent.LastAuthor = %q, want verbatim %q", dirent.LastAuthor, rawAuthor)
	}
}
