package delta

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestTreeBuilderBuildsSnapshot(t *testing.T) {
	ctx := context.Background()
	builder := NewTreeBuilder()
	if err := builder.SetTargetRevision(ctx, 7); err != nil {
		t.Fatal(err)
	}
	root, err := builder.OpenRoot(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	if changePropErr := root.ChangeProp(ctx, "root", []byte("yes")); changePropErr != nil {
		t.Fatal(changePropErr)
	}
	directory, err := root.AddDirectory(ctx, "trunk", &CopySource{Path: "/branches/a", Rev: 3})
	if err != nil {
		t.Fatal(err)
	}
	file, err := directory.AddFile(ctx, "trunk/readme", nil)
	if err != nil {
		t.Fatal(err)
	}
	if changePropErr := file.ChangeProp(ctx, "mime", []byte("text/plain")); changePropErr != nil {
		t.Fatal(changePropErr)
	}
	handler, err := file.ApplyTextDelta(ctx, &svn.EmptyMD5)
	if err != nil {
		t.Fatal(err)
	}
	checksum, err := SendContents([]byte("hello world"), handler)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(ctx, &checksum); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := builder.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	node := builder.Root().Children["trunk"].Children["readme"]
	if builder.TargetRevision != 7 || !bytes.Equal(node.Content, []byte("hello world")) || string(node.Props["mime"]) != "text/plain" {
		t.Fatalf("tree = %#v", builder.Root())
	}
	if !node.ContentChecksum.Equal(svn.Sum(svn.ChecksumMD5, node.Content)) {
		t.Fatalf("content checksum = %s", node.ContentChecksum.Hex())
	}
	if source := builder.Root().Children["trunk"].CopyFrom; source == nil || source.Path != "/branches/a" || source.Rev != 3 {
		t.Fatalf("copy source = %#v", source)
	}
}

func TestTreeBuilderOpenModifyDelete(t *testing.T) {
	ctx := context.Background()
	builder := NewTreeBuilder()
	root, _ := builder.OpenRoot(ctx, 0)
	file, _ := root.AddFile(ctx, "file", nil)
	handler, _ := file.ApplyTextDelta(ctx, nil)
	_, _ = SendContents([]byte("old"), handler)
	file, err := root.OpenFile(ctx, "file", 1)
	if err != nil {
		t.Fatal(err)
	}
	handler, err = file.ApplyTextDelta(ctx, new(svn.Sum(svn.ChecksumMD5, []byte("old"))))
	if err != nil {
		t.Fatal(err)
	}
	_, err = SendString("old", "new contents", handler)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.DeleteEntry(ctx, "file", 1); err != nil {
		t.Fatal(err)
	}
	if len(builder.Root().Children) != 0 {
		t.Fatal("file was not deleted")
	}
}

func TestTreeBuilderRejectsInvalidOperations(t *testing.T) {
	ctx := context.Background()
	builder := NewTreeBuilder()
	root, _ := builder.OpenRoot(ctx, 0)
	file, err := root.AddFile(ctx, "file", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.AddFile(ctx, "file", nil); err == nil {
		t.Fatal("accepted duplicate file")
	}
	if _, err := root.OpenFile(ctx, "missing", 0); err == nil {
		t.Fatal("opened missing file")
	}
	badKind := svn.Checksum{Kind: svn.ChecksumKind(255)}
	if _, err := file.ApplyTextDelta(ctx, &badKind); !errors.Is(err, svn.ErrBadChecksumKind) {
		t.Fatalf("base checksum error = %v", err)
	}
	wrong := svn.Sum(svn.ChecksumMD5, []byte("wrong"))
	if _, err := file.ApplyTextDelta(ctx, &wrong); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("base checksum error = %v", err)
	}
	if err := file.Close(ctx, &wrong); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("result checksum error = %v", err)
	}
}

