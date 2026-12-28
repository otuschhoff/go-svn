package repos_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestReport(t *testing.T) {
	ctx := t.Context()
	repo := historyRepo(t)
	const deep = svn.DepthInfinity
	begin := func(t *testing.T, tree *delta.TreeBuilder, rev svn.Revnum, base, target, dest string, depth svn.Depth) *repos.Report {
		t.Helper()
		r, err := repo.BeginReport(ctx, rev, base, target, dest, tree, true, depth, false, false, nil)
		mustHistory(t, err)
		return r
	}
	checkout := func(t *testing.T, rev svn.Revnum, base string) *delta.TreeNode {
		t.Helper()
		tree := delta.NewTreeBuilder()
		r := begin(t, tree, rev, base, "", "", deep)
		mustHistory(t, r.SetPath(ctx, "", rev, deep, true, ""))
		mustHistory(t, r.FinishReport(ctx))
		return tree.Root()
	}
	t.Run("shared_rep_revert", func(t *testing.T) {
		store, err := fs.Open(ctx, repo.Path())
		mustHistory(t, err)
		txn, err := store.BeginTxn(ctx, 6)
		mustHistory(t, err)
		root, err := txn.Root(ctx)
		mustHistory(t, err)
		// Restore r2's bytes, but the working copy still needs r7's metadata.
		mustHistory(t, root.ApplyText(ctx, "/copy/f", strings.NewReader("2")))
		_, err = txn.Commit(ctx, nil, false)
		mustHistory(t, err)
		wc := checkout(t, 2, "/old")
		r := begin(t, delta.NewTreeBuilderFrom(wc), 7, "/old", "", "/copy", deep)
		mustHistory(t, r.SetPath(ctx, "", 2, deep, false, ""))
		mustHistory(t, r.FinishReport(ctx))
		if got := string(wc.Children["f"].Props["svn:entry:committed-rev"]); got != "7" {
			t.Fatalf("committed revision = %q, want 7", got)
		}
	})
	t.Run("start_empty", func(t *testing.T) {
		root := checkout(t, 3, "/")
		file := root.Children["old"].Children["f"]
		if string(file.Content) != "3" || string(file.Props["svn:entry:committed-rev"]) != "3" || len(file.Props["svn:entry:uuid"]) == 0 {
			t.Fatalf("file: %+v", file)
		}
	})
	for _, tc := range []struct {
		name          string
		wc, requested svn.Depth
		dirs, files   bool
	}{
		{"deepen", svn.DepthEmpty, deep, true, true},
		{"immediates", svn.DepthEmpty, svn.DepthImmediates, true, false},
		{"ambient", svn.DepthEmpty, svn.DepthUnknown, false, false},
		{"files", svn.DepthEmpty, svn.DepthFiles, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := delta.NewTreeBuilder()
			r := begin(t, tree, 3, "/", "", "", tc.requested)
			mustHistory(t, r.SetPath(ctx, "", 3, tc.wc, false, ""))
			mustHistory(t, r.FinishReport(ctx))
			dir := tree.Root().Children["old"]
			if (dir != nil) != tc.dirs || (dir != nil && dir.Children["f"] != nil) != tc.files {
				t.Fatalf("old: %+v", dir)
			}
		})
	}
	t.Run("link_path", func(t *testing.T) {
		root := checkout(t, 2, "/old")
		root.Children["linked"] = root.Children["f"]
		delete(root.Children, "f")
		r := begin(t, delta.NewTreeBuilderFrom(root), 3, "/other", "", "", deep)
		mustHistory(t, r.SetPath(ctx, "", 2, deep, false, ""))
		mustHistory(t, r.LinkPath(ctx, "linked", "/old/f", 2, deep, false, ""))
		mustHistory(t, r.FinishReport(ctx))
		if got := string(root.Children["linked"].Content); got != "3" {
			t.Fatalf("linked file: %q", got)
		}
	})
	for _, target := range []string{"", "f"} {
		t.Run("delete_path_"+target, func(t *testing.T) {
			tree := delta.NewTreeBuilder()
			r := begin(t, tree, 3, "/old", target, "", deep)
			mustHistory(t, r.SetPath(ctx, "", 3, deep, false, ""))
			missing := "f"
			if target != "" {
				missing = ""
			}
			mustHistory(t, r.DeletePath(ctx, missing))
			mustHistory(t, r.FinishReport(ctx))
			if got := string(tree.Root().Children["f"].Content); got != "3" {
				t.Fatalf("restored: %q", got)
			}
		})
	}
	t.Run("deleted_target", func(t *testing.T) {
		root := checkout(t, 4, "/")
		r := begin(t, delta.NewTreeBuilderFrom(root), 5, "/", "old", "", deep)
		mustHistory(t, r.SetPath(ctx, "", 4, deep, false, ""))
		mustHistory(t, r.FinishReport(ctx))
		if root.Children["old"] != nil || root.Children["copy"] == nil {
			t.Fatalf("children: %v", root.Children)
		}
	})
	for dest, want := range map[string]string{"": "6", "/copy/f": "3"} {
		t.Run("file_target"+dest, func(t *testing.T) {
			root := checkout(t, 2, "/old")
			r := begin(t, delta.NewTreeBuilderFrom(root), 6, "/old", "f", dest, deep)
			mustHistory(t, r.SetPath(ctx, "", 2, deep, false, ""))
			mustHistory(t, r.FinishReport(ctx))
			if got := string(root.Children["f"].Content); got != want {
				t.Fatalf("updated: %q, want %q", got, want)
			}
		})
	}
	t.Run("lock_tokens", func(t *testing.T) {
		const key = "svn:entry:lock-token"
		lock, err := repo.Lock(ctx, "/old/f", "opaquelocktoken:current", "owner", "", time.Time{}, false)
		mustHistory(t, err)
		for _, token := range []string{lock.Token, "opaquelocktoken:stale"} {
			root := checkout(t, 6, "/old")
			f := root.Children["f"]
			f.Props[key] = []byte(token)
			r := begin(t, delta.NewTreeBuilderFrom(root), 6, "/old", "", "", deep)
			mustHistory(t, r.SetPath(ctx, "", 6, deep, false, ""))
			mustHistory(t, r.SetPath(ctx, "f", 6, deep, false, token))
			mustHistory(t, r.FinishReport(ctx))
			if _, ok := f.Props[key]; ok != (token == lock.Token) {
				t.Errorf("reported %q, retained %q", token, f.Props[key])
			}
		}
	})
	t.Run("invalid_report", func(t *testing.T) {
		r := begin(t, delta.NewTreeBuilder(), 3, "/", "", "", deep)
		if err := r.FinishReport(ctx); !errors.Is(err, svn.ErrReposBadRevisionReport) {
			t.Fatal(err)
		}
		r = begin(t, delta.NewTreeBuilder(), 3, "/", "", "", deep)
		if err := r.LinkPath(ctx, "f", "/old/f", 3, svn.DepthExclude, false, ""); !errors.Is(err, svn.ErrReposBadArgs) {
			t.Fatal(err)
		}
		if err := r.LinkPath(ctx, "f", "/old/f", svn.InvalidRevnum, deep, false, ""); !errors.Is(err, svn.ErrReposBadRevisionReport) {
			t.Fatalf("invalid link rev: got %v, want ErrReposBadRevisionReport", err)
		}
		if err := r.LinkPath(ctx, "f", "/old/../f", 3, deep, false, ""); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("backpath link: got %v, want ErrFSPathSyntax", err)
		}
		if _, err := repo.BeginReport(ctx, 3, "/", "old/f", "", delta.NewTreeBuilder(), true, deep, false, false, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("multi-segment target: got %v, want ErrFSPathSyntax", err)
		}
		if _, err := repo.BeginReport(ctx, 3, "/old/../other", "", "", delta.NewTreeBuilder(), true, deep, false, false, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("backpath fsBase: got %v, want ErrFSPathSyntax", err)
		}
		mustHistory(t, r.AbortReport(ctx))
		if err := r.FinishReport(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatal(err)
		}

		// subversion/libsvn_repos/reporter.c:1395-1402: exact E160005 wire wording
		// when updating/diffing a directory at a revision where it does not exist,
		// or when fsBase points at a file rather than a directory.
		missingRoot := begin(t, delta.NewTreeBuilder(), 0, "/old", "", "", deep)
		mustHistory(t, missingRoot.SetPath(ctx, "", 3, deep, false, ""))
		err := missingRoot.FinishReport(ctx)
		if !errors.Is(err, svn.ErrFSPathSyntax) || err == nil || !strings.Contains(err.Error(), "Target path '/old' does not exist") {
			t.Fatalf("missing root target err = %v, want E160005 containing \"Target path '/old' does not exist\"", err)
		}

		fileAsRoot := begin(t, delta.NewTreeBuilder(), 3, "/old/f", "", "", deep)
		mustHistory(t, fileAsRoot.SetPath(ctx, "", 3, deep, false, ""))
		err = fileAsRoot.FinishReport(ctx)
		if !errors.Is(err, svn.ErrFSPathSyntax) || err == nil || !strings.Contains(err.Error(), "Cannot replace a directory from within") {
			t.Fatalf("file as root target err = %v, want E160005 containing \"Cannot replace a directory from within\"", err)
		}
	})
}

