package client_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

func TestSpecialMerge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	for _, target := range []string{"unknown type", "link missing", "link still-missing"} {
		actions := []client.Action{{Kind: client.ActionPut, Path: "file", Content: []byte(target)}, {Kind: client.ActionSetProperty, Path: "file", PropertyName: props.Special, PropertyValue: []byte("*")}}
		if _, err := c.Mucc(ctx, repo.URL(), actions, client.MuccOptions{BaseRevision: svn.InvalidRevnum, RevisionProperties: svn.Props{props.Log: []byte("special")}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("unknown", func(t *testing.T) {
		root := t.TempDir()
		if _, err := c.Checkout(ctx, repo.URL(), root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(data) != "unknown type" { //nolint:gosec // the test names the file
			t.Fatal(string(data), err)
		}
	})
	t.Run("broken-link", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink("missing", filepath.Join(t.TempDir(), "link")); err != nil {
			t.Skip(err)
		}
		if _, err := c.Checkout(ctx, repo.URL(), root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 3}}}}
		if err := c.Merge(ctx, repo.URL(), root, opts); err != nil {
			t.Fatal(err)
		}
		if target, err := os.Readlink(filepath.Join(root, "file")); err != nil || target != "still-missing" {
			t.Fatal(target, err)
		}
	})
}

