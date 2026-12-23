package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestDiffReplacedByLocalCopy(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), ".")
	runCLI(t, "mkdir", "d", "e")
	for _, name := range []string{"f", "g", "d/x", "d/y", "e/x", "e/z"} {
		if err = os.WriteFile(filepath.FromSlash(name), []byte(strings.ReplaceAll(name, "/", "")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", name)
	}
	runCLI(t, "ci", "-m1")
	runCLI(t, "up")
	runCLI(t, "rm", "f", "d")
	runCLI(t, "cp", "g", "f")
	runCLI(t, "cp", "e", "d")
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"diff"}, `Index: d/x
===================================================================
--- d/x	(revision 1)
+++ d/x	(working copy)
@@ -1 +1 @@
-dx
+ex
Index: d/y
===================================================================
--- d/y	(revision 1)
+++ d/y	(nonexistent)
@@ -1 +0,0 @@
-dy
Index: d/z
===================================================================
Index: f
===================================================================
--- f	(revision 1)
+++ f	(working copy)
@@ -1 +1 @@
-f
+g
`},
		{[]string{"diff", "--notice-ancestry"}, `Index: d/x
===================================================================
--- d/x	(revision 1)
+++ d/x	(nonexistent)
@@ -1 +0,0 @@
-dx
Index: d/y
===================================================================
--- d/y	(revision 1)
+++ d/y	(nonexistent)
@@ -1 +0,0 @@
-dy
Index: d/x
===================================================================
Index: d/z
===================================================================
Index: f
===================================================================
--- f	(revision 1)
+++ f	(nonexistent)
@@ -1 +0,0 @@
-f
Index: f
===================================================================
`},
		{[]string{"diff", "--summarize"}, `M       d/x
D       d/y
A       d/z
M       f
`},
		{[]string{"diff", "--summarize", "--notice-ancestry"}, `D       d/x
D       d/y
D       d
A       d/x
A       d/z
A       d
D       f
A       f
`},
	} {
		if got := filepath.ToSlash(runCLI(t, test.args...)); got != test.want {
			t.Errorf("%q:\n%s\nwant:\n%s", test.args, got, test.want)
		}
	}
}
