package repos_test

import (
	"context"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

func TestReportDeniedLinkedDirectory(t *testing.T) {
	ctx := t.Context()
	repo := historyRepo(t)
	tree := delta.NewTreeBuilder()
	authz := func(_ context.Context, name string) (bool, error) {
		if name == "/old/f" {
			t.Fatal("visited a child of a denied directory")
		}
		return name != "/old", nil
	}
	const deep = svn.DepthInfinity
	r, err := repo.BeginReport(ctx, 3, "/", "", "", tree, true, deep, false, false, authz)
	mustHistory(t, err)
	mustHistory(t, r.SetPath(ctx, "", 2, deep, true, ""))
	mustHistory(t, r.LinkPath(ctx, "linked", "/old", 2, deep, false, ""))
	mustHistory(t, r.SetPath(ctx, "linked/f", 2, deep, false, ""))
	mustHistory(t, r.FinishReport(ctx))
	children := tree.Root().Children
	if linked := children["linked"]; linked == nil || !linked.Absent || len(linked.Children) != 0 {
		t.Fatalf("denied link: %+v", linked)
	}
	if children["other"] == nil {
		t.Fatal("missing unreported sibling after denied link")
	}
}