func TestMergeRangeAppliesChangesAndRecordsMergeinfo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "source"},
		{Kind: client.ActionMkdir, Path: "target"},
		{Kind: client.ActionPut, Path: "source/edited", Content: []byte("one\n")},
		{Kind: client.ActionPut, Path: "target/edited", Content: []byte("one\n")},
		{Kind: client.ActionPut, Path: "source/deleted", Content: []byte("gone\n")},
		{Kind: client.ActionPut, Path: "target/deleted", Content: []byte("gone\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionPut, Path: "source/edited", Content: []byte("two\n")},
		{Kind: client.ActionDelete, Path: "source/deleted", Revision: 1, NodeKind: svn.NodeFile},
		{Kind: client.ActionPut, Path: "source/added", Content: []byte("$Revision$\n")},
		{Kind: client.ActionSetProperty, Path: "source/added", PropertyName: props.Keywords, PropertyValue: []byte("Revision")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/target", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	ranges := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}
	if err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	t.Run("missing", func(t *testing.T) {
		name := filepath.Join(working, "edited")
		if err = os.Remove(name); err != nil {
			t.Fatal(err)
		}
		err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity, DryRun: true})
		if !errors.Is(err, svn.ErrClientNotReadyToMerge) || !strings.Contains(err.Error(), name) {
			t.Errorf("missing subtree: %v", err)
		}
		if err = os.WriteFile(name, []byte("two\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	for name, want := range map[string]string{"edited": "two\n", "added": "$Revision: 2 $\n"} {
		contents, readErr := os.ReadFile(filepath.Join(working, name)) //nolint:gosec // the test names the file
		if readErr != nil || string(contents) != want {
			t.Fatalf("%s = %q, error = %v", name, contents, readErr)
		}
	}
	if _, err = os.Stat(filepath.Join(working, "deleted")); !os.IsNotExist(err) {
		t.Fatalf("deleted path remains: %v", err)
	}
	database, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	info, err := database.Info(ctx, working)
	if err != nil || !strings.Contains(string(info.WorkingProperties[props.Mergeinfo]), "/source:2") {
		t.Fatalf("mergeinfo = %q, error = %v", info.WorkingProperties[props.Mergeinfo], err)
	}
	ranges[0].Start, ranges[0].End = ranges[0].End, ranges[0].Start
	if err := instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(working, "added")); !os.IsNotExist(err) {
		t.Fatal("reverse merge retained keyword-expanded file")
	}
}

func checkMergeSources(t *testing.T, c *client.Client, file string) {
	t.Helper()
	i, err := c.WorkingInfo(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	v := i.WorkingCopy.Conflict
	if v == nil || v.Operation != "merge" || v.Left.Path != "source/file" || v.Right.Path != "source/file" || v.Left.Revision != 1 || v.Right.Revision != 2 {
		t.Errorf("merge sources: %+v", v)
	}
}

func TestMergeRecordsAndResolvesTextConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "source"},
		{Kind: client.ActionMkdir, Path: "target"},
		{Kind: client.ActionPut, Path: "source/file", Content: []byte("base\n")},
		{Kind: client.ActionPut, Path: "target/file", Content: []byte("base\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "source/file", Content: []byte("theirs\n")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/target", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(working, "file")
	if err = instance.SetProperty(ctx, file, props.EOLStyle, []byte("CRLF"), false); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte("mine\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ranges := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}
	if err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity, ExternalDiff3: filepath.Join(t.TempDir(), "missing")}); !errors.Is(err, svn.ErrExternalProgram) {
		t.Fatalf("external diff3: %v", err)
	}
	if err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	description, err := instance.DescribeConflict(ctx, file)
	if err != nil || description == nil || !description.Text {
		t.Fatalf("conflict = %#v, error = %v", description, err)
	}
	checkMergeSources(t, instance, file)
	if got, readErr := os.ReadFile(file); readErr != nil || !strings.HasPrefix(string(got), "<<<<<<< .working\r\n") || !strings.Contains(string(got), "||||||| .merge-left.r1\r\n") { //nolint:gosec // the test names the file
		t.Errorf("markers: %q %v", got, readErr)
	}
	resolved := 0
	if err = instance.ResolveConflicts(ctx, working, svn.DepthInfinity, func(_ context.Context, _ client.ConflictDescription) (wc.ConflictChoice, error) {
		resolved++
		return wc.ConflictTheirsConflict, nil
	}); err != nil {
		t.Fatal(err)
	}
	if resolved != 1 {
		t.Fatalf("resolved conflicts = %d", resolved)
	}
	contents, err := os.ReadFile(file) //nolint:gosec // the test names the file
	if err != nil || string(contents) != "theirs\r\n" {
		t.Fatalf("resolved contents = %q, error = %v", contents, err)
	}
}

func TestMergeRecordOnlyDryRunAndReverse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "source"},
		{Kind: client.ActionMkdir, Path: "record"},
		{Kind: client.ActionMkdir, Path: "dry"},
		{Kind: client.ActionMkdir, Path: "reverse"},
		{Kind: client.ActionMkdir, Path: "dryReverse"},
		{Kind: client.ActionPut, Path: "dryReverse/file", Content: []byte("two\n")},
		{Kind: client.ActionPut, Path: "source/file", Content: []byte("one\n")},
		{Kind: client.ActionPut, Path: "record/file", Content: []byte("one\n")},
		{Kind: client.ActionPut, Path: "dry/file", Content: []byte("one\n")},
		{Kind: client.ActionPut, Path: "reverse/file", Content: []byte("one\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "source/file", Content: []byte("two\n")}, {Kind: client.ActionPut, Path: "reverse/file", Content: []byte("two\n")}, {Kind: client.ActionSetProperty, Path: "reverse", PropertyName: props.Mergeinfo, PropertyValue: []byte("/source:2")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	forward := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}
	reverse := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 1}}}
	for name, options := range map[string]client.MergeOptions{
		"record":     {Ranges: forward, Depth: svn.DepthInfinity, RecordOnly: true},
		"dry":        {Ranges: forward, Depth: svn.DepthInfinity, DryRun: true},
		"reverse":    {Ranges: reverse, Depth: svn.DepthInfinity},
		"dryReverse": {Ranges: reverse, Depth: svn.DepthInfinity},
	} {
		working := filepath.Join(t.TempDir(), name)
		if _, err := instance.Checkout(ctx, rootURL+"/"+name, working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err := instance.Merge(ctx, rootURL+"/source", working, options); err != nil {
			t.Fatalf("%s merge: %v", name, err)
		}
		contents, err := os.ReadFile(filepath.Join(working, "file")) //nolint:gosec // the test names the file
		want := "one\n"
		if name == "dryReverse" {
			want = "two\n"
		}
		if err != nil || string(contents) != want {
			t.Fatalf("%s contents = %q, error = %v", name, contents, err)
		}
		database, err := wc.Open(ctx, working, wc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		info, infoErr := database.Info(ctx, working)
		if closeErr := database.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if infoErr != nil {
			t.Fatal(infoErr)
		}
		hasMergeinfo := len(info.WorkingProperties[props.Mergeinfo]) != 0
		if name == "record" && !hasMergeinfo || name == "dry" && hasMergeinfo {
			t.Fatalf("%s mergeinfo = %q", name, info.WorkingProperties[props.Mergeinfo])
		}
	}
}

func TestMergeRecordOnlyIncoming(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	url := repo.URL()
	_, err = c.Mucc(ctx, url, []client.Action{{Kind: client.ActionMkdir, Path: "src"}, {Kind: client.ActionMkdir, Path: "dst"}, {Kind: client.ActionMkdir, Path: "src/sub"}, {Kind: client.ActionMkdir, Path: "dst/sub"}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("base")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Mucc(ctx, url, []client.Action{{Kind: client.ActionSetProperty, Path: "src", PropertyName: props.Mergeinfo, PropertyValue: []byte("/dst:1-2\n/other:1")}, {Kind: client.ActionSetProperty, Path: "src/sub", PropertyName: props.Mergeinfo, PropertyValue: []byte("/other/sub:1-2")}, {Kind: client.ActionSetProperty, Path: "src", PropertyName: "extra", PropertyValue: []byte("ignore")}, {Kind: client.ActionPut, Path: "src/new", Content: []byte("ignored")}}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("incoming")}})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "wc")
	if _, err = c.Checkout(ctx, url+"/dst", root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = c.Merge(ctx, url+"/src", root, client.MergeOptions{Depth: svn.DepthInfinity, RecordOnly: true, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}}); err != nil {
		t.Fatal(err)
	}
	info, err := c.WorkingInfo(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := c.WorkingInfo(ctx, filepath.Join(root, "sub"))
	if err != nil || string(sub.WorkingCopy.WorkingProperties[props.Mergeinfo]) != "/other/sub:1-2\n/src/sub:2" {
		t.Errorf("child mergeinfo: %+v %v", sub, err)
	}
	p := info.WorkingCopy.WorkingProperties
	if string(p[props.Mergeinfo]) != "/other:1\n/src:2" || p["extra"] != nil {
		t.Errorf("unexpected properties: %s", p)
	}
	if _, err = os.Stat(filepath.Join(root, "new")); !os.IsNotExist(err) {
		t.Fatal("record-only added file")
	}
	reverse := svn.RevisionRange{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 1}}
	if err = c.Merge(ctx, url+"/src", root, client.MergeOptions{Depth: svn.DepthInfinity, RecordOnly: true, Ranges: []svn.RevisionRange{reverse}}); err != nil {
		t.Fatal(err)
	}
	info, err = c.WorkingInfo(ctx, root)
	if err != nil || info.WorkingCopy.Conflict != nil || len(info.WorkingCopy.WorkingProperties) != 0 {
		t.Fatalf("record-only reverse: %+v %v", info, err)
	}
}

