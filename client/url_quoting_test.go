package client

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestURLQuoting(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	c, root := New(nil), repo.URL()
	if _, err = c.Mucc(ctx, root, []Action{
		{Kind: ActionMkdir, Path: "a b"},
		{Kind: ActionPut, Path: "a b/p%20q", Content: []byte("$Id$\n")},
		{Kind: ActionSetProperty, Path: "a b/p%20q", PropertyName: "svn:keywords", PropertyValue: []byte("Id")},
		{Kind: ActionPut, Path: "a b/x@1", Content: []byte("x\n")},
	}, MuccOptions{}); err != nil {
		t.Fatal(err)
	}
	dir := root + "/a%20b"
	info, err := c.Info(ctx, dir, InfoOptions{})
	if err != nil || info.URL != dir {
		t.Errorf("URL %v, %v, want %s", info, err, dir)
	}
	var names, urls []string
	if err = c.WalkTargets(ctx, dir, svn.Revision{}, svn.DepthInfinity, func(name string) error {
		node, infoErr := c.Info(ctx, name, InfoOptions{})
		if infoErr == nil {
			names, urls = append(names, name), append(urls, node.URL)
		}
		return infoErr
	}); err != nil {
		t.Error(err)
	}
	if want := []string{dir, dir + "/p%2520q", dir + "/x@1@"}; !slices.Equal(names, want) {
		t.Errorf("visited %q, want %q", names, want)
	}
	if want := []string{dir, dir + "/p%2520q", dir + "/x@1"}; !slices.Equal(urls, want) {
		t.Errorf("URLs %q, want %q", urls, want)
	}
	lock, err := c.Lock(ctx, dir+"/x@1", LockOptions{})
	if err != nil || lock.Path != "/a b/x@1" {
		t.Errorf("lock %+v, %v", lock, err)
	}
	if err = c.Unlock(ctx, dir+"/x@1", false); err != nil {
		t.Error(err)
	}
	var out bytes.Buffer
	if err = c.Cat(ctx, dir+"/p%2520q", &out, CatOptions{}); err != nil || !bytes.HasPrefix(out.Bytes(), []byte("$Id: p%20q 1 ")) {
		t.Errorf("cat: %s%v", out.String(), err)
	}
}
