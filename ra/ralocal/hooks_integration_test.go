//go:build integration

package ralocal

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
)

func TestLocalHookOracle(t *testing.T) {
	for _, tool := range []string{"svnadmin", "svnmucc", "svn"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	tmp := t.TempDir()
	dir, wc := filepath.Join(tmp, "apache"), filepath.Join(tmp, "wc")
	run := func(tool string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svn tool
			t.Fatalf("%s %v: %v: %s", tool, args, err, out)
		}
	}
	run("svnadmin", "create", dir)
	repo, err := repos.Open(t.Context(), dir)
	hookCheck(t, err)
	installHookDump(t, repo.Path())
	url := repo.URL()
	file := filepath.Join(wc, hookFile)
	user := "alice"
	svn := func(args ...string) {
		t.Helper()
		run("svn", append([]string{"--non-interactive", "--username", user, "--config-dir", filepath.Join(tmp, "config")}, args...)...)
	}
	run("svnmucc", "--username", user, "-m", "test", "put", "/dev/null", url+"/a%20b")
	svn("checkout", url, wc)
	for _, v := range []string{"one", "two"} {
		svn("propset", "--revprop", "-r1", "test:p", v, url)
	}
	svn("propdel", "--revprop", "-r1", "test:p", url)
	svn("lock", "-m", "comment", file)
	svn("lock", "--force", "-m", "comment", file)
	svn("propset", "test:p", "1", file)
	svn("commit", "--no-unlock", "-m", "test", file)
	svn("unlock", file)
	svn("lock", "-m", "comment", file)
	user = "bob"
	svn("unlock", "--force", url+"/a%20b")
	opened, _, err := ra.Open(t.Context(), hookSession(t).URL(), nil)
	hookCheck(t, err)
	s := opened.(*Session)
	installHookDump(t, s.repository.Path())
	runHookSequence(t, s)
	txn := regexp.MustCompile(`(?m)^((?:start|pre|post)-commit<REPO>.*)<[^<>]+>$`)
	normalize := func(path string) string { return txn.ReplaceAllString(hookEvents(t, path), "${1}<TXN>") }
	if got, want := normalize(s.repository.Path()), normalize(repo.Path()); got != want {
		t.Fatalf("Go:\n%s\nApache:\n%s", got, want)
	}
}
