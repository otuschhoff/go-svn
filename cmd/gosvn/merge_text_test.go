package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// mergeFixture has /trunk and /branch, a copy of it from r3, in the working copy wc.
type mergeFixture struct {
	t *testing.T
	u string
}

func newMergeFixture(t *testing.T, files map[string]string) mergeFixture {
	t.Helper()
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	f := mergeFixture{t, repo.URL()}
	runCLI(t, "mkdir", f.u+"/trunk", "-m1")
	runCLI(t, "co", f.u, "wc")
	for name, text := range files {
		f.write("wc/trunk/"+name, text)
		runCLI(t, "add", "--parents", "wc/trunk/"+name)
	}
	f.commit("wc")
	runCLI(t, "cp", f.u+"/trunk", f.u+"/branch", "-m3")
	runCLI(t, "up", "wc")
	return f
}

func (f mergeFixture) write(name, text string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f mergeFixture) commit(target string) {
	f.t.Helper()
	runCLI(f.t, "ci", target, "-m1")
	runCLI(f.t, "up", "wc")
}

func (f mergeFixture) check(want string, args ...string) {
	f.t.Helper()
	if got := filepath.ToSlash(runCLI(f.t, args...)); got != want {
		f.t.Errorf("%q: got\n%swant\n%s", args, got, want)
	}
}

func (f mergeFixture) text(name, want string) {
	f.t.Helper()
	if got, err := os.ReadFile(filepath.FromSlash(name)); err != nil || string(got) != want {
		f.t.Errorf("%s: %q, %v, want %q", name, got, err, want)
	}
}

// The expected output is that of svn 1.15.0.
func TestMergeTextAndProperties(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"prop": "one\ntwo\n", "both": "one\ntwo\n", "space": "one\ntwo\n", "bin": "one\n"})
	runCLI(t, "ps", "svn:mime-type", "application/x-one", "wc/trunk/bin", "wc/branch/bin")
	f.commit("wc") // r4
	runCLI(t, "ps", "svn:eol-style", "native", "wc/trunk/prop")
	runCLI(t, "ps", "svn:eol-style", "CRLF", "wc/trunk/both")
	f.write("wc/trunk/both", "1\r\ntwo\r\n")
	f.commit("wc") // r5
	f.write("wc/trunk/space", "one\ntwo  \n")
	f.commit("wc") // r6
	runCLI(t, "pd", "svn:mime-type", "wc/trunk/bin")
	runCLI(t, "ps", "svn:eol-style", "LF", "wc/trunk/bin")
	f.commit("wc") // r7

	// A property change leaves the text alone; a text change installs the new line ends.
	f.write("wc/branch/prop", "one\r\ntwo\r\nmine\r\n")
	f.check("--- Merging r5 into 'wc/branch':\nUU   wc/branch/both\n U   wc/branch/prop\n"+
		"--- Recording mergeinfo for merge of r5 into 'wc/branch':\n U   wc/branch\n", "merge", "-c5", f.u+"/trunk", "wc/branch")
	f.text("wc/branch/prop", "one\r\ntwo\r\nmine\r\n")
	f.text("wc/branch/both", "1\r\ntwo\r\n")

	// Without local changes the new text is taken as it is, whatever the diff options ignore.
	runCLI(t, "merge", "-c6", "-x-w", f.u+"/trunk", "wc/branch")
	f.text("wc/branch/space", "one\ntwo  \n")

	// A new line end style can come with the change that makes a file text.
	runCLI(t, "merge", "-c7", f.u+"/trunk", "wc/branch")
	f.check("LF\n", "pg", "svn:eol-style", "wc/branch/bin")
}