func TestMergeTwoSources(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "left"},
		{Kind: client.ActionMkdir, Path: "right"},
		{Kind: client.ActionMkdir, Path: "target"},
		{Kind: client.ActionPut, Path: "left/file", Content: []byte("left\n")},
		{Kind: client.ActionPut, Path: "right/file", Content: []byte("right\n")},
		{Kind: client.ActionPut, Path: "right/added", Content: []byte("added\n")},
		{Kind: client.ActionPut, Path: "target/file", Content: []byte("left\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/target", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	revision := svn.Revision{Kind: svn.RevisionNumber, Number: 1}
	if err = instance.MergeTwoSources(ctx,
		client.DiffTarget{Target: rootURL + "/left", Revision: revision},
		client.DiffTarget{Target: rootURL + "/right", Revision: revision}, working,
		client.MergeOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	info, err := instance.WorkingInfo(ctx, working)
	if err != nil || info.WorkingCopy.WorkingProperties[props.Mergeinfo] != nil {
		t.Fatalf("unrelated roots must not record mergeinfo: %+v %v", info, err)
	}
	for name, want := range map[string]string{"file": "right\n", "added": "added\n"} {
		contents, err := os.ReadFile(filepath.Join(working, name)) //nolint:gosec // the test names the file
		if err != nil || string(contents) != want {
			t.Fatalf("%s = %q, error = %v", name, contents, err)
		}
	}
}

func TestCopyInheritedMergeinfo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	url := repo.URL()
	log := svn.Props{"svn:log": []byte("test")}
	_, err = c.Mucc(ctx, url, []client.Action{
		{Kind: client.ActionMkdir, Path: "dir"},
		{Kind: client.ActionMkdir, Path: "dir/child"},
		{Kind: client.ActionSetProperty, Path: "dir", PropertyName: props.Mergeinfo, PropertyValue: []byte("/source:1,2*")},
	}, client.MuccOptions{RevisionProperties: log})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.CopyToURL(ctx, url, []string{url + "/dir/child"}, "copy", svn.Revision{}, false, true, client.CopyURLOptions{RevisionProperties: log}); err != nil {
		t.Fatal(err)
	}
	value, _, err := c.PropGet(ctx, url+"/copy", props.Mergeinfo, client.PropertyOptions{})
	if err != nil || string(value) != "/source/child:1" {
		t.Fatalf("inherited mergeinfo %q: %v", value, err)
	}
}

func TestUpdateConflictReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	commit := func(base svn.Revnum, actions ...client.Action) {
		t.Helper()
		if _, err := c.Mucc(ctx, repo.URL(), actions, client.MuccOptions{BaseRevision: base, RevisionProperties: svn.Props{"svn:log": []byte("test")}}); err != nil {
			t.Fatal(err)
		}
	}
	commit(0, client.Action{Kind: client.ActionMkdir, Path: "gone"},
		client.Action{Kind: client.ActionPut, Path: "gone/versioned", Content: []byte("versioned")},
		client.Action{Kind: client.ActionMkdir, Path: "dir"},
		client.Action{Kind: client.ActionPut, Path: "dir/old", Content: []byte("old")},
		client.Action{Kind: client.ActionPut, Path: "dir/modified", Content: []byte("old")},
		client.Action{Kind: client.ActionPut, Path: "dir/file", Content: []byte("original")},
		client.Action{Kind: client.ActionPut, Path: "binary", Content: []byte("base")},
		client.Action{Kind: client.ActionSetProperty, Path: "binary", PropertyName: props.MIMEType, PropertyValue: []byte("application/octet-stream")})
	commit(1, client.Action{Kind: client.ActionDelete, Path: "gone", Revision: 1}, client.Action{Kind: client.ActionDelete, Path: "dir/old", Revision: 1},
		client.Action{Kind: client.ActionDelete, Path: "dir/modified", Revision: 1},
		client.Action{Kind: client.ActionPut, Path: "dir/new", Content: []byte("new")},
		client.Action{Kind: client.ActionPut, Path: "dir/file", Content: []byte("edited")},
		client.Action{Kind: client.ActionPut, Path: "binary", Content: []byte("incoming")})
	root := filepath.Join(t.TempDir(), "wc")
	opts := wc.UpdateOptions{Depth: svn.DepthInfinity}
	if _, err := c.Checkout(ctx, repo.URL(), root, 1, opts); err != nil {
		t.Fatal(err)
	}
	t.Run("break-move", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, repo.URL(), other, 1, opts); err != nil {
			t.Fatal(err)
		}
		from, to := filepath.Join(other, "dir"), filepath.Join(other, "moved")
		if err := c.Move(ctx, from, to, false); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Update(ctx, other, 2, opts); err != nil {
			t.Fatal(err)
		}
		if err := c.ResolveWithChoice(ctx, from, wc.ConflictWorking); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{from, to} {
			info, err := c.WorkingInfo(ctx, name)
			if err != nil || info.WorkingCopy.MovedFrom != "" || info.WorkingCopy.MovedTo != "" {
				t.Fatalf("move still linked: %+v %v", info, err)
			}
		}
	})
	src, dst := filepath.Join(root, "dir"), filepath.Join(root, "moved")
	if err := c.Move(ctx, src, dst, false); err != nil {
		t.Fatal(err)
	}
	modified := filepath.Join(dst, "modified")
	if err := os.WriteFile(modified, []byte("preserve"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "nested")
	if err := c.Move(ctx, filepath.Join(dst, "file"), nested, false); err != nil {
		t.Fatal(err)
	}
	unversioned := filepath.Join(root, "gone", "local")
	if err := os.WriteFile(unversioned, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "binary")
	if err := os.WriteFile(bin, []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Update(ctx, root, 2, opts); err != nil {
		t.Fatal(err)
	}
	t.Run("unversioned", func(t *testing.T) {
		if got, err := os.ReadFile(unversioned); err != nil || string(got) != "keep" { //nolint:gosec // the test names the file
			t.Errorf("local: %q %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(root, "gone", "versioned")); !os.IsNotExist(err) {
			t.Fatalf("versioned: %v", err)
		}
	})
	t.Run("binary", func(t *testing.T) {
		db, err := wc.Open(ctx, root, wc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		info, err := db.Info(ctx, bin)
		if err != nil || info.Conflict == nil || info.Conflict.WorkingPath != "" {
			t.Fatalf("binary conflict: %+v %v", info, err)
		}
		if got, err := os.ReadFile(bin); err != nil || string(got) != "local" { //nolint:gosec // the test names the file
			t.Fatalf("binary: %q %v", got, err)
		}
	})
	t.Run("skip-conflict", func(t *testing.T) {
		commit(2, client.Action{Kind: client.ActionPut, Path: "binary", Content: []byte("later")})
		if _, err := c.Update(ctx, root, 3, opts); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, bin)
		if err != nil || info.WorkingCopy.Revision != 2 || info.WorkingCopy.Conflict == nil {
			t.Fatalf("conflict not preserved: %+v %v", info, err)
		}
	})
	t.Run("restore", func(t *testing.T) {
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Update(ctx, root, 2, opts); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(bin); err != nil || string(got) != "incoming" { //nolint:gosec // the test names the file
			t.Fatalf("restored: %q %v", got, err)
		}
	})
	t.Run("move", func(t *testing.T) {
		if err := c.ResolveWithChoice(ctx, src, wc.ConflictMineConflict); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, modified)
		if err != nil || info.WorkingCopy.Conflict == nil || !info.WorkingCopy.Conflict.Tree {
			t.Fatalf("missing tree conflict: %+v %v", info, err)
		}
		if got, err := os.ReadFile(nested); err != nil || string(got) != "edited" { //nolint:gosec // the test names the file
			t.Fatalf("nested: %q %v", got, err)
		}
		for name, want := range map[string]string{"new": "new", "modified": "preserve"} {
			if got, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(got) != want { //nolint:gosec // the test names the file
				t.Fatalf("%s: %q %v", name, got, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dst, "old")); !os.IsNotExist(err) {
			t.Fatalf("old: %v", err)
		}
	})
}

func TestMergeEditor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	url := repo.URL()
	commit := func(base svn.Revnum, actions ...client.Action) {
		t.Helper()
		if _, err := c.Mucc(ctx, url, actions, client.MuccOptions{BaseRevision: base, RevisionProperties: svn.Props{"svn:log": []byte("test")}}); err != nil {
			t.Fatal(err)
		}
	}
	commit(0, client.Action{Kind: client.ActionMkdir, Path: "src"}, client.Action{Kind: client.ActionMkdir, Path: "dst"}, client.Action{Kind: client.ActionPut, Path: "src/missing", Content: []byte("old")})
	commit(1, client.Action{Kind: client.ActionMkdir, Path: "src/sub"}, client.Action{Kind: client.ActionSetProperty, Path: "src/sub", PropertyName: "p", PropertyValue: []byte("v")}, client.Action{Kind: client.ActionPut, Path: "src/sub/file", Content: []byte("new")})
	commit(2, client.Action{Kind: client.ActionPut, Path: "src/missing", Content: []byte("changed")})
	commit(3, client.Action{Kind: client.ActionPut, Path: "src/sub/file", Content: []byte("first")})
	commit(4, client.Action{Kind: client.ActionPut, Path: "src/sub/file", Content: []byte("second")})
	t.Run("eol-property", func(t *testing.T) {
		commit(5, client.Action{Kind: client.ActionSetProperty, Path: "src/sub/file", PropertyName: props.EOLStyle, PropertyValue: []byte("CRLF")})
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "sub", "file")
		if err := os.WriteFile(file, []byte("second\nlocal\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 5}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 6}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != "second\nlocal\n" { //nolint:gosec // the test names the file
			t.Fatalf("a property change rewrote the text: %q %v", got, err)
		}
	})
	for _, mode := range []string{"origin", "absent-dir", "versioned", "delete-edited"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "wc")
			target, start, end := "dst", svn.Revnum(0), svn.Revnum(2)
			if mode == "absent-dir" {
				start, end = 3, 5
			}
			if mode == "delete-edited" {
				target, start, end = "src", 2, 1
			}
			if mode == "versioned" {
				target, start = "src", 1
			}
			if _, err := c.Checkout(ctx, url+"/"+target, root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
				t.Fatal(err)
			}
			opts := client.MergeOptions{Depth: svn.DepthInfinity, IgnoreAncestry: mode == "versioned", Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: start}, End: svn.Revision{Kind: svn.RevisionNumber, Number: end}}}}
			if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
				t.Fatal(err)
			}
			if mode == "origin" {
				if got, err := os.ReadFile(filepath.Join(root, "sub", "file")); err != nil || string(got) != "new" { //nolint:gosec // the test names the file
					t.Fatalf("trim: %q %v", got, err)
				}
				return
			}
			victim := filepath.Join(root, "sub")
			var found bool
			_, err := c.Status(ctx, root, svn.Revision{}, wc.StatusOptions{Depth: svn.DepthInfinity}, func(s *wc.Status) error {
				if s.TreeConflicted {
					found = true
					if s.Path != victim || s.NodeStatus == wc.StatusConflicted {
						t.Errorf("status: %+v", s)
					}
				}
				return nil
			})
			if err != nil || !found {
				t.Errorf("conflict status: %v %v", found, err)
			}
			i, err := c.WorkingInfo(ctx, victim)
			if err != nil || i.WorkingCopy.Conflict == nil || i.WorkingCopy.Conflict.Operation != "merge" || i.WorkingCopy.Conflict.Left.Path != "src/sub" || i.WorkingCopy.Conflict.Right.Revision != end {
				t.Fatalf("merge conflict: %v %v", i, err)
			}
			if _, err := c.Commit(ctx, root, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("blocked")}}); !errors.Is(err, svn.ErrWCFoundConflict) || !strings.Contains(err.Error(), "remains in conflict") {
				t.Fatalf("commit with tree conflict: %v", err)
			}
			if descriptions, err := c.DescribeConflicts(ctx, root, svn.DepthInfinity); err != nil || len(descriptions) != 1 || descriptions[0].Path != victim {
				t.Fatalf("conflicts: %v %v", descriptions, err)
			}
			if err := c.Resolve(ctx, victim); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("sparse", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 3, wc.UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 3}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 4}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		got, err := c.WorkingCopyMergeinfo(ctx, root, 0)
		if err != nil || mergeinfo.String(got.Mergeinfo) != "/src:4*" {
			t.Fatalf("sparse merge: %+v %v", got, err)
		}
	})
	t.Run("shadowed", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", w, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(w, "sub")); err != nil {
			t.Fatal(err)
		}
		shadow := false
		opts := client.MergeOptions{IgnoreAncestry: true, Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 3}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 4}}}, Notify: func(n notify.Notify) {
			if n.Action == notify.ActionUpdateShadowed && n.ContentState == 'U' && n.Path == filepath.Join(w, "sub", "file") {
				shadow = true
			}
		}}
		if err := c.Merge(ctx, url+"/src", w, opts); err != nil || !shadow {
			t.Fatalf("missing shadow notification: %v", err)
		}
	})
	t.Run("replace-history", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(root, "sub")
		if err := c.Delete(ctx, sub, wc.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, IgnoreAncestry: true, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		i, err := c.WorkingInfo(ctx, filepath.Join(sub, "file"))
		if err != nil || !i.WorkingCopy.Copied || i.WorkingCopy.OperationDepth != 1 || i.WorkingCopy.Schedule == wc.ScheduleReplace {
			t.Fatalf("replacement child: %+v %v", i, err)
		}
	})
	t.Run("add-history", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/dst", root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"sub", "sub/file"} {
			i, err := c.WorkingInfo(ctx, filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			w := i.WorkingCopy
			if !w.Copied || w.CopyFromPath != "src/"+name || w.CopyFromRevision != 2 || w.OperationDepth != 1 {
				t.Fatalf("copy metadata: %+v", w)
			}
			if name == "sub" && string(w.BaseProperties["p"]) != "v" || name != "sub" && w.Checksum == nil {
				t.Fatalf("copy base: %+v", w)
			}
		}
		if _, err := c.Commit(ctx, root, wc.CommitOptions{Depth: svn.DepthInfinity, RevisionProperties: svn.Props{"svn:log": []byte("merge copy")}}); err != nil {
			t.Fatal(err)
		}
		i, err := c.Info(ctx, url+"/dst/sub/file", client.InfoOptions{Revision: svn.Revision{Kind: svn.RevisionNumber, Number: 2}})
		if err != nil || i.URL != url+"/src/sub/file" {
			t.Fatalf("committed history: %v %v", i, err)
		}
	})
	t.Run("shallow-operative", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		rev := func(n svn.Revnum) svn.Revision { return svn.Revision{Kind: svn.RevisionNumber, Number: n} }
		if err := c.Merge(ctx, url+"/src", root, client.MergeOptions{Depth: svn.DepthFiles, Ranges: []svn.RevisionRange{{Start: rev(2), End: rev(3)}}}); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, root)
		if err != nil || string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]) != "/src:3" {
			t.Fatalf("shallow record: %+v %v", info, err)
		}
	})
	t.Run("untouched-elision", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(root, "sub")
		if err := c.SetProperty(ctx, sub, props.Mergeinfo, []byte("/src/sub:3"), false); err != nil {
			t.Fatal(err)
		}
		rev := func(n svn.Revnum) svn.Revision { return svn.Revision{Kind: svn.RevisionNumber, Number: n} }
		if err := c.Merge(ctx, url+"/src", root, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(2), End: rev(3)}}}); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, sub)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := info.WorkingCopy.WorkingProperties[props.Mergeinfo]; ok {
			t.Fatal("redundant subtree mergeinfo")
		}
	})
	t.Run("deepen", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/dst", root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}}
		for _, depth := range []svn.Depth{svn.DepthEmpty, svn.DepthInfinity} {
			opts.Depth = depth
			if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
				t.Fatal(err)
			}
			want := "/src:2"
			if depth == svn.DepthEmpty {
				want += "*"
			}
			info, err := c.WorkingInfo(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]); got != want {
				t.Fatalf("mergeinfo %q, want %q", got, want)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "sub", "file")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("binary", func(t *testing.T) {
		root := t.TempDir()
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "sub", "file")
		if err := c.SetProperty(ctx, file, props.MIMEType, []byte("application/octet-stream"), false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 3}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 4}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != "mine" { //nolint:gosec // the test names the file
			t.Fatalf("binary: %q %v", b, err)
		}
		if d, err := c.DescribeConflict(ctx, file); err != nil || d == nil || !d.Text || d.MinePath != "" {
			t.Fatalf("conflict: %+v %v", d, err)
		}
	})
	t.Run("accept", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "sub", "file")
		if err := os.WriteFile(file, []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		var conflict, resolved bool
		opts := client.MergeOptions{Accept: wc.ConflictMineConflict, Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 3}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 4}}}, Notify: func(n notify.Notify) {
			if n.ContentState == 'C' && n.Action == notify.ActionUpdateUpdate {
				conflict = true
			}
			if n.Action == notify.ActionResolved && n.Path == file {
				resolved = conflict
			}
		}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		if !resolved {
			t.Fatal("missing conflict and resolution notifications")
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "mine" { //nolint:gosec // the test names the file
			t.Fatalf("unterminated conflict: %q %v", data, err)
		}
	})
	t.Run("stop-and-resume", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "sub", "file")
		if err := os.WriteFile(file, []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		rev := func(r svn.Revnum) svn.Revision { return svn.Revision{Kind: svn.RevisionNumber, Number: r} }
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(3), End: rev(4)}, {Start: rev(4), End: rev(5)}}}
		existing := file + ".merge-right.r4"
		if err := os.WriteFile(existing, []byte("unversioned"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := c.Merge(ctx, url+"/src", root, opts); !errors.Is(err, svn.ErrWCFoundConflict) || !strings.Contains(err.Error(), "r3:4 into\n") {
			t.Fatalf("expected stop after first range, got %v", err)
		}
		mi, err := c.WorkingCopyMergeinfo(ctx, root, 0)
		if err != nil || mi.Mergeinfo["/src"].String() != "4" {
			t.Fatalf("recorded unfinished range: %v %v", mi, err)
		}
		if err = c.ResolveConflicts(ctx, root, svn.DepthInfinity, func(context.Context, client.ConflictDescription) (wc.ConflictChoice, error) {
			return wc.ConflictTheirs, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err = c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		if data, readErr := os.ReadFile(file); readErr != nil || string(data) != "second" { //nolint:gosec // the test names the file
			t.Fatalf("resume: %q %v", data, readErr)
		}
		mi, err = c.WorkingCopyMergeinfo(ctx, root, 0)
		if err != nil || mi.Mergeinfo["/src"].String() != "4-5" {
			t.Fatalf("resume history: %v %v", mi, err)
		}
		if data, err := os.ReadFile(existing); err != nil || string(data) != "unversioned" { //nolint:gosec // the test names the file
			t.Fatalf("overwrote marker collision: %q %v", data, err)
		}
	})
	t.Run("noop-subtree", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", root, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(root, "sub")
		if err := c.SetProperty(ctx, root, props.Mergeinfo, []byte("/src:3"), false); err != nil {
			t.Fatal(err)
		}
		if err := c.SetProperty(ctx, sub, props.Mergeinfo, []byte("/other:1"), false); err != nil {
			t.Fatal(err)
		}
		opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 3}}}}
		if err := c.Merge(ctx, url+"/src", root, opts); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, sub)
		if err != nil || string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]) != "/other:1" {
			t.Fatalf("inoperative subtree: %+v %v", info, err)
		}
	})
	t.Run("subtree", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/dst", root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		merge := func(lo, hi svn.Revnum) {
			t.Helper()
			if err := c.Merge(ctx, url+"/src", root, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: lo}, End: svn.Revision{Kind: svn.RevisionNumber, Number: hi}}}}); err != nil {
				t.Fatal(err)
			}
		}
		merge(1, 2)
		sub := filepath.Join(root, "sub")
		file := filepath.Join(sub, "file")
		if err := c.SetProperty(ctx, sub, props.Mergeinfo, []byte("/src/sub:2-4"), false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("first"), 0o644); err != nil {
			t.Fatal(err)
		}
		merge(2, 5)
		if got, err := os.ReadFile(file); err != nil || string(got) != "second" { //nolint:gosec // the test names the file
			t.Fatalf("subtree content %q: %v", got, err)
		}
		info, err := c.WorkingInfo(ctx, sub)
		if err != nil {
			t.Fatal(err)
		}
		if value, ok := info.WorkingCopy.WorkingProperties[props.Mergeinfo]; ok {
			t.Fatalf("not elided: %q", value)
		}
	})
	for _, mode := range []string{"dry", "apply", "ignore", "obstruction", "natural", "missing", "file", "existing"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "wc")
			target := "dst"
			if mode == "natural" || mode == "file" {
				target = "src"
			}
			if _, err := c.Checkout(ctx, url+"/"+target, root, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
				t.Fatal(err)
			}
			sub := filepath.Join(root, "sub")
			file := filepath.Join(sub, "file")
			if mode == "obstruction" || mode == "existing" {
				if err := os.Mkdir(sub, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "obstruction" {
				if err := os.WriteFile(file, []byte("mine"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var events []notify.Notify
			rev := func(n svn.Revnum) svn.Revision { return svn.Revision{Kind: svn.RevisionNumber, Number: n} }
			opts := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(1), End: rev(2)}}, DryRun: mode == "dry", IgnoreAncestry: mode == "ignore", Notify: func(n notify.Notify) { events = append(events, n) }}
			source := url + "/src"
			if mode == "apply" {
				source = "^/src"
			}
			if mode == "missing" {
				opts.Ranges[0] = svn.RevisionRange{Start: rev(2), End: rev(3)}
			}
			if mode == "file" {
				root = filepath.Join(root, "missing")
				opts.Ranges[0] = svn.RevisionRange{Start: rev(3), End: rev(2)}
				if err := c.Merge(ctx, source+"/missing", root, opts); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(root); err != nil || string(got) != "old" { //nolint:gosec // the test names the file
					t.Fatalf("file reverse: %q, %v", got, err)
				}
				return
			}
			if err := c.Merge(ctx, source, root, opts); err != nil {
				t.Fatal(err)
			}
			mi, err := c.WorkingCopyMergeinfo(ctx, root, 0)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "dry" || mode == "ignore" || mode == "natural" {
				if len(mi.Mergeinfo) != 0 {
					t.Fatalf("unexpected tracking %v", mi)
				}
			}
			switch mode {
			case "obstruction":
				if mi.Mergeinfo["/src"].String() != "2" {
					t.Errorf("unexpected non-inheritable range for unversioned obstruction: %v", mi)
				}
				if got, err := os.ReadFile(file); err != nil || string(got) != "mine" { //nolint:gosec // the test names the file
					t.Fatalf("obstruction overwritten: %q, %v", got, err)
				}
			case "dry":
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Fatal("unexpected write")
				}
				if len(events) != 3 {
					t.Fatalf("dry events %v", events)
				}
			case "natural":
				if len(events) != 0 {
					t.Fatalf("natural history reapplied: %v", events)
				}
			case "missing":
				if len(events) < 2 {
					t.Fatalf("missing conflict notification: %v", events)
				}
			default:
				db, err := wc.Open(ctx, root, wc.Options{})
				if err != nil {
					t.Fatal(err)
				}
				info, err := db.Info(ctx, sub)
				if closeErr := db.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil || string(info.WorkingProperties["p"]) != "v" {
					t.Fatalf("directory props: %v %v", info, err)
				}
				if mode == "apply" {
					events = nil
					if err := c.Merge(ctx, source, root, opts); err != nil || len(events) != 2 || events[0].Action != notify.ActionMergeRecordBegin || events[1].PropertyState != 'G' {
						t.Fatalf("repeat: %v %v", events, err)
					}
				}
			}
		})
	}
}