func TestTreeBuilderNilGuardsAndMalformedWindows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Nil *TreeBuilder receiver never panics.
	var nilBuilder *TreeBuilder
	if nilBuilder.Root() != nil {
		t.Fatal("nil Root() should return nil")
	}
	if err := nilBuilder.SetTargetRevision(ctx, 1); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil SetTargetRevision = %v", err)
	}
	if _, err := nilBuilder.OpenRoot(ctx, 1); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil OpenRoot = %v", err)
	}
	if err := nilBuilder.CloseEdit(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil CloseEdit = %v", err)
	}
	if err := nilBuilder.AbortEdit(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil AbortEdit = %v", err)
	}

	// Caller-supplied root with nil Children and Props maps initializes lazily.
	builder := NewTreeBuilderFrom(&TreeNode{Kind: svn.NodeDir})
	root, err := builder.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeProp(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = root.AbsentDirectory(ctx, "abs-dir"); err != nil {
		t.Fatal(err)
	}
	if err = root.AbsentFile(ctx, "abs-file"); err != nil {
		t.Fatal(err)
	}
	if _, err = root.AddDirectory(ctx, "sub", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = root.AddDirectory(ctx, "sub", nil); !errors.Is(err, svn.ErrFSAlreadyExists) {
		t.Fatalf("duplicate AddDirectory = %v, want ErrFSAlreadyExists", err)
	}
	if _, err = root.OpenFile(ctx, "sub", 0); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("OpenFile on dir = %v, want ErrFSNotFile", err)
	}
	if err = root.DeleteEntry(ctx, "missing", 0); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("DeleteEntry missing = %v, want ErrFSNotFound", err)
	}

	file, err := root.AddFile(ctx, "f", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = root.OpenDirectory(ctx, "f", 0); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("OpenDirectory on file = %v, want ErrFSNotDirectory", err)
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Negative SourceLength must fail with ErrSvndiffInvalidOps, not panic on slice bounds.
	if err = handler.Window(&Window{SourceLength: -1}); !errors.Is(err, svn.ErrSvndiffInvalidOps) {
		t.Fatalf("negative SourceLength = %v, want ErrSvndiffInvalidOps", err)
	}
	// Multi-window reconstruction reuses target capacity via ApplyWindowInto.
	if err = handler.Window(&Window{TargetLength: 3, Ops: []Op{{Kind: OpNew, Length: 3}}, NewData: []byte("abc")}); err != nil {
		t.Fatal(err)
	}
	if err = handler.Window(&Window{TargetLength: 3, Ops: []Op{{Kind: OpNew, Length: 3}}, NewData: []byte("def")}); err != nil {
		t.Fatal(err)
	}
	// Nil window closes the handler cleanly; a second Close reports errTreeTextDeltaReclosed.
	if err = handler.Window(nil); err != nil {
		t.Fatalf("Window(nil) = %v", err)
	}
	if err = handler.Close(); !errors.Is(err, errTreeTextDeltaReclosed) {
		t.Fatalf("second Close = %v, want errTreeTextDeltaReclosed", err)
	}
	if got := string(builder.Root().Children["f"].Content); got != "abcdef" {
		t.Fatalf("content = %q, want %q", got, "abcdef")
	}
}

