package inmem_test

import (
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFinishReportReplacedTarget(t *testing.T) {
	ctx := t.Context()
	const rootURL = "memory://replacement"
	repository := inmem.NewRepository(rootURL, "uuid")
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"target": inmem.File(nil)})})
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"target": inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte("new"))}),
	})})
	session, err := repository.Open(rootURL)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)

	// A deleted report root must still delete the old file before adding the directory.
	editor := delta.NewTreeBuilder()
	editor.Root().Children["target"] = &delta.TreeNode{Kind: svn.NodeFile}
	report, err := session.DoUpdate(ctx, 2, "target", svn.DepthInfinity, true, false, editor)
	if err != nil {
		t.Fatal(err)
	}
	if err := report.DeletePath(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := report.FinishReport(ctx); err != nil {
		t.Fatal(err)
	}
	target := editor.Root().Children["target"]
	if target == nil || target.Kind != svn.NodeDir {
		t.Fatalf("replacement target = %#v", target)
	}
	if child := target.Children["child"]; child == nil || string(child.Content) != "new" {
		t.Fatalf("replacement child = %#v", child)
	}
}
