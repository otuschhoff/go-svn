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
func TestMergeRangesOfSubtrees(t *testing.T) {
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
	check := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, args...)); got != want {
			t.Errorf("%q: got\n%swant\n%s", args, got, want)
		}
	}
	fails := func(want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), args, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%q: code=%d stderr=%q, want %q", args, code, stderr.String(), want)
		}
	}
	runCLI(t, "mkdir", u+"/trunk", u+"/trunk/d", u+"/trunk/d/e", "-m1")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"a", "d/b", "d/c", "d/e/f"} {
		write("wc/trunk/"+name, "1\n")
		runCLI(t, "add", "wc/trunk/"+name)
	}
	commit()
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m3")
	runCLI(t, "up", "wc")
	write("wc/trunk/a", "4\n")
	write("wc/trunk/d/b", "4\n")
	commit() // r4
	runCLI(t, "rm", "wc/trunk/d/c")
	write("wc/trunk/d/e/f", "5\n")
	write("wc/trunk/d/n", "n\n")
	runCLI(t, "add", "wc/trunk/d/n")
	commit() // r5
	write("wc/trunk/a", "6\n")
	runCLI(t, "ps", "p", "v", "wc/trunk/d")
	commit() // r6
	runCLI(t, "merge", "-c4", u+"/trunk/d", "wc/branch/d")
	commit() // r7

	// One drive handles the subtree that has r4 already, and reports deletions with their directory.
	check("--- Merging r4 through r7 into 'wc/branch':\n"+
		"U    wc/branch/d/e/f\nA    wc/branch/d/n\nD    wc/branch/d/c\n U   wc/branch/d\nU    wc/branch/a\n"+
		"--- Recording mergeinfo for merge of r3 through r7 into 'wc/branch':\n U   wc/branch\n"+
		"--- Recording mergeinfo for merge of r3 through r7 into 'wc/branch/d':\n U   wc/branch/d\n"+
		"--- Eliding mergeinfo from 'wc/branch/d':\n U   wc/branch/d\n",
		"merge", u+"/trunk", "wc/branch")
	check("wc/branch - /trunk:3-7\n", "pg", "-R", "svn:mergeinfo", "wc/branch")
	runCLI(t, "revert", "-R", "wc")

	// A directory without its children gets non-inheritable mergeinfo; a dry run shows nothing.
	check("", "merge", "--record-only", "--dry-run", "-c4", u+"/trunk", "wc/branch")
	runCLI(t, "up", "-r6", "wc/branch/d/e", "--set-depth", "empty")
	check("--- Merging r4 through r6 into 'wc/branch':\nSkipped missing target: 'wc/branch/d/e/f'\n"+
		"--- Recording mergeinfo for merge of r4 through r6 into 'wc/branch':\n U   wc/branch\n"+
		"--- Recording mergeinfo for merge of r4 through r6 into 'wc/branch/d':\n U   wc/branch/d\n--- Eliding mergeinfo from 'wc/branch/d':\n U   wc/branch/d\n"+
		"--- Recording mergeinfo for merge of r4 through r6 into 'wc/branch/d/e':\n U   wc/branch/d/e\n"+
		"Summary of conflicts:\n  Skipped paths: 1\n",
		"merge", "--record-only", "--allow-mixed-revisions", "-r3:6", u+"/trunk", "wc/branch")
	runCLI(t, "revert", "-R", "wc")

	// A merge without any change does not know whether the missing or switched child needs it.
	runCLI(t, "up", "wc", "--set-depth", "infinity")
	merged := func(want, revision string) {
		t.Helper()
		runCLI(t, "merge", revision, u+"/trunk/d", "wc/branch/d")
		if got := runCLI(t, "pg", "svn:mergeinfo", "wc/branch/d"); strings.TrimSpace(got) != want {
			t.Errorf("mergeinfo after %s: %q, want %q", revision, got, want)
		}
		runCLI(t, "revert", "-R", "wc")
	}
	runCLI(t, "up", "wc/branch/d/e", "--set-depth", "exclude")
	merged("/trunk/d:4,7*", "-c7")
	merged("/trunk/d:4,6", "-c6")
	runCLI(t, "up", "wc/branch/d", "--set-depth", "infinity")
	runCLI(t, "sw", u+"/trunk/d/e", "wc/branch/d/e")
	merged("/trunk/d:4,7*", "-c7")
	merged("/trunk/d:4,6", "-c6")
	runCLI(t, "sw", u+"/branch/d/e", "wc/branch/d/e")

	runCLI(t, "up", "-r5", "wc", "--set-depth", "infinity")
	runCLI(t, "up", "-r6", "wc/branch/d/e")
	fails("mixed-revision working copy", "merge", "--depth", "files", u+"/trunk", "wc/branch")
	runCLI(t, "up", "-r5", "wc/branch/d/e")
	fails("E195020: merge: Cannot reverse-merge a range from a path's own future history", "merge", "-c-6", u+"/trunk", "wc/trunk")
	fails("Cannot merge automatically while ignoring mergeinfo", "merge", "--ignore-ancestry", u+"/trunk", "wc/branch")
	fails("'/none' path not found", "merge", "--ignore-ancestry", u+"/none@5", u+"/trunk@5", "wc/branch")
}