func TestMergeAcrossCopyGap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	url := repo.URL()
	commit := func(n svn.Revnum, actions ...client.Action) {
		t.Helper()
		if _, err = c.Mucc(ctx, url, actions, client.MuccOptions{BaseRevision: n, RevisionProperties: svn.Props{"svn:log": []byte("test")}}); err != nil {
			t.Fatal(err)
		}
	}
	commit(0, client.Action{Kind: client.ActionMkdir, Path: "src"}, client.Action{Kind: client.ActionMkdir, Path: "dst"})
	commit(1, client.Action{Kind: client.ActionPut, Path: "src/f", Content: []byte("new")})
	commit(2, client.Action{Kind: client.ActionMkdir, Path: "other"})
	commit(3, client.Action{Kind: client.ActionCopy, Path: "branch", Source: url + "/src", Revision: 2, NodeKind: svn.NodeDir})
	commit(4, client.Action{Kind: client.ActionDelete, Path: "branch/f", Revision: 4, NodeKind: svn.NodeFile})
	root := filepath.Join(t.TempDir(), "wc")
	if _, err = c.Checkout(ctx, url+"/dst", root, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	rev := func(n svn.Revnum) svn.Revision { return svn.Revision{Kind: svn.RevisionNumber, Number: n} }
	if err = c.Merge(ctx, url+"/branch", root, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(1), End: rev(5)}}}); err != nil {
		t.Fatal(err)
	}
	i, err := c.WorkingInfo(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(i.WorkingCopy.WorkingProperties[props.Mergeinfo]); got != "/branch:4-5\n/src:2" {
		t.Errorf("mergeinfo %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "f")); !os.IsNotExist(err) {
		t.Fatalf("intermediate addition not removed: %v", err)
	}
	t.Run("copy-revision", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", w, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err := c.Merge(ctx, url+"/branch", w, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(3), End: rev(4)}}}); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, w)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]); got != "/branch:4" {
			t.Error(got)
		}
	})
	t.Run("deleted-subtree", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/src", w, 5, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(w, "f")
		if err := c.SetProperty(ctx, f, props.Mergeinfo, []byte("/branch/f:5"), false); err != nil {
			t.Fatal(err)
		}
		if err := c.Merge(ctx, url+"/branch", w, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(4), End: rev(5)}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("parent deletion not applied: %v", err)
		}
	})
	t.Run("added-history", func(t *testing.T) {
		commit(5, client.Action{Kind: client.ActionPut, Path: "branch/new", Content: []byte("new")}, client.Action{Kind: client.ActionSetProperty, Path: "branch/new", PropertyName: props.Mergeinfo, PropertyValue: []byte("/other:2")})
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := c.Checkout(ctx, url+"/dst", w, 6, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err := c.Merge(ctx, url+"/branch", w, client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: rev(4), End: rev(6)}}}); err != nil {
			t.Fatal(err)
		}
		info, err := c.WorkingInfo(ctx, filepath.Join(w, "new"))
		if err != nil || string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]) != "/branch/new:6\n/other:2" {
			t.Fatalf("added history: %+v %v", info, err)
		}
	})
}

