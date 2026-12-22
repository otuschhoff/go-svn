package client_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestCheckoutProcessesDirectoryExternals(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("external\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/library@1 vendor/library\n-r1 ^/library/file@1 external-file\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err := instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(working, "vendor", "library", "file"))
	if err != nil || string(contents) != "external\n" {
		t.Fatalf("external contents = %q, error = %v", contents, err)
	}
	if _, err := os.Stat(filepath.Join(working, "vendor", "library", ".svn", "wc.db")); err != nil {
		t.Fatalf("external is not a nested working copy: %v", err)
	}
	fileInfo, err := instance.Info(ctx, filepath.Join(working, "external-file"), client.InfoOptions{})
	if err != nil || fileInfo.WorkingCopy == nil || !fileInfo.WorkingCopy.FileExternal {
		t.Fatalf("file external info = %#v, error = %v", fileInfo, err)
	}
	contents, err = os.ReadFile(filepath.Join(working, "external-file"))
	if err != nil || string(contents) != "external\n" {
		t.Fatalf("file external contents = %q, error = %v", contents, err)
	}

	t.Run("copy", func(t *testing.T) {
		dst := filepath.Join(working, "copied")
		if err := instance.CopyURLToWC(ctx, rootURL+"/trunk", dst, svn.Revision{}, false); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dst, "vendor", "library", "file")); err != nil || string(data) != "external\n" {
			t.Fatalf("copied external %q: %v", data, err)
		}
	})
	t.Run("retain-unversioned", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		lib := filepath.Join(w, "vendor", "library")
		if err := os.WriteFile(filepath.Join(lib, "private"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := instance.SetProperty(ctx, w, "svn:externals", nil, false); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Update(ctx, w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(lib, "file")); !os.IsNotExist(err) {
			t.Fatalf("external still present: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(lib, "private")); err != nil || string(data) != "keep" {
			t.Fatalf("lost private file: %v", err)
		}
	})
	t.Run("local-definition", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		added := filepath.Join(root, "added")
		if err := os.Mkdir(added, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := instance.Add(ctx, added, wc.AddOptions{Depth: svn.DepthEmpty}); err != nil {
			t.Fatal(err)
		}
		if err := instance.SetProperty(ctx, added, "svn:externals", []byte("^/library ext"), false); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Update(ctx, root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(added, "ext", "file")); err != nil {
			t.Fatal(err)
		}
	})
	ignored := filepath.Join(t.TempDir(), "ignored")
	if _, err := instance.Checkout(ctx, rootURL+"/trunk", ignored, 1, wc.UpdateOptions{Depth: svn.DepthInfinity, IgnoreExternals: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ignored, "vendor", "library")); !os.IsNotExist(err) {
		t.Fatalf("ignored external exists: %v", err)
	}

	if _, err := instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals"}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("remove externals")}, BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}
	t.Run("incoming-file", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "trunk/external-file", Content: []byte("normal")}}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("replace")}}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(w, "external-file")
		if _, err := instance.Update(ctx, w, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("expected deferred add: %v", err)
		}
		if _, err := instance.Update(ctx, w, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "normal" {
			t.Fatalf("ordinary file %q: %v", data, err)
		}
	})
	if _, err := instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join("vendor", "library"), "external-file"} {
		if _, err := os.Stat(filepath.Join(working, name)); !os.IsNotExist(err) {
			t.Fatalf("removed external %s remains: %v", name, err)
		}
	}
}

func TestUpdateAmbientDepth(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	if _, err := c.Mucc(ctx, repo.URL(), []client.Action{{Kind: client.ActionPut, Path: "f", Content: []byte("file")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "wc")
	if _, err := c.Checkout(ctx, repo.URL(), root, 1, wc.UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Update(ctx, root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "f")); !os.IsNotExist(err) {
		t.Fatalf("non-sticky update deepened checkout: %v", err)
	}
}

func TestExportProcessesAndIgnoresExternals(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("external\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/library vendor\n^/library/file file-external\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "export")
	if _, err := instance.Export(ctx, rootURL+"/trunk", destination, client.ExportOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join("vendor", "file"), "file-external"} {
		contents, err := os.ReadFile(filepath.Join(destination, name))
		if err != nil || string(contents) != "external\n" {
			t.Fatalf("exported external %s = %q, error = %v", name, contents, err)
		}
	}
	ignored := filepath.Join(t.TempDir(), "ignored")
	if _, err := instance.Export(ctx, rootURL+"/trunk", ignored, client.ExportOptions{IgnoreExternals: true}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(ignored); err != nil || len(entries) != 0 {
		t.Fatalf("ignored export entries = %v, error = %v", entries, err)
	}
}

func TestCommitIncludesDirectoryExternal(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("one\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/library vendor\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err := instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(working, "vendor", "file"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, IncludeExternals: true, RevisionProperties: svn.Props{"svn:log": []byte("external change")}}); err != nil {
		t.Fatal(err)
	}
	var contents bytes.Buffer
	if err := instance.Cat(ctx, rootURL+"/library/file", &contents, client.CatOptions{IgnoreKeywords: true}); err != nil || contents.String() != "two\n" {
		t.Fatalf("committed external = %q, error = %v", contents.String(), err)
	}

	t.Run("external database stat failure", func(t *testing.T) {
		path := filepath.Join(working, "vendor", ".svn", "wc.db")
		if removeErr := os.Remove(path); removeErr != nil {
			t.Fatal(removeErr)
		}
		if linkErr := os.Symlink("wc.db", path); linkErr != nil {
			t.Skipf("cannot create symlink loop: %v", linkErr)
		}
		_, commitErr := instance.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, IncludeExternals: true})
		var pathErr *os.PathError
		if !errors.As(commitErr, &pathErr) || pathErr.Op != "stat" || pathErr.Path != path {
			t.Fatalf("expected stat error for %s, got %v", path, commitErr)
		}
	})
}
