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
func TestAbsentAndDependentNodes(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/d/s", url+"/e", url+"/x")
	runCLI(t, "co", url, "w")
	runCLI(t, "up", "--set-depth", "exclude", "w/x")
	runCLI(t, "rm", "w/d")
	runCLI(t, "cp", url+"/d", "w/c")
	if err = os.WriteFile("w/x", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("w")
	if err != nil {
		t.Fatal(err)
	}
	abs := func(name string) string { return "'" + filepath.Join(root, filepath.FromSlash(name)) + "'" }
	unversioned := "'" + filepath.FromSlash("w/x") + "' is not under version control\n"
	invalid := "gosvn: E155023: Can't set properties on " + abs("x") + ": invalid status for updating properties.\n"
	for _, tt := range []struct{ args, stdout, stderr string }{
		{"ps p v w/x", unversioned, invalid},
		{"pd p w/x", unversioned, invalid},
		{"ps -R p v w/x", unversioned, invalid},
		{"pd -R p w/x", unversioned, invalid},
		{"pg -R p w/x", "", "gosvn: E200005: " + abs("x") + " is not under version control\n"},
		{"pg -R p w/d", "", "gosvn: E200005: " + abs("d") + " is not under version control\n"},
		{"pg p w/x", "", "gosvn: E200005: " + abs("x") + " is not under version control\n"},
		{"ps -R p v w/e", "property 'p' set on '" + filepath.FromSlash("w/e") + "'\n", ""},
		{"revert w/d/s", "", ""},
		{"revert -R w/d/s", "", "gosvn: E155038: Can't revert " + abs("d/s") + " without reverting parent\n"},
		{"revert w/c/s", "", ""},
		{"revert -R --changelist none w/c/s", "", ""},
		{"ps q v w/c/s", "property 'q' set on '" + filepath.FromSlash("w/c/s") + "'\n", ""},
		{"revert -R w/c/s", "", "gosvn: E155038: Can't revert " + abs("c/s") + " without reverting parent\n"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), strings.Fields(tt.args), strings.NewReader(""), &stdout, &stderr)
		if stdout.String() != tt.stdout || stderr.String() != tt.stderr || (code == 0) != (tt.stderr == "") {
			t.Errorf("%s: exit %d\n%s%s\nwant:\n%s%s", tt.args, code, &stdout, &stderr, tt.stdout, tt.stderr)
		}
	}
	if out := runCLI(t, "ps", "-R", "q", "v", "w"); strings.Contains(out, filepath.FromSlash("w/x")) {
		t.Errorf("property set on an excluded node:\n%s", out)
	}
	// Property edits below a deleted directory are gone for good.
	runCLI(t, "revert", "-R", "w/d")
	runCLI(t, "ps", "p", "v", "w/d/s")
	runCLI(t, "rm", "--force", "w/d")
	if out := runCLI(t, "revert", "w/d/s"); out != "" {
		t.Errorf("revert below a deleted directory: %s", out)
	}
	runCLI(t, "revert", "-R", "w/d")
	if out := runCLI(t, "pl", "-R", "w/d"); out != "" {
		t.Errorf("properties after the revert: %s", out)
	}
}
