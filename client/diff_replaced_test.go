package client_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// The server's delta is based on BASE, not on the source of a copy that replaces it.
func TestDiffReplacedByCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(d, "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	root := filepath.Join(d, "wc")
	if _, err = c.Checkout(ctx, repo.URL(), root, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	f, g := filepath.Join(root, "f"), filepath.Join(root, "g")
	for i, text := range []string{"one\n", "two\n"} {
		if err = errors.Join(os.WriteFile(f, []byte(text), 0o600), os.WriteFile(g, []byte("copy source\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err = errors.Join(c.Add(ctx, f, wc.AddOptions{}), c.Add(ctx, g, wc.AddOptions{})); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = c.Commit(ctx, root, wc.CommitOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
	}
	if err = errors.Join(c.Delete(ctx, f, wc.DeleteOptions{}), c.Copy(ctx, g, f)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	left := client.DiffTarget{Target: root, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 1}}
	right := client.DiffTarget{Target: root, Revision: svn.Revision{Kind: svn.RevisionWorking}}
	if err = c.Diff(ctx, left, right, &out, client.DiffOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "-one\n+copy source\n") {
		t.Fatalf("diff:\n%s", out.String())
	}
}
