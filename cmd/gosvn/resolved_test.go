package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/wc"
)

// The expected output is that of svn 1.15.0.
func TestResolvedCommand(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	write := func(text string, names ...string) {
		t.Helper()
		for _, name := range names {
			if writeErr := os.WriteFile(name, []byte(text), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
		}
	}
	runCLI(t, "co", repo.URL(), "a")
	write("a\n", "a/f", "a/g")
	runCLI(t, "add", "a/f", "a/g")
	runCLI(t, "ci", "-mx", "a")
	runCLI(t, "co", repo.URL(), "b")
	write("b\n", "a/f")
	runCLI(t, "ps", "p", "1", "a/f")
	runCLI(t, "rm", "a/g")
	runCLI(t, "ci", "-mx", "a")
	write("c\n", "b/f", "b/g")
	runCLI(t, "ps", "p", "2", "b/f")
	runCLI(t, "up", "--non-interactive", "b")
	db, err := wc.Open(t.Context(), "b", wc.Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lock, err := db.AcquireLock(t.Context(), "b", -1)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		if code := run(t.Context(), args, strings.NewReader(""), &out, &out); code != 0 || out.String() != want {
			t.Errorf("%q: exit %d\n%s\nwant:\n%s", args, code, &out, want)
		}
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	check("gosvn: warning: W155004: Working copy '"+filepath.Join(root, "b")+"' locked.\n", "resolved", "-R", "b")
	if err = lock.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("gosvn: warning: W155007: '"+root+"' is not a working copy\n"+
		"Resolved conflicted state of '"+filepath.FromSlash("b/f")+"'\n"+
		"Resolved conflicted state of '"+filepath.FromSlash("b/g")+"'\n", "resolved", "-R", ".", "b")
	check("", "resolved", "b/f")
}
