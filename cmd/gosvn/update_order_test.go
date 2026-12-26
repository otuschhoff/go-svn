package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The line of an added directory comes before the lines of its children, and a
// tree conflict of a deleted directory before the changes below it.
func TestUpdateReportsDirectoriesFirst(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/d", u+"/d/e")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"wc/a", "wc/d/b", "wc/d/e/f"} {
		if err := os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", name)
	}
	runCLI(t, "ci", "-mx", "wc")
	want := "A    new/a\nA    new/d\nA    new/d/b\nA    new/d/e\nA    new/d/e/f\nChecked out revision 2.\n"
	if got := filepath.ToSlash(runCLI(t, "co", u, "new")); got != want {
		t.Errorf("checkout:\n%s\nwant:\n%s", got, want)
	}

	runCLI(t, "co", "-r1", u, "shadow")
	runCLI(t, "rm", "shadow/d")
	want = "   C shadow/d\n   A shadow/d/b\n   A shadow/d/e/f\n   U shadow/d/e\n"
	if got := filepath.ToSlash(runCLI(t, "up", "shadow")); !strings.Contains(got, want) {
		t.Errorf("update below a deleted directory:\n%s\nwant:\n%s", got, want)
	}

	runCLI(t, "co", "-r0", u, "blocked")
	if err := os.WriteFile("blocked/d", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want = "   C blocked/d\n   A blocked/d/b\n   A blocked/d/e\n   A blocked/d/e/f\n"
	if got := filepath.ToSlash(runCLI(t, "up", "blocked")); !strings.Contains(got, want) {
		t.Errorf("update of an obstructed directory:\n%s\nwant:\n%s", got, want)
	}
}