func TestReportAuthz(t *testing.T) {
	ctx := t.Context()
	repo := historyRepo(t)
	store, err := fs.Open(ctx, repo.Path())
	mustHistory(t, err)
	txn, err := store.BeginTxn(ctx, 6)
	mustHistory(t, err)
	root, err := txn.Root(ctx)
	mustHistory(t, err)
	mustHistory(t, root.Copy(ctx, 6, "/old/f", "/file"))
	_, err = txn.Commit(ctx, nil, false)
	mustHistory(t, err)
	for _, tc := range []struct{ name, deny string }{
		{"root", "/"}, {"absent_dir", "/old"}, {"absent_file", "/file"}, {"copy_source", "/old/f"}, {"allowed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := delta.NewTreeBuilder()
			authz := func(_ context.Context, p string) (bool, error) { return p != tc.deny, nil }
			r, err := repo.BeginReport(ctx, 7, "/", "", "", tree, true, svn.DepthInfinity, false, true, authz)
			mustHistory(t, err)
			mustHistory(t, r.SetPath(ctx, "", 0, svn.DepthInfinity, true, ""))
			err = r.FinishReport(ctx)
			if tc.deny == "/" {
				if !errors.Is(err, svn.ErrAuthzRootUnreadable) || tree.TargetRevision != 0 {
					t.Fatalf("root: %v, rev %d", err, tree.TargetRevision)
				}
				return
			}
			mustHistory(t, err)
			old := tree.Root().Children["old"]
			if tc.deny == "/old" {
				if !old.Absent || len(old.Children) != 0 {
					t.Fatalf("old: %+v", old)
				}
				return
			}
			if old.Children["f"].Absent != (tc.deny == "/old/f") {
				t.Fatalf("f: %+v", old.Children["f"])
			}
			file := tree.Root().Children["file"]
			if tc.deny == "/file" {
				if !file.Absent || len(file.Content) != 0 {
					t.Fatalf("absent file: %+v", file)
				}
				return
			}
			if (file.CopyFrom == nil) != (tc.deny == "/old/f") || string(file.Content) != "6" {
				t.Fatalf("copy: %+v", file)
			}
		})
	}
}
