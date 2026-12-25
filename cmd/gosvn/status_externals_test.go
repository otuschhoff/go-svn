package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestStatusOfExternals(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	t.Chdir("wc")
	if err := os.WriteFile("a", []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "a")
	runCLI(t, "mkdir", "d", "e")
	runCLI(t, "ps", "svn:externals", "^/a file\n^/d dir", "e")
	runCLI(t, "ci", "-mx")
	runCLI(t, "up")
	file, dir := filepath.Join("e", "file"), filepath.Join("e", "dir")
	begin := "\nPerforming status on external item at '" + dir + "':\n"
	check := func(want string, args ...string) {
		t.Helper()
		if got := runCLI(t, args...); got != want {
			t.Errorf("%v: %q, want %q", args, got, want)
		}
	}
	check("X       "+dir+"\n    X   "+file+"\n"+begin, "st")
	check("", "st", "-q")
	check("", "st", "-uq")
	if got := runCLI(t, "st", "--xml"); strings.Count(got, "file-external=\"true\"") != 1 || strings.Count(got, "revision=") != 2 {
		t.Errorf("only the file external has revisions:\n%s", got)
	}
	if err := os.WriteFile(file, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("M   X   "+file+"\n", "st", "-q")
}
