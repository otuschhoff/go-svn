package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The messages are those of svn 1.15.0.
func TestExternalMessages(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "--parents", "-mx", u+"/t", u+"/x/y")
	runCLI(t, "co", u+"/t", "s")
	set := func(value string) {
		t.Helper()
		runCLI(t, "ps", "svn:externals", value, "s")
		runCLI(t, "ci", "-mx", "--depth", "empty", "s")
	}
	check := func(code int, want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if got := run(t.Context(), args, strings.NewReader(""), &stdout, &stderr); got != code || filepath.ToSlash(stdout.String()) != want {
			t.Errorf("%q: exit %d\n%s%s\nwant:\n%s", args, got, stdout.String(), stderr.String(), want)
		}
	}
	set("^/x ext")
	check(0, " U   w\n\nFetching external item into 'w/ext':\nA    w/ext/y\nChecked out external at revision 2.\n\nChecked out revision 2.\n", "co", u+"/t", "w")
	set("^/x new")
	check(0, "Updating 'w':\n U   w\n\nFetching external item into 'w/new':\nA    w/new/y\nUpdated external to revision 3.\n\nRemoved external 'w/ext'\nUpdated to revision 3.\n", "up", "w")
	check(0, "\nFetching external item into 'w/new':\nExternal at revision 3.\n\nAt revision 3.\n", "sw", u+"/t", "w")
	set("^/none bad")
	check(1, "Updating 'w':\n U   w\nRemoved external 'w/new'\nUpdated to revision 4.\n", "up", "w")
	check(1, " U   w2\nChecked out revision 4.\n", "co", u+"/t", "w2")
}
