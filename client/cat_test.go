package client_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// Without an operative revision, cat reads the peg revision.
func TestCatPegRevision(t *testing.T) {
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
	file := filepath.Join(root, "f")
	for i, text := range []string{"one\n", "two\n"} {
		if err = os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			err = c.Add(ctx, file, wc.AddOptions{})
		}
		_, commitErr := c.Commit(ctx, root, wc.CommitOptions{Depth: svn.DepthInfinity})
		if err = errors.Join(err, commitErr); err != nil {
			t.Fatal(err)
		}
	}
	for target, want := range map[string]string{
		file: "two\n", file + "@1": "one\n", repo.URL() + "/f@1": "one\n", repo.URL() + "/f": "two\n",
	} {
		var out bytes.Buffer
		if err = c.Cat(ctx, target, &out, client.CatOptions{}); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Errorf("%s: %q, want %q", target, out.String(), want)
		}
	}
}