func TestMergeEmitsNotifications(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionMkdir, Path: "source"}, {Kind: client.ActionMkdir, Path: "target"}, {Kind: client.ActionPut, Path: "source/file", Content: []byte("one\n")}, {Kind: client.ActionPut, Path: "target/file", Content: []byte("one\n")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "source/file", Content: []byte("two\n")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err := instance.Checkout(ctx, rootURL+"/target", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	var actions []notify.Action
	options := client.MergeOptions{Depth: svn.DepthInfinity, Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}, Notify: func(event notify.Notify) { actions = append(actions, event.Action) }}
	if err := instance.Merge(ctx, rootURL+"/source", working, options); err != nil {
		t.Fatal(err)
	}
	if len(actions) < 2 || actions[0] != notify.ActionMergeBegin || actions[1] != notify.ActionUpdateUpdate {
		t.Fatalf("merge actions = %v", actions)
	}
}

func TestAutomaticMergeUsesCommonHistoryAndEligibleRevisions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/file", Content: []byte("base\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionCopy, Path: "branch", Source: rootURL + "/trunk", Revision: 1, NodeKind: svn.NodeDir}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("branch")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "branch/file", Content: []byte("changed\n")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 2})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	t.Run("mergeinfo-pegs", func(t *testing.T) {
		old := filepath.Join(t.TempDir(), "old")
		if _, err = instance.Checkout(ctx, rootURL, old, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err = instance.SetProperty(ctx, working, props.Mergeinfo, []byte("/branch:3"), false); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = instance.SetProperty(ctx, working, props.Mergeinfo, nil, false) }()
		for _, peg := range []string{"", "@2"} {
			revs, revsErr := instance.MergeinfoRevisions(ctx, filepath.Join(old, "branch"), working+peg, svn.Revision{}, true, 1, svn.InvalidRevnum)
			if revsErr != nil || peg == "" && (len(revs) != 1 || revs[0] != 3) || peg != "" && len(revs) != 0 {
				t.Fatalf("peg %q: %v %v", peg, revs, revsErr)
			}
		}
	})
	t.Run("cousins", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "wc")
		if _, err = instance.Checkout(ctx, rootURL+"/trunk", target, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err = instance.MergeTwoSources(ctx, client.DiffTarget{Target: rootURL + "/trunk@3"}, client.DiffTarget{Target: rootURL + "/branch@3"}, target, client.MergeOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		info, infoErr := instance.WorkingInfo(ctx, target)
		if infoErr != nil || string(info.WorkingCopy.WorkingProperties[props.Mergeinfo]) != "/branch:2-3" {
			t.Fatalf("cousin mergeinfo: %+v %v", info, infoErr)
		}
	})
	if err = instance.Merge(ctx, rootURL+"/branch", working, client.MergeOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(working, "file")) //nolint:gosec // the test names the file
	if err != nil || string(contents) != "changed\n" {
		t.Fatalf("automatic merge contents = %q, error = %v", contents, err)
	}
}

