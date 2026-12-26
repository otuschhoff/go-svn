package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestDiffOmitsNodesDeletedFromCopy(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d", "w/d/s")
	for _, name := range []string{"w/d/g", "w/d/s/f"} {
		if err = os.WriteFile(filepath.FromSlash(name), []byte("a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", name)
	}
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	check := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, args...)); got != want {
			t.Errorf("%q:\n%s\nwant:\n%s", args, got, want)
		}
	}
	runCLI(t, "cp", "w/d", "w/c")
	runCLI(t, "rm", "--force", "w/c/g")
	copied := "Index: w/c/s/f\n===================================================================\n"
	for _, target := range []string{"w", "w/c"} {
		check(copied, "diff", target)
		check("A       w/c/s/f\nA       w/c/s\nA       w/c\n", "diff", "--summarize", target)
	}
}
