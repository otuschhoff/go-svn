package fsfs

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func formatCatalogStrings(cat mergeinfo.Catalog) map[string]string {
	if len(cat) == 0 {
		return nil
	}
	out := make(map[string]string, len(cat))
	for k, info := range cat {
		out[k] = mergeinfo.String(info)
	}
	return out
}

func TestMergeinfoForPathsModesAdjustmentIssue3896AndLinearFallbackConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver and invalid inheritance enum return ErrIncorrectParams.
	var nilRoot *Root
	if _, err := nilRoot.MergeinfoForPaths(ctx, []string{"/"}, mergeinfo.InheritanceExplicit, false, true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.MergeinfoForPaths = %v, want ErrIncorrectParams", err)
	}

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"/old", "/copy", "/noninh", "/noninh/sub", "/masked", "/masked/child", "/masked/child/grand", "/masked/sibling"} {
		if err = txRoot.MakeDir(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/old/f", "/copy/f"} {
		if err = txRoot.MakeFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		if err = txRoot.ApplyText(ctx, f, bytes.NewReader([]byte("x\n"))); err != nil {
			t.Fatal(err)
		}
	}
	for p, raw := range map[string]string{
		"/":                   "/src:1,2*",
		"/copy":               "/other:3-4,5*",
		"/copy/f":             "/file:6",
		"/noninh":             "/trunk:9*",
		"/masked":             "/valid:1-3",
		"/masked/child":       "not-valid-mergeinfo",
		"/masked/child/grand": "/grand:7",
		"/masked/sibling":     "/sib:8",
	} {
		if err = txRoot.ChangeNodeProp(ctx, p, props.Mergeinfo, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	snapIface, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	snap := snapIface.(*Root)

	if _, badInhErr := snap.MergeinfoForPaths(ctx, []string{"/"}, mergeinfo.Inheritance(99), false, true); !errors.Is(badInhErr, svn.ErrIncorrectParams) {
		t.Fatalf("MergeinfoForPaths(invalid inheritance) = %v, want ErrIncorrectParams", badInhErr)
	}
	if _, nulErr := snap.MergeinfoForPaths(ctx, []string{"/bad\x00path"}, mergeinfo.InheritanceExplicit, false, true); !errors.Is(nulErr, svn.ErrFSPathSyntax) {
		t.Fatalf("MergeinfoForPaths(NUL path) = %v, want ErrFSPathSyntax", nulErr)
	}
	if _, nfErr := snap.MergeinfoForPaths(ctx, []string{"/does-not-exist"}, mergeinfo.InheritanceInherited, false, true); !errors.Is(nfErr, svn.ErrFSNotFound) {
		t.Fatalf("MergeinfoForPaths(missing path) = %v, want ErrFSNotFound", nfErr)
	}

	// 2. Explicit, Inherited, NearestAncestor + adjustInherited true/false + descendants.
	for _, tc := range []struct {
		name        string
		path        string
		mode        mergeinfo.Inheritance
		descendants bool
		adjust      bool
		want        map[string]string
	}{
		{"explicit_miss", "old/f", mergeinfo.InheritanceExplicit, false, true, nil},
		{"explicit_with_desc", "copy", mergeinfo.InheritanceExplicit, true, true, map[string]string{"copy": "/other:3-4,5*", "copy/f": "/file:6"}},
		{"inherited_adjusted", "old/f", mergeinfo.InheritanceInherited, false, true, map[string]string{"old/f": "/src/old/f:1"}},
		{"inherited_unadjusted", "old/f", mergeinfo.InheritanceInherited, false, false, map[string]string{"old/f": "/src:1,2*"}},
		{"inherited_self", "copy", mergeinfo.InheritanceInherited, false, true, map[string]string{"copy": "/other:3-4,5*"}},
		{"nearest_ancestor_file", "copy/f", mergeinfo.InheritanceNearestAncestor, false, true, map[string]string{"copy/f": "/other/f:3-4"}},
		{"nearest_ancestor_with_desc", "copy", mergeinfo.InheritanceNearestAncestor, true, true, map[string]string{"copy": "/src/copy:1", "copy/f": "/file:6"}},
		{"non_inheritable_only_ancestor", "noninh/sub", mergeinfo.InheritanceInherited, false, true, map[string]string{"noninh/sub": ""}},
		{"issue_3896_masks_ancestor", "masked/child", mergeinfo.InheritanceInherited, false, true, nil},
		{"issue_3896_descendants_skip_malformed_and_keep_siblings_and_grandchildren", "masked", mergeinfo.InheritanceExplicit, true, true, map[string]string{
			"masked":             "/valid:1-3",
			"masked/child/grand": "/grand:7",
			"masked/sibling":     "/sib:8",
		}},
	} {
		cat, mErr := snap.MergeinfoForPaths(ctx, []string{tc.path}, tc.mode, tc.descendants, tc.adjust)
		if mErr != nil {
			t.Fatalf("%s: %v", tc.name, mErr)
		}
		got := formatCatalogStrings(cat)
		if !maps.Equal(got, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Legacy Root.Mergeinfo contract still surfaces ErrMergeinfoParseError on malformed descendants.
	if _, legacyErr := snap.Mergeinfo(ctx, "/masked", true); !errors.Is(legacyErr, svn.ErrMergeinfoParseError) {
		t.Fatalf("legacy Root.Mergeinfo(/masked, true) = %v, want ErrMergeinfoParseError", legacyErr)
	}

	// Nearest-ancestor walk skips loading target properties while still populating targetNode.
	nearestSt, err := snap.walkMergeinfoAncestry(ctx, "/copy/f", mergeinfo.InheritanceNearestAncestor, true)
	if err != nil {
		t.Fatal(err)
	}
	if nearestSt.hasTarget || nearestSt.targetRaw != nil || nearestSt.targetNode.Kind != svn.NodeFile || !nearestSt.hasNearest || nearestSt.nearestPath != "/copy" {
		t.Fatalf("walkMergeinfoAncestry(NearestAncestor, /copy/f) = %+v, want target props skipped and targetNode/nearest populated", nearestSt)
	}

	// 3. Linear upgraded repository (LayoutLinear without minfo-cnt/minfo-here)
	// resolves inherited mergeinfo accurately via !trustCounts fallback.
	linDir := filepath.Join(t.TempDir(), "linear")
	linFS, err := Create(ctx, linDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	ltx, err := linFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr, err := ltx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeDir(ctx, "/branch"); err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeDir(ctx, "/branch/sub"); err != nil {
		t.Fatal(err)
	}
	if err = lr.ChangeNodeProp(ctx, "/branch", props.Mergeinfo, []byte("/trunk:1-2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, linFS)

	linRoot, err := os.OpenRoot(linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linRoot.Close() })
	if err = linRoot.Chmod("db/format", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = linRoot.WriteFile("db/format", []byte("8\nlayout linear\naddressing physical\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upFS, err := Open(ctx, linDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, upFS) })
	upR1, err := upFS.revisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	upCat, err := upR1.MergeinfoForPaths(ctx, []string{"/branch/sub"}, mergeinfo.InheritanceInherited, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := formatCatalogStrings(upCat); !maps.Equal(got, map[string]string{"branch/sub": "/trunk/sub:1-2"}) {
		t.Fatalf("upgraded linear MergeinfoForPaths = %v", got)
	}

	// Explicit mode on LayoutLinear does not load ancestor property representations.
	corruptRootCopy := *upR1
	corruptRootCopy.root.Properties = &Representation{Revision: 99, Item: 99, Length: 99, ExpandedSize: 99}
	expCat, err := corruptRootCopy.MergeinfoForPaths(ctx, []string{"/branch"}, mergeinfo.InheritanceExplicit, false, true)
	if err != nil {
		t.Fatalf("linear InheritanceExplicit with unreadable root props = %v, want nil", err)
	}
	if got := formatCatalogStrings(expCat); !maps.Equal(got, map[string]string{"branch": "/trunk:1-2"}) {
		t.Fatalf("linear InheritanceExplicit(/branch) = %v", got)
	}
}
