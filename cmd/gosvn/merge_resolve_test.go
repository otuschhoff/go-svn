package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestMergeResolvesSeveralConflicts(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() {
		runCLI(t, "ci", "wc", "-m1")
		runCLI(t, "up", "wc")
	}
	merge := func(input string, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append(args, u+"/trunk", "wc/branch"), strings.NewReader(input), &stdout, &stderr)
		return code, filepath.ToSlash(stdout.String()), filepath.ToSlash(stderr.String())
	}
	runCLI(t, "mkdir", u+"/trunk", "-m1")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"a", "b", "c", "d"} {
		write("wc/trunk/"+name, "1\n")
		runCLI(t, "add", "wc/trunk/"+name)
	}
	commit()
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m3")
	runCLI(t, "up", "wc")
	runCLI(t, "rm", "wc/branch/a", "wc/branch/c")
	write("wc/branch/b", "mine\n")
	commit() // r4
	for _, name := range []string{"a", "b", "c"} {
		write("wc/trunk/"+name, "5\n")
	}
	commit() // r5
	write("wc/trunk/b", "6\n")
	write("wc/trunk/d", "6\n")
	commit() // r6

	// The first tree conflict stops the resolution; the text conflict after it is resolved nevertheless.
	want := "--- Merging r5 into 'wc/branch':\n   C wc/branch/a\nC    wc/branch/b\n   C wc/branch/c\n" +
		"--- Recording mergeinfo for merge of r5 into 'wc/branch':\n U   wc/branch\n" +
		"Merge conflicts in 'wc/branch/b' marked as resolved.\n"
	code, stdout, stderr := merge("", "merge", "--accept=mine-full", "-c5")
	if code != 1 || stdout != want {
		t.Errorf("code=%d, got\n%swant\n%s", code, stdout, want)
	}
	if !strings.Contains(stderr, "W195024: Inapplicable conflict resolution option given for conflicted path 'wc/branch/c'") || !strings.Contains(stderr, "E155027") ||
		!strings.Contains(stderr, "Failure occurred resolving one or more conflicts") || strings.Contains(stderr, "path 'wc/branch/a'") {
		t.Errorf("stderr %q", stderr)
	}
	runCLI(t, "revert", "-R", "wc")

	// The merge goes on with the next range once the user resolved all conflicts.
	code, stdout, stderr = merge("r\nmf\nr\nmf\n", "merge", "--force-interactive", "-c5", "-c6")
	if code != 0 || !strings.Contains(stdout, "U    wc/branch/d\n") || strings.Contains(stderr, "E155015") {
		t.Errorf("interactive: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got, err := os.ReadFile("wc/branch/b"); err != nil || string(got) != "mine\n" {
		t.Errorf("b: %q, %v", got, err)
	}
}

// The hunk options cannot merge a binary file; the conflict stays instead of dropping the change.
func TestMergeKeepsBinaryConflict(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	commit := func(name, text string) {
		if err := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", "--force", name)
		runCLI(t, "ci", "wc", "-m1")
		runCLI(t, "up", "wc")
	}
	runCLI(t, "mkdir", u+"/trunk", "-m1")
	runCLI(t, "co", u, "wc")
	commit("wc/trunk/bin", "a\x00\n")
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m3")
	runCLI(t, "up", "wc")
	commit("wc/trunk/bin", "their\x00\n")
	commit("wc/branch/bin", "mine\x00\n")
	for _, option := range []string{"theirs-conflict", "mine-conflict"} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"merge", "--accept=" + option, u + "/trunk", "wc/branch"}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "because a merged version of the file cannot be created") {
			t.Errorf("%s: code=%d stderr=%q", option, code, stderr.String())
		}
		if got := filepath.ToSlash(runCLI(t, "st", "wc/branch")); !strings.Contains(got, "C       wc/branch/bin\n") {
			t.Errorf("%s: status %q", option, got)
		}
		runCLI(t, "revert", "-R", "wc")
	}
}
