package repos_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestReplayCopySource(t *testing.T) {
	ctx := t.Context()
	repo := historyRepo(t)
	root, _, err := repo.Root(ctx, 4)
	mustHistory(t, err)
	tree := delta.NewTreeBuilder()
	mustHistory(t, repo.Replay(ctx, root, "/", 2, true, tree, nil))
	copied := tree.Root().Children["copy"]
	if copied == nil || copied.CopyFrom == nil || *copied.CopyFrom != (delta.CopySource{Path: "/old", Rev: 3}) || len(copied.Children) != 0 {
		t.Fatalf("copy: %+v", copied)
	}
}

func TestReplay(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	_, err := repos.Create(ctx, dir, repos.CreateOptions{Format: 8})
	mustHistory(t, err)
	store, err := fs.Open(ctx, dir)
	mustHistory(t, err)
	for rev := 1; rev <= 4; rev++ {
		txn, txnErr := store.BeginTxn(ctx, svn.Revnum(rev-1))
		mustHistory(t, txnErr)
		root, rootErr := txn.Root(ctx)
		mustHistory(t, rootErr)
		switch rev {
		case 1:
			mustHistory(t, root.MakeDir(ctx, "/src"))
			for _, p := range []string{"/src/f", "/src/gone", "/src/unchanged", "/replace"} {
				mustHistory(t, root.MakeFile(ctx, p))
				mustHistory(t, root.ApplyText(ctx, p, strings.NewReader("before")))
			}
		case 2:
			mustHistory(t, root.Copy(ctx, 1, "/src", "/dst"))
			mustHistory(t, root.ApplyText(ctx, "/dst/f", strings.NewReader("after")))
			mustHistory(t, root.Delete(ctx, "/dst/gone"))
			mustHistory(t, root.MakeDir(ctx, "/dst-other"))
		case 3:
			mustHistory(t, root.ChangeNodeProp(ctx, "/src/f", "p", []byte("v")))
			mustHistory(t, root.Delete(ctx, "/replace"))
			mustHistory(t, root.MakeDir(ctx, "/replace"))
			mustHistory(t, root.Delete(ctx, "/dst"))
			mustHistory(t, root.ChangeNodeProp(ctx, "/", "root", []byte("v")))
		}
		_, txnErr = txn.Commit(ctx, nil, false)
		mustHistory(t, txnErr)
	}
	repo, err := repos.Open(ctx, dir)
	mustHistory(t, err)
	replay := func(t *testing.T, rev svn.Revnum, base string, low svn.Revnum, send bool, auth func(context.Context, string) (bool, error)) string {
		t.Helper()
		root, _, rootErr := repo.Root(ctx, rev)
		mustHistory(t, rootErr)
		var trace strings.Builder
		mustHistory(t, repo.Replay(ctx, root, base, low, send, delta.Trace(&trace, delta.Noop()), auth))
		return trace.String()
	}
	for _, tc := range []struct {
		rev  svn.Revnum
		want string
	}{{0, "set-target-revision 0\n"}, {4, "set-target-revision 4\n"}} {
		if got := replay(t, tc.rev, "/", 0, true, nil); got != tc.want {
			t.Errorf("empty r%d: %s", tc.rev, got)
		}
	}
	const copyTrace = `set-target-revision 2
open-root -1
add-directory dst
open-file dst/f -1
apply-text-delta
window 5
close-windows
close-file
delete-entry dst/gone -1
close-directory
add-directory dst-other
close-directory
close-directory
`
	for _, low := range []svn.Revnum{svn.InvalidRevnum, 0, 1} {
		if got := replay(t, 2, "/", low, true, nil); got != copyTrace {
			t.Errorf("copy low=%d:\n%s", low, got)
		}
	}
	if got := replay(t, 2, "/", 0, false, nil); got != strings.Replace(copyTrace, "window 5\n", "", 1) {
		t.Errorf("notifications:\n%s", got)
	}
	const edits = `set-target-revision 3
open-root -1
change-dir-prop root 1
delete-entry dst -1
delete-entry replace -1
add-directory replace
close-directory
open-directory src -1
open-file src/f -1
change-file-prop p 1
close-file
close-directory
close-directory
`
	if got := replay(t, 3, "/", 0, true, nil); got != edits {
		t.Errorf("replace/delete/props:\n%s", got)
	}
	if got := replay(t, 3, "src/f", 0, false, nil); !strings.Contains(got, "change-dir-prop  0\nopen-directory src -1\nopen-file src/f -1\nchange-file-prop  0\nclose-file") {
		t.Errorf("property notifications:\n%s", got)
	}
	root, _, err := repo.Root(ctx, 2)
	mustHistory(t, err)
	for _, tc := range []struct {
		name, base string
		low        svn.Revnum
		denied     map[string]bool
	}{
		{"outside base", "/dst", 0, nil},
		{"below floor", "/", 2, nil},
		{"unreadable source", "/", 0, map[string]bool{"/src": true}},
		{"unreadable child", "/", 0, map[string]bool{"/src": true, "/dst/unchanged": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := delta.NewTreeBuilder()
			mustHistory(t, repo.Replay(ctx, root, tc.base, tc.low, true, tree, func(_ context.Context, p string) (bool, error) { return !tc.denied[p], nil }))
			dst := tree.Root().Children["dst"]
			if dst == nil || dst.CopyFrom != nil || dst.Children["gone"] != nil || dst.Children["f"] == nil || string(dst.Children["f"].Content) != "after" {
				t.Fatalf("expanded copy: %+v", dst)
			}
			if (dst.Children["unchanged"] == nil) != tc.denied["/dst/unchanged"] {
				t.Errorf("children: %v", dst.Children)
			}
			if tc.base == "/dst" && tree.Root().Children["dst-other"] != nil {
				t.Error("included sibling")
			}
		})
	}
	for _, tc := range []struct{ deny, omit string }{{"/src/gone", "delete-entry dst/gone -1\n"}, {"/dst-other", "add-directory dst-other\nclose-directory\n"}} {
		got := replay(t, 2, "/", 0, true, func(_ context.Context, p string) (bool, error) { return p != tc.deny, nil })
		if got != strings.Replace(copyTrace, tc.omit, "", 1) {
			t.Errorf("deny %s:\n%s", tc.deny, got)
		}
	}
	denied := errors.New("authz failed")
	for _, failPath := range []string{"/src", "/src/gone"} {
		err = repo.Replay(ctx, root, "/", 0, true, delta.Noop(), func(_ context.Context, p string) (bool, error) {
			if p == failPath {
				return false, denied
			}
			return true, nil
		})
		if !errors.Is(err, denied) {
			t.Errorf("authz error at %s: %v", failPath, err)
		}
	}
}
