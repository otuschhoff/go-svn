package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestMoveRevision(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	check := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, args...)); got != want {
			t.Errorf("%q:\n%s\nwant:\n%s", args, got, want)
		}
	}
	fails := func(want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, args...), strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%q: code %d, %s\nwant %s", args, code, stderr.String(), want)
		}
	}
	url := repo.URL()
	runCLI(t, "mkdir", "-mx", url+"/d", url+"/e", url+"/at@1@")
	runCLI(t, "co", url, "w")
	check("Committing transaction...\nCommitted revision 2.\n", "mv", "-mx", "-rHEAD", url+"/d", url+"/d2")
	check("Committing transaction...\nCommitted revision 3.\n", "mv", "-mx", url+"/at@1@", url+"/at")
	check("at/\nd2/\ne/\n", "ls", url)
	check("A         w/e2\nD         w/e\n", "mv", "-r", "HEAD", "w/e", "w/e2")
	check("A         w/y@\nD         w/d\n", "mv", "w/d", "w/y@")
	for _, revision := range []string{"1", "BASE", "{2001-01-01}"} {
		fails("E200007: Cannot specify revisions (except HEAD) with move operations", "mv", "-mx", "-r", revision, url+"/e", url+"/x")
		fails("E200007: Cannot specify revisions (except HEAD) with move operations", "mv", "-r", revision, "w/e2@1", "w/x")
	}
	fails("/e@HEAD': a peg revision is not allowed here", "mv", "-mx", "-rHEAD", url+"/e@HEAD", url+"/x")
	fails("E200009: '"+filepath.FromSlash("w/e2")+"@1': a peg revision is not allowed here", "mv", "w/e2@1", "w/x")
}
