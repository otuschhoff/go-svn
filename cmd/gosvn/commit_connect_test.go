package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestCommitConnectsLast(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	created, err := repos.Create(t.Context(), repo, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := created.URL()
	if err = created.Close(); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	runCLI(t, "co", url, "wc")
	runCLI(t, "mkdir", "wc/trunk", "wc/trunk/d")
	runCLI(t, "ci", "-m1", "wc")
	if err = os.Rename(repo, repo+"-gone"); err != nil {
		t.Fatal(err)
	}
	ci := func(args ...string) string {
		t.Helper()
		var stdout, stderr strings.Builder
		run(t.Context(), append([]string{"ci", "--non-interactive"}, args...), strings.NewReader(""), &stdout, &stderr)
		return stdout.String() + stderr.String()
	}
	if got := ci("-mx", "wc"); got != "" {
		t.Errorf("nothing to commit: %s", got)
	}
	if got := ci("-mx", "wc/none"); !strings.Contains(got, "is not under version control") {
		t.Errorf("bad target: %s", got)
	}
	runCLI(t, "mkdir", "wc/new")
	if got := ci("wc"); !strings.Contains(got, "E205001") {
		t.Errorf("no log message: %s", got)
	}
	runCLI(t, "mv", "wc/trunk/d", "wc/trunk/e")
	if got := ci("-mx", "wc/trunk/e"); !strings.Contains(got, "both sides of the move must be committed together") {
		t.Errorf("half a move: %s", got)
	}
	if got := ci("-mx", "wc"); !strings.Contains(got, "E170013: Unable to connect to a repository at URL '"+url) {
		t.Errorf("no repository: %s", got)
	}
}