func TestTreeBuilderLifecyclePathValidationAbsentIsolationAndClone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-directory root is rejected; zero-Kind root normalizes to NodeDir.
	fileRootBuilder := NewTreeBuilderFrom(&TreeNode{Kind: svn.NodeFile})
	if _, err := fileRootBuilder.OpenRoot(ctx, 0); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("OpenRoot(NodeFile) = %v, want ErrFSNotDirectory", err)
	}
	zeroKindBuilder := NewTreeBuilderFrom(&TreeNode{})
	if zeroKindBuilder.Root().Kind != svn.NodeDir {
		t.Fatalf("zeroKindBuilder.Root().Kind = %v, want NodeDir", zeroKindBuilder.Root().Kind)
	}

	// 2. Empty, root, "..", and NUL paths are rejected with ErrFSPathSyntax;
	// absent entries cannot be reopened via OpenDirectory/OpenFile.
	b := NewTreeBuilder()
	root, err := b.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/", ".", "..", "../x", "a/../b", "a\x00b"} {
		if _, err = root.AddDirectory(ctx, bad, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("AddDirectory(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = root.AddFile(ctx, bad, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("AddFile(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = root.DeleteEntry(ctx, bad, 0); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("DeleteEntry(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = root.AbsentDirectory(ctx, bad); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("AbsentDirectory(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = root.AbsentFile(ctx, bad); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("AbsentFile(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}
	if err = root.AbsentDirectory(ctx, "hidden-dir"); err != nil {
		t.Fatal(err)
	}
	if err = root.AbsentFile(ctx, "hidden-file"); err != nil {
		t.Fatal(err)
	}
	if _, err = root.OpenDirectory(ctx, "hidden-dir", 0); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OpenDirectory(absent) = %v, want ErrFSNotFound", err)
	}
	if _, err = root.OpenFile(ctx, "hidden-file", 0); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OpenFile(absent) = %v, want ErrFSNotFound", err)
	}

	// 3. SetCopyBase defensively clones contents, and TreeNode.Clone isolates snapshots.
	f, err := root.AddFile(ctx, "copied.txt", &CopySource{Path: "/src.txt", Rev: 2})
	if err != nil {
		t.Fatal(err)
	}
	seedBytes := []byte("pristine")
	seedProps := svn.Props{"k": []byte("v")}
	f.(*treeFile).SetCopyBase(seedBytes, seedProps)
	seedBytes[0] = 'X'
	seedProps["k"][0] = 'Z'
	if string(b.Root().Children["copied.txt"].Content) != "pristine" || string(b.Root().Children["copied.txt"].Props["k"]) != "v" {
		t.Fatalf("SetCopyBase aliased caller buffers: %+v", b.Root().Children["copied.txt"])
	}
	if err = f.Close(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// Post-Close FileEditor mutations must fail with errTreeEditorClosed, and
	// SetCopyBase must be a no-op after file.Close.
	if err = f.ChangeProp(ctx, "late", []byte("1")); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("post-Close file.ChangeProp = %v, want errTreeEditorClosed", err)
	}
	f.(*treeFile).SetCopyBase([]byte("overwritten"), svn.Props{"k": []byte("bad")})
	if string(b.Root().Children["copied.txt"].Content) != "pristine" || string(b.Root().Children["copied.txt"].Props["k"]) != "v" {
		t.Fatalf("post-Close SetCopyBase mutated closed file: %+v", b.Root().Children["copied.txt"])
	}

	snap := b.Root().Clone()
	if (*TreeNode)(nil).Clone() != nil {
		t.Fatal("nil TreeNode.Clone() must return nil")
	}
	if err = root.DeleteEntry(ctx, "copied.txt", 0); err != nil {
		t.Fatal(err)
	}
	if snap.Children["copied.txt"] == nil || string(snap.Children["copied.txt"].Content) != "pristine" {
		t.Fatalf("TreeNode.Clone was mutated by subsequent edit: %+v", snap)
	}

	if err = root.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeProp(ctx, "after-dir-close", []byte("x")); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("post-Close dir.ChangeProp = %v, want errTreeEditorClosed", err)
	}
	if err = b.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = b.CloseEdit(ctx); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("second CloseEdit = %v, want errTreeEditorClosed", err)
	}
	if err = b.SetTargetRevision(ctx, 99); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("SetTargetRevision after CloseEdit = %v, want errTreeEditorClosed", err)
	}

	// 4. AbortEdit immediately blocks open handles and in-flight WindowHandlers.
	abortedBuilder := NewTreeBuilder()
	aRoot, _ := abortedBuilder.OpenRoot(ctx, 0)
	aFile, _ := aRoot.AddFile(ctx, "inflight.txt", nil)
	aWH, _ := aFile.ApplyTextDelta(ctx, nil)
	_ = abortedBuilder.AbortEdit(ctx)
	if err = aWH.Window(&Window{TargetLength: 1, Ops: []Op{{Kind: OpNew, Length: 1}}, NewData: []byte("a")}); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("Window after AbortEdit = %v, want errTreeEditorClosed", err)
	}
	if err = aWH.Close(); !errors.Is(err, errTreeEditorClosed) {
		t.Fatalf("WindowHandler.Close after AbortEdit = %v, want errTreeEditorClosed", err)
	}
}
