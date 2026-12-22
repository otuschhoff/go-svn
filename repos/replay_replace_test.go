package repos_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

// replay.c:194-288 uses source dirents, checks destination authz, and
// adds a plain replaced directory without replaying its own properties.
func TestReplayExpandedReplacements(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(ctx, dir, repos.CreateOptions{})
	mustHistory(t, err)
	store, err := fs.Open(ctx, dir)
	mustHistory(t, err)
	for rev := svn.Revnum(0); rev < 2; rev++ {
		txn, beginTxnErr := store.BeginTxn(ctx, rev)
		mustHistory(t, beginTxnErr)
		r, beginTxnErr := txn.Root(ctx)
		mustHistory(t, beginTxnErr)
		if rev == 0 {
			for _, p := range []string{"/src", "/src/plain", "/src/nested", "/src/switch", "/other"} {
				mustHistory(t, r.MakeDir(ctx, p))
			}
			mustHistory(t, r.MakeFile(ctx, "/other/f"))
		} else {
			mustHistory(t, r.Copy(ctx, 1, "/src", "/dst"))
			mustHistory(t, r.Delete(ctx, "/dst/switch"))
			mustHistory(t, r.MakeFile(ctx, "/dst/switch"))
			mustHistory(t, r.Delete(ctx, "/dst/plain"))
			mustHistory(t, r.MakeDir(ctx, "/dst/plain"))
			mustHistory(t, r.ChangeNodeProp(ctx, "/dst/plain", "p", []byte("x")))
			mustHistory(t, r.Delete(ctx, "/dst/nested"))
			mustHistory(t, r.Copy(ctx, 1, "/other", "/dst/nested"))
		}
		_, beginTxnErr = txn.Commit(ctx, nil, false)
		mustHistory(t, beginTxnErr)
	}
	root, _, err := repo.Root(ctx, 2)
	mustHistory(t, err)
	for _, allow := range []bool{true, false} {
		var trace strings.Builder
		authz := func(_ context.Context, p string) (bool, error) {
			if p == "/other" {
				t.Error("nested source authz check")
			}
			return p != "/src" && (allow || p != "/dst/nested/f"), nil
		}
		mustHistory(t, repo.Replay(ctx, root, "/", 2, true, delta.Trace(&trace, delta.Noop()), authz))
		got := trace.String()
		if !strings.Contains(got, "add-directory dst/switch\n") ||
			!strings.Contains(got, "add-directory dst/plain\nclose-directory") ||
			strings.Contains(got, "add-file dst/nested/f") != allow {
			t.Error(got)
		}
	}
}
