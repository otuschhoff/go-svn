package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// A lock belongs to the node in BASE, so a copy of a locked file is not locked and a replacement still is.
func TestStatusLockOfChangedNodes(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	t.Chdir("wc")
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a")
	write("b")
	runCLI(t, "add", "a", "b")
	runCLI(t, "ci", "-mx")
	runCLI(t, "up")
	runCLI(t, "lock", "a", "b")
	runCLI(t, "cp", "a", "copy")
	runCLI(t, "rm", "a", "b")
	write("b")
	runCLI(t, "add", "b")
	if got, want := runCLI(t, "st"), "D    K  a\nR    K  b\nA  +    copy\n"; got != want {
		t.Errorf("status:\n%s\nwant:\n%s", got, want)
	}
	if got, want := runCLI(t, "st", "-u"), "D    K           1   a\nR    K           1   b\nA  +             -   copy\n"; !strings.HasPrefix(got, want) {
		t.Errorf("status -u:\n%s\nwant:\n%s", got, want)
	}
	for _, name := range []string{"a", "b", "copy"} {
		if got := runCLI(t, "info", name); strings.Contains(got, "Lock Token") {
			t.Errorf("info %s shows a lock:\n%s", name, got)
		}
	}
}
