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
func TestMergeinfoBranchCreation(t *testing.T) {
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
	write("wc/trunk/d/b", "b\n")
	runCLI(t, "add", "wc/trunk/a", "wc/trunk/d/b")
	runCLI(t, "ci", "wc", "-m2")
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m3")
	runCLI(t, "up", "wc")
	write("wc/branch/a", "a4\n")
	runCLI(t, "ci", "wc", "-m4")
	write("wc/branch/d/b", "b5\n")
	runCLI(t, "ci", "wc", "-m5")
	runCLI(t, "up", "wc")
	check := func(want string, args ...string) {
		t.Helper()
		if got := runCLI(t, append([]string{"mergeinfo"}, args...)...); !strings.Contains(got, want) || strings.HasPrefix(want, "r") && got != want {
			t.Errorf("%q: got\n%swant\n%s", args, got, want)
		}
	}
	check("r4\nr5\n", "--show-revs=eligible", u+"/branch", "wc/trunk") // not r3, which only creates the branch
	check("       --| |------------         branch\n      /                        \n     /                         \n  -------| |------------         trunk\n", u+"/branch", "wc/trunk")
	check("  -------| |------------         trunk\n     \\                         \n      \\                        \n       --| |------------         branch\n", u+"/trunk", "wc/branch")

	runCLI(t, "ps", "svn:mergeinfo", "/branch:3", "wc/trunk")
	runCLI(t, "ps", "svn:mergeinfo", "/branch/d:3-5", "wc/trunk/d")
	check("r3\nr4*\nr5\n", "-R", "--show-revs=merged", u+"/branch", "wc/trunk")
	check("r4*\n", "-R", "--show-revs=eligible", u+"/branch", "wc/trunk")

	// r4 changes only branch/a, but all mergeinfo of the target has it.
	runCLI(t, "pd", "svn:mergeinfo", "wc/trunk")
	check("r3\nr4\nr5\n", "-R", "--show-revs=merged", u+"/branch", "wc/trunk")
	if got := runCLI(t, "mergeinfo", "-R", "--show-revs=eligible", u+"/branch", "wc/trunk"); got != "" {
		t.Errorf("eligible with mergeinfo only on a subtree: %q", got)
	}
	runCLI(t, "ps", "svn:mergeinfo", "/branch:3", "wc/trunk")

	runCLI(t, "rm", u+"/branch", "-m6")
	check("r5\n", "--show-revs=merged", "-r5:5", u+"/branch/d@5", "wc/trunk/d")

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"mergeinfo", "--show-revs=eligible", "-r3:9", u + "/branch@5", "wc/trunk"}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "E160006") || !strings.Contains(stderr.String(), "No such revision 9") {
		t.Errorf("out-of-range -r3:9: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
