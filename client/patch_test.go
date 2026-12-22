package client

import (
	"bytes"
	"context"
	"testing"
)

func TestPatchHunks(t *testing.T) {
	p, err := parsePatch("--- a\n+++ a\n@@ -1 +1 @@\n-old\n+new\n\\ No newline at end of file\n", PatchOptions{})
	if err != nil || len(p) != 1 || len(p[0].hunks[""]) != 1 {
		t.Fatal(p, err)
	}
	got, events := applyHunks("prefix\nold\n", true, p[0].hunks[""], false)
	if got != "prefix\nnew" || events[0].line != 2 {
		t.Fatal(got, events)
	}
	got, events = applyHunks("wrong\n", true, p[0].hunks[""], false)
	if got != "wrong\n" || events[0].state != 'C' {
		t.Fatal(got, events)
	}
}

func TestPatchBinary(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("diff --git a/x b/x\n")
	if err := writeBinaryPatch(context.Background(), &b, []byte("old"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	p, err := parsePatch(b.String(), PatchOptions{ReverseDiff: true})
	if err != nil || len(p) != 1 || string(p[0].binary[0].data) != "old" {
		t.Fatal(p, err)
	}
	b.WriteString("Index: link\ndiff --git a/link b/link\nindex f3a34851..58dad0c2 120644\n--- a/link\n+++ b/link\n@@ -1 +1 @@\n-old\n+new\n")
	p, err = parsePatch(b.String(), PatchOptions{})
	if err != nil || len(p) != 2 || !symlinkMode(p[1].oldMode) || len(p[1].hunks[""]) != 1 {
		t.Fatal(p, err)
	}
	if _, err = parsePatch("diff --git a/x b/x\nGIT binary patch\nliteral 3\nA!!!!!\n", PatchOptions{}); err == nil {
		t.Fatal("accepted corrupt binary")
	}
}

func TestPatchGitDelta(t *testing.T) {
	// git diff --no-index --binary: insert six bytes into a 1 KiB file.
	const diff = `diff --git a/x b/x
index c8b49c8cd518e58491924bfc364ff26e01a85009..8e1cb6fd6ec21523ae050c169a7d2b7be0babdc5 100644
GIT binary patch
delta 17
YcmZqRXye!*#>|$PSDac@GEwXm052y73;+NC

delta 10
RcmZqUXyDi&#ynB%6#x+_191QV
`
	p, err := parsePatch(diff, PatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	src := make([]byte, 1024)
	for i := range src {
		src[i] = byte(i)
	}
	before := string(src)
	after := before[:790] + "insert" + before[790:]
	for i, pair := range [][2]string{{before, after}, {after, before}} {
		if got, err := p[0].binary[i].apply(pair[0]); err != nil || got != pair[1] {
			t.Fatalf("delta %d: length %d, %v", i, len(got), err)
		}
	}
	for _, data := range [][]byte{{1, 1, 0}, {1, 1, 0x91, 1, 1}, {1, 1, 2, 'a'}, {1, 1, 0x80}} {
		if _, err := (binaryBlock{delta: true, data: data}).apply("x"); err == nil {
			t.Errorf("accepted invalid delta %x", data)
		}
	}
}

func TestPatchMergeinfo(t *testing.T) {
	if !prettyMergeinfo("   Merged /trunk:r4-6,9\n") || prettyMergeinfo("   Merged /trunk:rbad") {
		t.Fatal("pretty mergeinfo")
	}
	patch := "--- d\n+++ d\nProperty changes on: d\nModified: svn:mergeinfo\n## -1 +1 ##\n-/trunk:1-3\n+/trunk:1-5\n"
	p, err := parsePatch(patch, PatchOptions{ReverseDiff: true})
	if err != nil || len(p) != 1 {
		t.Fatal(err)
	}
	if got, _ := applyHunks("/trunk:1-5", true, p[0].hunks["svn:mergeinfo"], false); got != "/trunk:1-3\n" {
		t.Fatal(got)
	}
}

func TestPatchMalformedHeader(t *testing.T) {
	for _, header := range []string{"@@ -1 +2 ##", "@@ -99999999999999999999999 +1 @@", "@@ -x +1 @@"} {
		p, err := parsePatch("--- x\n+++ x\n"+header+"\n-old\n+new\n", PatchOptions{})
		if err == nil && len(p) > 0 && len(p[0].hunks) > 0 {
			t.Errorf("accepted %q", header)
		}
	}
}

func FuzzPatch(f *testing.F) {
	f.Add("--- x\n+++ x\n@@ -1 +1 @@\n-x\n+y\n")
	f.Add("diff --git a/a b/a\nGIT binary patch\nliteral 1\nA!!!!!\n")
	f.Fuzz(func(_ *testing.T, s string) {
		for _, reverse := range []bool{false, true} {
			patches, _ := parsePatch(s, PatchOptions{ReverseDiff: reverse, IgnoreWhitespace: true})
			for _, p := range patches {
				applyHunks("x\ny\n", true, p.hunks[""], true)
			}
		}
	})
}
