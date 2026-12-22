package client_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestInfoResolvesURLAndWorkingCopyRevisions(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	editor, err := repository.GetCommitEditor(ctx, repos.CommitOptions{
		RepositoryURL: rootURL,
		Properties:    svn.Props{"svn:author": []byte("alice"), "svn:log": []byte("seed")},
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if changePropErr := root.ChangeProp(ctx, "custom:root", []byte("value")); changePropErr != nil {
		t.Fatal(changePropErr)
	}
	if closeErr := root.Close(ctx); closeErr != nil {
		t.Fatal(closeErr)
	}
	if closeEditErr := editor.CloseEdit(ctx); closeEditErr != nil {
		t.Fatal(closeEditErr)
	}

	instance := client.New(nil)
	urlInfo, err := instance.Info(ctx, rootURL+"@1", client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if urlInfo.URL != rootURL || urlInfo.Revision != 1 || urlInfo.Kind != svn.NodeDir || urlInfo.ChangedAuthor != "alice" || !urlInfo.HasProperties {
		t.Fatalf("URL info = %#v", urlInfo)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, checkoutErr := instance.Checkout(ctx, rootURL, working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); checkoutErr != nil {
		t.Fatal(checkoutErr)
	}
	var layout []client.LayoutItem
	if layoutErr := instance.Layout(ctx, working, func(i client.LayoutItem) error { layout = append(layout, i); return nil }); layoutErr != nil || len(layout) != 1 || layout[0].URL != rootURL || layout[0].Revision != 1 || layout[0].Depth != svn.DepthInfinity {
		t.Fatal(layout, layoutErr)
	}
	wcInfo, err := instance.Info(ctx, working, client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionBase}})
	if err != nil {
		t.Fatal(err)
	}
	if wcInfo.WorkingCopy == nil || wcInfo.URL != rootURL || wcInfo.Revision != 1 || wcInfo.RepositoryUUID != urlInfo.RepositoryUUID {
		t.Fatalf("working-copy info = %#v", wcInfo)
	}
}

func TestInfoTreatsWindowsDrivePathAsWorkingCopy(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows path semantics")
	}
	instance := client.New(nil)
	_, err := instance.Info(context.Background(), `C:\working\file`, client.InfoOptions{})
	if err != nil && strings.Contains(err.Error(), `scheme "c"`) {
		t.Fatalf("Windows path was treated as a repository URL: %v", err)
	}
}

func TestInfoTracesImplicitPegAcrossMove(t *testing.T) {
	ctx := context.Background()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	revprops := func(message string) svn.Props { return svn.Props{"svn:log": []byte(message)} }
	if _, muccErr := instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/old", Content: []byte("content\n")},
	}, client.MuccOptions{RevisionProperties: revprops("seed")}); muccErr != nil {
		t.Fatal(muccErr)
	}
	if _, moveURLErr := instance.MoveURL(ctx, rootURL, rootURL+"/trunk/old", "trunk/new", 1, svn.NodeFile, revprops("move")); moveURLErr != nil {
		t.Fatal(moveURLErr)
	}
	oldURL := rootURL + "/trunk/old"
	urlInfo, err := instance.Info(ctx, rootURL+"/trunk/new", client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 1}})
	if err != nil || urlInfo.URL != oldURL || urlInfo.Revision != 1 {
		t.Fatalf("historical URL info=%#v error=%v", urlInfo, err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, checkoutErr := instance.Checkout(ctx, rootURL+"/trunk", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); checkoutErr != nil {
		t.Fatal(checkoutErr)
	}
	wcInfo, err := instance.Info(ctx, filepath.Join(working, "new"), client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionPrevious}})
	if err != nil || wcInfo.URL != oldURL || wcInfo.Revision != 1 {
		t.Fatalf("historical WC info=%#v error=%v", wcInfo, err)
	}
}
