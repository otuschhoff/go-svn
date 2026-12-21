package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

type failingDiffWriter struct {
	remaining int
	failed    bool
	retried   bool
}

func (w *failingDiffWriter) Write(p []byte) (int, error) {
	if w.failed {
		w.retried = true
		return 0, io.ErrClosedPipe
	}
	if len(p) > w.remaining {
		w.failed = true
		return w.remaining, io.ErrUnexpectedEOF
	}
	w.remaining -= len(p)
	return len(p), nil
}

func TestDiffBadChecksums(t *testing.T) {
	for _, base := range []bool{true, false} {
		e := &diffEditor{text: true, files: make(map[*os.File]bool)}
		root, err := e.OpenRoot(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		f, err := root.AddFile(t.Context(), "file", nil)
		if err != nil {
			t.Fatal(err)
		}
		bad := svn.Sum(svn.ChecksumMD5, []byte("wrong"))
		if base {
			_, err = f.ApplyTextDelta(t.Context(), &bad)
		} else {
			if _, err = f.ApplyTextDelta(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			err = f.Close(t.Context(), &bad)
		}
		if !errors.Is(err, svn.ErrChecksumMismatch) {
			t.Errorf("base=%v: %v", base, err)
		}
		if err = e.AbortEdit(t.Context()); err != nil || len(e.files) != 0 {
			t.Fatal(err, len(e.files))
		}
	}
}

// Apache tests/cmdline/patch_tests.py:5782-5810.
func TestBinaryPatch(t *testing.T) {
	old := []byte("This is the file 'iota'.\n")
	next := append(bytes.Clone(old), []byte("\x00\x82\x83\x84\x85\x86\x87nsomething\nelse\xff")...)
	var out bytes.Buffer
	if err := writeBinaryPatch(context.Background(), &out, old, next); err != nil {
		t.Fatal(err)
	}
	const want = "GIT binary patch\nliteral 48\nzc$^E#$ShU>qLPeMg|y6^R0Z|S{E|d<JuZf(=9bpB_PpZ!+|-hc%)E52)STkf{{Wp*\nB5)uFa\n\nliteral 25\nec$^E#$ShU>qLPeMg|y6^R0Z|S{E|d<JuU!m{s;*G\n"
	if out.String() != want {
		t.Fatalf("%q", out.String())
	}
	for i := range len(want) {
		w := &failingDiffWriter{remaining: i}
		if err := writeBinaryPatch(context.Background(), w, old, next); !errors.Is(err, io.ErrUnexpectedEOF) || w.retried {
			t.Fatalf("offset %d: %v", i, err)
		}
	}
}

func TestMergeinfoHunk(t *testing.T) {
	var out bytes.Buffer
	err := emitPropertyDiff(t.Context(), &out, ".", svn.Props{"svn:mergeinfo": []byte("/a:1")}, svn.Props{"svn:mergeinfo": []byte("/b:2\n/c:3")})
	if err != nil || !strings.Contains(out.String(), "## -0,1 +0,2 ##\n") {
		t.Fatalf("%v: %s", err, out.String())
	}
}

func TestEmptyPropertyMembership(t *testing.T) {
	if equalProps(svn.Props{"a": {}}, svn.Props{"b": {}}) {
		t.Fatal("different empty properties considered equal")
	}
}

func TestDiffWriteError(t *testing.T) {
	emit := func(w io.Writer) error {
		for _, n := range []diffNode{
			{kind: svn.NodeFile, content: []byte("line\n")},
			{kind: svn.NodeFile, content: []byte{0, 1}, properties: svn.Props{"svn:mime-type": []byte("application/octet-stream")}},
		} {
			if err := emitDiffNode(t.Context(), w, "file", diffNode{}, n, 0, 1, DiffOptions{}, nil); err != nil {
				return err
			}
		}
		return nil
	}
	var patch bytes.Buffer
	if err := emit(&patch); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"Index:", "@@", "Cannot display", "Property changes", "Added:", "##"} {
		offset := strings.Index(patch.String(), section)
		if offset < 0 {
			t.Fatalf("missing %s", section)
		}
		w := &failingDiffWriter{remaining: offset + 1}
		if err := emit(w); !errors.Is(err, io.ErrUnexpectedEOF) || w.retried {
			t.Errorf("%s: got %v, retried=%v, want first write error", section, err, w.retried)
		}
	}
}

func TestEmitDiffLabelsAbsentSidesAsNonexistent(t *testing.T) {
	var output bytes.Buffer
	if err := emitDiffNode(t.Context(), &output, "deleted", diffNode{kind: svn.NodeFile, content: []byte("old\n")}, diffNode{}, 1, 2, DiffOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := emitDiffNode(t.Context(), &output, "added", diffNode{}, diffNode{kind: svn.NodeFile, content: []byte("new\n")}, 1, 2, DiffOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"--- added\t(nonexistent)\n+++ added\t(revision 2)\n",
		"--- deleted\t(revision 1)\n+++ deleted\t(nonexistent)\n",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("diff does not contain %q:\n%s", expected, output.String())
		}
	}
}

func TestGitLinkModeChange(t *testing.T) {
	file := diffNode{kind: svn.NodeFile, content: []byte("ordinary\n")}
	link := diffNode{kind: svn.NodeFile, content: []byte("link target"), properties: svn.Props{"svn:special": []byte("*")}}
	var buf bytes.Buffer
	if err := emitDiffNode(t.Context(), &buf, "iota", file, link, 1, 2, DiffOptions{Git: true}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "old mode 100644\nnew mode 120644\n") || !strings.Contains(buf.String(), "+target\n") {
		t.Fatal(buf.String())
	}
}

func TestGitLinkIndex(t *testing.T) {
	link := func(name string) diffNode {
		return diffNode{kind: svn.NodeFile, content: []byte("link " + name), properties: svn.Props{"svn:special": []byte("*")}}
	}
	var buf bytes.Buffer
	if err := emitDiffNode(t.Context(), &buf, "link", link("iota"), link("A/mu"), 1, 2, DiffOptions{Git: true}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "index 3ef26e44..33e5b38c 120644\n") || !strings.Contains(buf.String(), "-iota\n") {
		t.Fatal(buf.String())
	}
}

func TestEmitGitDiffAndPatchCompatible(t *testing.T) {
	right := diffNode{kind: svn.NodeFile, content: []byte("echo ok\n"), repositoryPath: "trunk/script", properties: svn.Props{"svn:executable": []byte("*")}}
	var output bytes.Buffer
	if err := emitDiffNode(t.Context(), &output, "script", diffNode{}, right, 1, svn.InvalidRevnum, DiffOptions{Git: true}, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"diff --git a/trunk/script b/trunk/script\n",
		"new file mode 100755\n",
		"--- a/trunk/script\t(nonexistent)\n+++ b/trunk/script\t(working copy)\n",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("git diff does not contain %q:\n%s", expected, output.String())
		}
	}

	output.Reset()
	if err := emitDiffNode(t.Context(), &output, ".", diffNode{kind: svn.NodeDir}, diffNode{kind: svn.NodeDir, properties: svn.Props{"custom:p": []byte("value")}}, 1, 2, DiffOptions{PatchCompatible: true}, nil); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatalf("patch-compatible property output=%q", output.String())
	}
}

func TestSafeExternalDiffPathAndEmptyCommand(t *testing.T) {
	if got := safeExternalDiffPath("-flag.txt"); got != "./-flag.txt" {
		t.Fatalf("got %q, want ./-flag.txt", got)
	}
	if got := safeExternalDiffPath("normal.txt"); got != "normal.txt" {
		t.Fatalf("got %q, want normal.txt", got)
	}
	var out bytes.Buffer
	if err := (DiffOptions{}).externalDiff(t.Context(), &out, "a", "b", diffNode{}, diffNode{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("empty external diff err = %v, want ErrIncorrectParams", err)
	}
}

func TestEmitPropertyDiffRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	err := emitPropertyDiff(ctx, &out, ".", svn.Props{"a": []byte("1")}, svn.Props{"a": []byte("2")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