func TestAutomaticMergeDirection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root := repo.URL()
	c := client.New(nil)
	var rev svn.Revnum
	commit := func(actions ...client.Action) {
		t.Helper()
		_, err = c.Mucc(ctx, root, actions, client.MuccOptions{BaseRevision: rev, RevisionProperties: svn.Props{"svn:log": []byte("edit")}})
		if err != nil {
			t.Fatal(err)
		}
		rev++
	}
	put := func(name, value string) client.Action {
		return client.Action{Kind: client.ActionPut, Path: name, Content: []byte(value)}
	}
	synced := func(value string) client.Action {
		return client.Action{Kind: client.ActionSetProperty, Path: "B", PropertyName: props.Mergeinfo, PropertyValue: []byte(value)}
	}
	commit(client.Action{Kind: client.ActionMkdir, Path: "A"}, put("A/f", "base\n"))
	commit(client.Action{Kind: client.ActionCopy, Path: "B", Source: root + "/A", Revision: 1, NodeKind: svn.NodeDir})
	commit(put("A/f", "synced\n"))
	commit(put("B/f", "synced\n"), put("B/g", "branch\n"), synced("/A:2-3"))
	commit(put("A/f", "later\n"))
	w := filepath.Join(t.TempDir(), "wc")
	if _, err = c.Checkout(ctx, root+"/A", w, rev, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = c.Merge(ctx, "^/B", w, client.MergeOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"f": "later\n", "g": "branch\n"} {
		if data, readErr := os.ReadFile(filepath.Join(w, name)); readErr != nil || string(data) != want { //nolint:gosec // the test names the file
			t.Errorf("%s = %q, %v", name, data, readErr)
		}
	}
	info, err := c.WorkingCopyMergeinfo(ctx, w, 0)
	if err != nil || len(info.Mergeinfo) != 1 || info.Mergeinfo["/B"].String() != "2-5" {
		t.Fatalf("reintegrated: %#v %v", info, err)
	}
	if err = c.Reintegrate(ctx, "^/B", w, client.MergeOptions{}); err == nil || !strings.Contains(err.Error(), "local modifications") {
		t.Errorf("modified: %v", err)
	}
	commit(put("A/h", "h"))
	commit(synced("/A:2-3,6"))
	pinned, err := c.MergeSummary(ctx, root+"/B@4", root+"/A")
	if err != nil || pinned.SourceRevision != 4 || pinned.Base != 3 || !pinned.Reintegrate {
		t.Fatalf("pinned: %+v %v", pinned, err)
	}
	s, err := c.MergeSummary(ctx, root+"/B", root+"/A")
	if err != nil || s.Base != 4 || !s.Reintegrate {
		t.Fatalf("gap: %+v %v", s, err)
	}
}

func TestMergeRecordsPropertyConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "source"},
		{Kind: client.ActionMkdir, Path: "target"},
		{Kind: client.ActionPut, Path: "source/file", Content: []byte("text\n")},
		{Kind: client.ActionPut, Path: "target/file", Content: []byte("text\n")},
		{Kind: client.ActionSetProperty, Path: "source/file", PropertyName: "custom", PropertyValue: []byte("base")},
		{Kind: client.ActionSetProperty, Path: "target/file", PropertyName: "custom", PropertyValue: []byte("base")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionSetProperty, Path: "source/file", PropertyName: "custom", PropertyValue: []byte("theirs")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("change")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/target", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(working, "file")
	if err = instance.SetProperty(ctx, file, "custom", []byte("mine"), false); err != nil {
		t.Fatal(err)
	}
	ranges := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}
	if err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	description, err := instance.DescribeConflict(ctx, file)
	if err != nil || description == nil || !description.Property {
		t.Fatalf("property conflict = %#v, error = %v", description, err)
	}
	checkMergeSources(t, instance, file)
	reject, err := os.ReadFile(description.PropertyRejectPath)
	if err != nil || !strings.Contains(string(reject), "base=======\ntheirs") {
		t.Errorf("property reject: %q %v", reject, err)
	}
	if err = instance.ResolveWithChoice(ctx, file, wc.ConflictTheirs); err != nil {
		t.Fatal(err)
	}
	resolved, err := instance.WorkingInfo(ctx, file)
	if err != nil || string(resolved.WorkingCopy.WorkingProperties["custom"]) != "theirs" {
		t.Fatalf("resolved: %+v %v", resolved, err)
	}
}

func TestMergeRecordsTreeConflictForIncomingDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "source"},
		{Kind: client.ActionMkdir, Path: "target"},
		{Kind: client.ActionPut, Path: "source/file", Content: []byte("base\n")},
		{Kind: client.ActionPut, Path: "target/file", Content: []byte("base\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionDelete, Path: "source/file", Revision: 1, NodeKind: svn.NodeFile}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("delete")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/target", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(working, "file")
	if err = os.WriteFile(file, []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ranges := []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 1}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 2}}}
	if err = instance.Merge(ctx, rootURL+"/source", working, client.MergeOptions{Ranges: ranges, Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	description, err := instance.DescribeConflict(ctx, file)
	if err != nil || description == nil || !description.Tree || description.LocalChange != "edited" || description.IncomingChange != "deleted" {
		t.Fatalf("tree conflict = %#v, error = %v", description, err)
	}
	var resolved bool
	instance.Callbacks = &ra.Callbacks{Notify: func(n notify.Notify) { resolved = n.Action == notify.ActionResolvedTree }}
	if err = instance.ResolveConflicts(ctx, working, svn.DepthInfinity, func(context.Context, client.ConflictDescription) (wc.ConflictChoice, error) {
		return wc.ConflictWorking, nil
	}); err != nil || !resolved {
		t.Fatalf("tree resolution: %v %v", resolved, err)
	}
	contents, err := os.ReadFile(file) //nolint:gosec // the test names the file
	if err != nil || string(contents) != "local\n" {
		t.Fatalf("local contents = %q, error = %v", contents, err)
	}
}
