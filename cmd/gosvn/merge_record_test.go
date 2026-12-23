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
func TestMergeConflictsAndRecording(t *testing.T) {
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
	runCLI(t, "mkdir", u+"/trunk", u+"/trunk/d", "-m1")
	runCLI(t, "co", u, "wc")
	write("wc/trunk/a", "a\n")
	write("wc/trunk/c", "c\n")
	write("wc/trunk/d/b", "b\n")
	runCLI(t, "add", "wc/trunk/a", "wc/trunk/c", "wc/trunk/d/b")
	runCLI(t, "ci", "wc", "-m2")
	runCLI(t, "cp", u+"/trunk", u+"/br", "-m3")
	runCLI(t, "up", "wc")
	runCLI(t, "rm", "wc/br/a")
	write("wc/br/d/b", "mine\n")
	runCLI(t, "ci", "wc", "-m4")
	write("wc/trunk/a", "a5\n")
	runCLI(t, "ci", "wc", "-m5")
	write("wc/trunk/c", "c6\n")
	runCLI(t, "ci", "wc", "-m6")
	runCLI(t, "rm", "wc/trunk/d")
	runCLI(t, "ci", "wc", "-m7")
	runCLI(t, "up", "wc")
	check := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, args...)); got != want {
			t.Errorf("%q: got\n%swant\n%s", args, got, want)
		}
	}
	fails := func(code, want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if exit := run(t.Context(), args, strings.NewReader(""), &stdout, &stderr); exit == 0 || !strings.Contains(stderr.String(), code) || !strings.Contains(stderr.String(), want) {
			t.Errorf("%q: exit=%d stderr=%q, want %s %q", args, exit, stderr.String(), code, want)
		}
	}

	// A resolved tree conflict does not stop the merge; the other choices cannot resolve one.
	check("--- Merging r5 into 'wc/br':\n   C wc/br/a\n"+
		"--- Recording mergeinfo for merge of r5 into 'wc/br':\n U   wc/br\n"+
		"Resolved conflicted state of 'wc/br/a'\n"+
		"--- Merging r6 into 'wc/br':\nU    wc/br/c\n"+
		"--- Recording mergeinfo for merge of r6 into 'wc/br':\n G   wc/br\n"+
		"Summary of conflicts:\n  Tree conflicts: 0 remaining (and 1 already resolved)\n",
		"merge", "--accept=working", "-c5", "-c6", u+"/trunk", "wc/br")
	check(" M      wc/br\nM       wc/br/c\n", "st", "wc")
	runCLI(t, "revert", "-R", "wc")
	fails("E155027", "Tree conflict can only be resolved to 'working' state", "merge", "--accept=mine-full", "-c5", u+"/trunk", "wc/br")
	runCLI(t, "revert", "-R", "wc")

	// The mergeinfo of a subtree with a tree conflict is recorded, and elides.
	runCLI(t, "ps", "svn:mergeinfo", "/trunk/d:5", "wc/br/d")
	runCLI(t, "ci", "wc", "-m8")
	runCLI(t, "up", "wc")
	runCLI(t, "merge", u+"/trunk", "wc/br")
	check("wc/br - /trunk:3-8\n", "pg", "-R", "svn:mergeinfo", "wc/br")
	runCLI(t, "revert", "-R", "wc")

	// A reverse merge of a revision that was not merged records, too.
	check("--- Recording mergeinfo for reverse merge of r6 into 'wc/br':\n U   wc/br\n--- Eliding mergeinfo from 'wc/br':\n U   wc/br\n",
		"merge", "-c-6", u+"/trunk", "wc/br")
	check("", "st", "wc")

	// The working choice keeps the file with the conflict markers.
	write("wc/br/c", "mine\n")
	runCLI(t, "merge", "--accept=working", "-c6", u+"/trunk", "wc/br")
	if got, err := os.ReadFile("wc/br/c"); err != nil || string(got) != "<<<<<<< .working\nmine\n||||||| .merge-left.r5\nc\n=======\nc6\n>>>>>>> .merge-right.r6\n" {
		t.Errorf("merge with --accept=working: %q, %v", got, err)
	}

	fails("E200004", "Use of two URLs is not compatible with mergeinfo modification", "merge", "--record-only", "--ignore-ancestry", u+"/trunk@5", u+"/br@6", "wc/br")
	fails("E205000", "-r and -c can't be used with --reintegrate", "merge", "--reintegrate", "-c5", u+"/trunk", "wc/br")
	fails("E205002", "--depth cannot be used with --reintegrate", "merge", "--reintegrate", "--depth=empty", u+"/trunk", "wc/br")
}
