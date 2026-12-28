package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// As in svn 1.15.0, cp records a copy of an item that is missing on disk, and mv fails.
func TestCopyMissingSource(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	must(err)
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d")
	must(os.WriteFile("w/d/f", []byte("aaa\n"), 0o600))
	runCLI(t, "add", "w/d/f")
	runCLI(t, "ci", "-mx", "w")

	must(os.Remove("w/d/f"))
	before := runCLI(t, "st", "w")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"mv", "w/d/f", "w/m"}, nil, &stdout, &stderr); code == 0 {
		t.Error("mv of a missing file succeeded")
	}
	if after := runCLI(t, "st", "w"); after != before {
		t.Errorf("status after mv:\n%s\nwas:\n%s", after, before)
	}

	runCLI(t, "cp", "w/d/f", "w/file")
	must(os.RemoveAll("w/d"))
	runCLI(t, "cp", "w/d", "w/dir")
	must(os.WriteFile("w/d", []byte("mine\n"), 0o600))
	runCLI(t, "cp", "w/d/f", "w/below")
	for _, name := range []string{"w/file", "w/dir", "w/below"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Errorf("%s: %v", name, err)
		}
		if out := runCLI(t, "st", "--depth", "empty", name); out != "!       "+filepath.FromSlash(name)+"\n" {
			t.Errorf("status of %s: %q", name, out)
		}
		if out := runCLI(t, "info", "--show-item", "schedule", name); out != "add\n" {
			t.Errorf("schedule of %s: %q", name, out)
		}
	}
	if data, err := os.ReadFile("w/d"); err != nil || string(data) != "mine\n" {
		t.Errorf("w/d: %q, %v", data, err)
	}
}

// The flags of svn:needs-lock are not set on files that are missing, also in a directory that is only partly missing.
func TestCopyMissingNeedsLock(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	must(err)
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d")
	for _, name := range []string{"w/d/f", "w/d/g"} {
		must(os.WriteFile(name, []byte("aaa\n"), 0o600))
		runCLI(t, "add", name)
		runCLI(t, "ps", "svn:needs-lock", "x", name)
	}
	runCLI(t, "ci", "-mx", "w")

	must(os.Remove("w/d/f"))
	runCLI(t, "cp", "w/d/f", "w/file")
	runCLI(t, "cp", "w/d", "w/copy")
	runCLI(t, "mv", "w/d", "w/moved")
	for _, name := range []string{"w/file", "w/copy/f", "w/moved/f"} {
		if out := runCLI(t, "st", "--depth", "empty", name); out != "!       "+filepath.FromSlash(name)+"\n" {
			t.Errorf("status of %s: %q", name, out)
		}
	}
	if out := runCLI(t, "info", "--show-item", "schedule", "w/d"); out != "delete\n" {
		t.Errorf("schedule of the moved directory: %q", out)
	}
	for _, name := range []string{"w/copy/g", "w/moved/g"} {
		if _, err := os.Stat(name); err != nil {
			t.Error(err)
		}
	}
}
