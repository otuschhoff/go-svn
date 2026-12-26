package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestRevertChangelistInChangedTree(t *testing.T) {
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
	runCLI(t, "changelist", "cl", "w/d/g")
	runCLI(t, "rm", "w/d")
	// The deletion belongs to the directory, which is not in the changelist.
	check("", "revert", "-R", "--changelist", "cl", "w")
	check("D       w/d\n\n--- Changelist 'cl':\nD       w/d/g\n", "st", "w")
	runCLI(t, "revert", "-R", "w")
	// An edit in a copied directory is reverted, the copy stays.
	runCLI(t, "cp", "w/d", "w/c")
	if err = os.WriteFile(filepath.FromSlash("w/c/s/f"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "changelist", "copy", "w/c/s/f")
	check("Reverted 'w/c/s/f'\n", "revert", "-R", "--changelist", "copy", "w")
	check("A  +    w/c\n\n--- Changelist 'cl':\n   +    w/c/g\n        w/d/g\n\n--- Changelist 'copy':\n   +    w/c/s/f\n", "st", "w")
}
