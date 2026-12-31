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

// The expected results are those of svn 1.15.0: the target comes first, then the source and the range.
func TestMergeinfoMissingSourceAndRange(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", u+"/t", u+"/t/d", "-m1")
	runCLI(t, "cp", u+"/t", u+"/br", "-m2")
	runCLI(t, "mkdir", u+"/br/n", "-m3")
	runCLI(t, "mv", u+"/t/d", u+"/t/e", "-m4")
	runCLI(t, "co", u, "w")
	check := func(want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"mergeinfo"}, args...), nil, &stdout, &stderr)
		got := stdout.String() + stderr.String()
		if (code != 0) != strings.HasPrefix(want, "E") || !strings.Contains(got, want) || want == "" && got != "" {
			t.Errorf("%q: exit %d, got %q, want %q", args, code, got, want)
		}
	}
	for _, target := range []string{u + "/br", "w/br"} {
		check("", "--show-revs=merged", u+"/t/d", target)
		check("", "--show-revs=merged", "-r1:HEAD", u+"/t/d@2", target)
		check("", "--show-revs=merged", "-r3:99", u+"/t", target)
		check("E160013", "--show-revs=eligible", u+"/t/d", target)
		check("E160006", "--show-revs=eligible", "-r1:HEAD", u+"/t/d@2", target)
	}
	check("E160013", "--show-revs=merged", u+"/t", u+"/none")

	runCLI(t, "ps", "svn:mergeinfo", "/br:3", "w/t")
	for _, target := range []string{"w/t", "w/t@BASE"} {
		check("r3\n", "--show-revs=merged", u+"/br", target)
		check("E160006", "--show-revs=merged", "-r3:99", u+"/br", target)
		check("E160006", "--show-revs=merged", "-r99:3", u+"/br", target)
		check("E160006", "--show-revs=merged", "-r1:4", u+"/br@3", target)
		check("E160013", "--show-revs=merged", u+"/none", target)
	}
	check("", "--show-revs=merged", u+"/br", "w/t@3") // the property is not in the repository

	// A target that is gone at HEAD.
	runCLI(t, "ci", "-m5", "w")
	runCLI(t, "cp", u+"/t", u+"/a@b@", "-m6")
	runCLI(t, "rm", u+"/a@b@", "-m7")
	for _, r := range []string{"-r1:HEAD", "-r{2001-01-01}:HEAD", "-r1:7"} {
		check("r3\n", "--show-revs=merged", r, u+"/br", u+"/a@b@6")
		check("E160013", "--show-revs=merged", r, u+"/br", u+"/a@b@")
	}
}

func TestMergeinfoValidation(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string
	}{
		{"-q bad@peg a b", "E205000: Too many arguments given"},
		{"-q a@bad b@worse", "E205000: Syntax error parsing peg revision 'bad'"},
		{"--show-revs=merged a b@WORKING", "E205000: Syntax error parsing peg revision 'WORKING'"},
		{"-qv --incremental a", "E205000: --quiet (-q) option valid only with --log option"},
		{"-v --incremental -r1 a", "E205000: --verbose (-v) option valid only with --log option"},
		{"--show-revs=merged --incremental a", "E205000: --incremental option valid only with --log option"},
		{"-r1 -R --log a", "E205000: --revision (-r) option valid only with --show-revs option"},
		{"-R --log a", "E205000: Depth specification options valid only with --show-revs option"},
		{"--log a", "E205000: --log option valid only with --show-revs option"},
		{"--show-revs=eligible --depth=files -rBASE a", "E200007: Only depths 'infinity' and 'empty' are currently supported"},
		{"--show-revs=merged --depth=immediates a", "E200007: Only depths 'infinity' and 'empty' are currently supported"},
		{"--show-revs=merged -rBASE a", "E195002: Bogus revision information given"},
		{"--show-revs=eligible -r1:PREV a", "E195002: Bogus revision information given"},
		{"--show-revs=eligible -rCOMMITTED:HEAD a", "E195002: Bogus revision information given"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), strings.Fields("mergeinfo "+tc.args), nil, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.HasSuffix(stderr.String(), tc.want+"\n") {
			t.Errorf("mergeinfo %s: exit %d, stdout %q, stderr %q, want %q", tc.args, code, stdout.String(), stderr.String(), tc.want)
		}
	}
}
