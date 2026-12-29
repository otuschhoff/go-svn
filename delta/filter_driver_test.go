package delta

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestDepthFilterMatrix(t *testing.T) {
	tests := []struct {
		depth svn.Depth
		want  []string
	}{
		{svn.Depth(99), nil},
		{svn.DepthUnknown, []string{"dir", "dir/nested", "file"}},
		{svn.DepthExclude, nil},
		{svn.DepthEmpty, nil},
		{svn.DepthFiles, []string{"file"}},
		{svn.DepthImmediates, []string{"dir", "file"}},
		{svn.DepthInfinity, []string{"dir", "dir/nested", "file"}},
	}
	for _, test := range tests {
		t.Run(test.depth.String(), func(t *testing.T) {
			builder := NewTreeBuilder()
			editor := DepthFilter(builder, test.depth, "")
			ctx := context.Background()
			root, _ := editor.OpenRoot(ctx, 0)
			directory, err := root.AddDirectory(ctx, "dir", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = directory.AddFile(ctx, "dir/nested", nil)
			_, _ = root.AddFile(ctx, "file", nil)
			var got []string
			if node := builder.Root().Children["dir"]; node != nil {
				got = append(got, "dir")
				if node.Children["nested"] != nil {
					got = append(got, "dir/nested")
				}
			}
			if builder.Root().Children["file"] != nil {
				got = append(got, "file")
			}
			if strings.Join(got, ",") != strings.Join(test.want, ",") {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestDepthFilterReachesNestedTarget(t *testing.T) {
	builder := NewTreeBuilder()
	editor := DepthFilter(builder, svn.DepthEmpty, "parent/target")
	ctx := context.Background()
	root, _ := editor.OpenRoot(ctx, 0)
	parent, err := root.AddDirectory(ctx, "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	target, err := parent.AddDirectory(ctx, "parent/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.ChangeProp(ctx, "included", []byte("yes")); err != nil {
		t.Fatal(err)
	}
	_, _ = target.AddFile(ctx, "parent/target/excluded", nil)
	node := builder.Root().Children["parent"].Children["target"]
	if node == nil || string(node.Props["included"]) != "yes" || node.Children["excluded"] != nil {
		t.Fatalf("filtered tree = %#v", builder.Root())
	}
}

func TestDepthFilterReportsAbsentChildrenOfIncludedParent(t *testing.T) {
	builder := NewTreeBuilder()
	editor := DepthFilter(builder, svn.DepthEmpty, "")
	ctx := context.Background()
	root, _ := editor.OpenRoot(ctx, 0)
	if err := root.AbsentDirectory(ctx, "missing-dir"); err != nil {
		t.Fatal(err)
	}
	if err := root.AbsentFile(ctx, "missing-file"); err != nil {
		t.Fatal(err)
	}
	if !builder.Root().Children["missing-dir"].Absent || !builder.Root().Children["missing-file"].Absent {
		t.Fatalf("absent children = %#v", builder.Root().Children)
	}
}

func TestPathDriverOrdering(t *testing.T) {
	var trace bytes.Buffer
	editor := Trace(&trace, Noop())
	root, _ := editor.OpenRoot(context.Background(), 1)
	err := PathDriver(context.Background(), root, []string{"z/file", "a/b/two", "a/one"}, 1, func(ctx context.Context, parent DirEditor, path string) (DirEditor, error) {
		_, err := parent.OpenFile(ctx, path, 1)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"open-root 1", "open-directory a 1", "open-directory a/b 1", "open-file a/b/two 1",
		"close-directory", "open-file a/one 1", "close-directory", "open-directory z 1",
		"open-file z/file 1", "close-directory", "",
	}, "\n")
	if trace.String() != want {
		t.Fatalf("trace:\n%s\nwant:\n%s", trace.String(), want)
	}
}

func TestPathDriverKeepsReturnedDirectoryOpen(t *testing.T) {
	var trace bytes.Buffer
	editor := Trace(&trace, Noop())
	root, _ := editor.OpenRoot(context.Background(), 1)
	err := PathDriver(context.Background(), root, []string{"a", "a/file"}, 1, func(ctx context.Context, parent DirEditor, path string) (DirEditor, error) {
		if path == "a" {
			return parent.OpenDirectory(ctx, path, 1)
		}
		_, err := parent.OpenFile(ctx, path, 1)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"open-root 1", "open-directory a 1", "open-file a/file 1", "close-directory", ""}, "\n")
	if trace.String() != want {
		t.Fatalf("trace:\n%s\nwant:\n%s", trace.String(), want)
	}
}

func TestPathDriverUsesDirectoryRevisions(t *testing.T) {
	var trace bytes.Buffer
	editor := Trace(&trace, Noop())
	root, _ := editor.OpenRoot(context.Background(), 1)
	revisions := map[string]svn.Revnum{"a": 3, "a/b": 7}
	err := PathDriverRevisions(context.Background(), root, []string{"a/b/file"}, func(path string) svn.Revnum {
		return revisions[path]
	}, func(ctx context.Context, parent DirEditor, path string) (DirEditor, error) {
		_, err := parent.OpenFile(ctx, path, 9)
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"open-root 1", "open-directory a 3", "open-directory a/b 7", "open-file a/b/file 9",
		"close-directory", "close-directory", "",
	}, "\n")
	if trace.String() != want {
		t.Fatalf("trace:\n%s\nwant:\n%s", trace.String(), want)
	}
}

func TestPathDriverRejectsInvalidTargets(t *testing.T) {
	t.Parallel()
	root, _ := Noop().OpenRoot(t.Context(), 1)
	callback := func(context.Context, DirEditor, string) (DirEditor, error) { return nil, nil }
	for _, paths := range [][]string{{""}, {"/"}, {"."}, {"a", "a"}, {"a", "./a/"}} {
		if err := PathDriver(t.Context(), root, paths, 1, callback); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("PathDriver(%q) = %v, want ErrIncorrectParams", paths, err)
		}
	}
	for _, bad := range []string{"..", "../escape", "a/../b", "a/..", "a\x00b"} {
		if err := PathDriver(t.Context(), root, []string{"ok/first", bad}, 1, callback); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("PathDriver(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}

	// Upfront atomic validation: neither root nor callback may be invoked when
	// a later entry is duplicate or malformed.
	spy := &countingEditor{}
	spyRoot, _ := spy.OpenRoot(t.Context(), 1)
	spy.calls = 0
	cbCalls := 0
	err := PathDriver(t.Context(), spyRoot, []string{"a/valid", "z/dup", "./z//dup/"}, 1, func(context.Context, DirEditor, string) (DirEditor, error) {
		cbCalls++
		return nil, nil
	})
	if !errors.Is(err, svn.ErrIncorrectParams) || spy.calls != 0 || cbCalls != 0 {
		t.Fatalf("duplicate atomic check: err=%v, spy.calls=%d, cbCalls=%d", err, spy.calls, cbCalls)
	}
}

func TestPathDriverSubtreeCompareWithHyphenSibling(t *testing.T) {
	t.Parallel()
	// ASCII '-' (0x2d) < '/' (0x2f), so naive byte sorting would place "a-b"
	// before "a/b"; svn_path_compare_paths compares component-by-component
	// ("a" < "a-b") so the entire "a/" subtree visits together before "a-b".
	var trace bytes.Buffer
	ed := Trace(&trace, Noop())
	root, _ := ed.OpenRoot(t.Context(), 1)
	err := PathDriver(t.Context(), root, []string{"a-b/file", "a/z", "a/b"}, 1, func(ctx context.Context, parent DirEditor, p string) (DirEditor, error) {
		_, fErr := parent.OpenFile(ctx, p, 1)
		return nil, fErr
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"open-root 1",
		"open-directory a 1",
		"open-file a/b 1",
		"open-file a/z 1",
		"close-directory",
		"open-directory a-b 1",
		"open-file a-b/file 1",
		"close-directory",
		"",
	}, "\n")
	if trace.String() != want {
		t.Fatalf("trace:\n%s\nwant:\n%s", trace.String(), want)
	}
}

func TestDepthFilterExcludeAndTargetScopeIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. DepthExclude suppresses root ChangeProp, AbsentDirectory, AbsentFile, and DeleteEntry.
	exclBuilder := NewTreeBuilder()
	exclEd := DepthFilter(exclBuilder, svn.DepthExclude, "")
	exclRoot, err := exclEd.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = exclRoot.ChangeProp(ctx, "leaked", []byte("no"))
	_ = exclRoot.AbsentDirectory(ctx, "abs-dir")
	_ = exclRoot.AbsentFile(ctx, "abs-file")
	_ = exclRoot.DeleteEntry(ctx, "gone", 1)
	if len(exclBuilder.Root().Props) != 0 || len(exclBuilder.Root().Children) != 0 {
		t.Fatalf("DepthExclude leaked edits into root: %+v", exclBuilder.Root())
	}

	// 2. Scoped target="parent/target" suppresses ancestor ChangeProp and
	// out-of-target Absent* siblings while preserving target ChangeProp and
	// Absent* inside (or equal to) target.
	scopedBuilder := NewTreeBuilder()
	scopedEd := DepthFilter(scopedBuilder, svn.DepthEmpty, "parent/target")
	sRoot, err := scopedEd.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = sRoot.ChangeProp(ctx, "root-leak", []byte("no"))
	_ = sRoot.AbsentDirectory(ctx, "root-sibling")
	parent, err := sRoot.AddDirectory(ctx, "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = parent.ChangeProp(ctx, "parent-leak", []byte("no"))
	_ = parent.AbsentFile(ctx, "parent/sibling-leak")
	target, err := parent.AddDirectory(ctx, "parent/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = target.ChangeProp(ctx, "target-ok", []byte("yes"))
	_ = target.AbsentFile(ctx, "parent/target/secret")

	if len(scopedBuilder.Root().Props) != 0 || scopedBuilder.Root().Children["root-sibling"] != nil {
		t.Fatalf("root leaked: %+v", scopedBuilder.Root())
	}
	parentNode := scopedBuilder.Root().Children["parent"]
	if len(parentNode.Props) != 0 || parentNode.Children["sibling-leak"] != nil {
		t.Fatalf("parent leaked: %+v", parentNode)
	}
	targetNode := parentNode.Children["target"]
	if string(targetNode.Props["target-ok"]) != "yes" || targetNode.Children["secret"] == nil || !targetNode.Children["secret"].Absent {
		t.Fatalf("target missing expected edits: %+v", targetNode)
	}

	// 3. Absent target itself (reported on its parent directory) passes through.
	absentTargetBuilder := NewTreeBuilder()
	absentTargetEd := DepthFilter(absentTargetBuilder, svn.DepthEmpty, "parent/target")
	atRoot, _ := absentTargetEd.OpenRoot(ctx, 0)
	atParent, _ := atRoot.AddDirectory(ctx, "parent", nil)
	if err = atParent.AbsentFile(ctx, "parent/target"); err != nil {
		t.Fatal(err)
	}
	if got := absentTargetBuilder.Root().Children["parent"].Children["target"]; got == nil || !got.Absent {
		t.Fatalf("expected absent target to pass through, got %+v", got)
	}
}
