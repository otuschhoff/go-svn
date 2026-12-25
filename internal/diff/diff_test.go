package diff

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestUnifiedContextAndRanges(t *testing.T) {
	oldData := []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	newData := []byte("one\ntwo changed\nthree\nfour\nfive\nsix\nseven\neight changed\nnine\n")
	want := "--- old\n+++ new\n@@ -1,9 +1,9 @@\n one\n-two\n+two changed\n three\n four\n five\n six\n seven\n-eight\n+eight changed\n nine\n"
	if got := string(Unified(oldData, newData, "old", "new", Options{})); got != want {
		t.Fatalf("unified diff:\n%s\nwant:\n%s", got, want)
	}
}

func TestUnifiedSeparatesHunksWithoutSharedContext(t *testing.T) {
	const lines = "a\n1\n2\n3\n4\nb\n"
	changed := strings.NewReplacer("a", "A", "b", "B").Replace(lines)
	for contextLines, want := range []int{2, 2, 2, 1} {
		got := string(Unified([]byte(lines), []byte(changed), "old", "new", Options{ContextSet: true, ContextLines: contextLines}))
		if strings.Count(got, "@@ -") != want {
			t.Errorf("%d lines of context, want %d hunks:\n%s", contextLines, want, got)
		}
	}
}

func TestOperationsHonorWhitespaceAndEOL(t *testing.T) {
	if got := Unified([]byte("a  b\r\n"), []byte("a b\n"), "old", "new", Options{}); len(got) == 0 {
		t.Fatal("exact diff ignored whitespace and EOL changes")
	}
	if got := Unified([]byte("a  b\r\n"), []byte("a b\n"), "old", "new", Options{IgnoreSpaceChange: true, IgnoreEOL: true}); len(got) != 0 {
		t.Fatalf("ignored diff=%q", got)
	}
}

func TestSnakeTie(t *testing.T) {
	a, b := []byte("a\nb\n"), []byte("b\na\n")
	if got := string(Unified(a, b, "a", "b", Options{})); got != "--- a\n+++ b\n@@ -1,2 +1,2 @@\n+b\n a\n-b\n" {
		t.Fatal(got)
	}
	if got := CarryOrigins(a, b, []int{1, 1}, 2, Options{}); !reflect.DeepEqual(got, []int{2, 1}) {
		t.Fatal(got)
	}
}

func TestLargeDiff(t *testing.T) {
	tail := strings.Repeat("line\n", 20000)
	a, b := []byte("a\n"+tail), []byte("b\n"+tail)
	if got := Operations(a, b, Options{}); len(got) != 20002 {
		t.Fatal(len(got))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := operations(ctx, a, b, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCarryOrigins(t *testing.T) {
	origins := CarryOrigins([]byte("one\ntwo\n"), []byte("one\nchanged\nthree\n"), []int{1, 1}, 2, Options{})
	if !reflect.DeepEqual(origins, []int{1, 2, 2}) {
		t.Fatalf("origins=%v", origins)
	}
}

func TestUnifiedPropertyFormat(t *testing.T) {
	got := string(UnifiedProperty(nil, []byte("alpha\nbeta")))
	want := "## -0,0 +1,2 ##\n+alpha\n+beta\n\\ No newline at end of property\n"
	if got != want {
		t.Fatalf("property diff:\n%s\nwant:\n%s", got, want)
	}
}

type failingWriter struct {
	remaining int
	err       error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.remaining--
	if w.remaining <= 0 {
		return 0, w.err
	}
	return len(p), nil
}

func TestWriteUnifiedStopsOnWriterError(t *testing.T) {
	// Fail each write in turn: file header, hunk header, prefix, line, missing EOL marker.
	for n := 1; n <= 5; n++ {
		w := &failingWriter{remaining: n, err: errors.New("stop diff")}
		err := WriteUnified(t.Context(), w, nil, []byte("a"), "old", "new", Options{}, nil)
		if !errors.Is(err, w.err) || errors.Unwrap(err) != nil || w.remaining != 0 {
			t.Fatalf("write %d: got %+v, remaining %d", n, err, w.remaining)
		}
	}
}
