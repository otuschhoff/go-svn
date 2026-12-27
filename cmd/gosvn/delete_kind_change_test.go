package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// As in svn 1.15.0, rm only removes an item of the kind that is versioned there.
func TestDeleteKeepsItemOfOtherKind(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(name, want string) {
		t.Helper()
		if text, readErr := os.ReadFile(filepath.FromSlash(name)); readErr != nil || string(text) != want {
			t.Errorf("%s: %q, %v", name, text, readErr)
		}
	}
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d", "w/e")
	must(os.WriteFile(filepath.Join("w", "c"), []byte("c\n"), 0o600))
	must(os.WriteFile(filepath.Join("w", "e", "u"), []byte("u\n"), 0o600))
	runCLI(t, "add", "w/c", "w/e/u")
	runCLI(t, "ci", "-mx", "w")

	// A file in the place of a directory, also if the directory is deleted already.
	must(os.Remove(filepath.Join("w", "d")))
	must(os.WriteFile(filepath.Join("w", "d"), []byte("mine\n"), 0o600))
	for range 2 {
		runCLI(t, "rm", "--force", "w/d")
		read("w/d", "mine\n")
	}
	if out := runCLI(t, "st", "w"); out != "D       "+filepath.Join("w", "d")+"\n" {
		t.Errorf("status: %q", out)
	}

	// A directory in the place of a file: an error, before any change.
	must(os.Remove(filepath.Join("w", "c")))
	must(os.Mkdir(filepath.Join("w", "c"), 0o700))
	must(os.WriteFile(filepath.Join("w", "c", "u"), []byte("mine\n"), 0o600))
	before := runCLI(t, "st", "w")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"rm", "--force", "w/c"}, nil, &stdout, &stderr); code == 0 || !bytes.Contains(stderr.Bytes(), []byte("E145001")) {
		t.Errorf("rm of an obstructed file: code=%d %q", code, stderr.String())
	}
	read("w/c/u", "mine\n")
	if after := runCLI(t, "st", "w"); after != before {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	runCLI(t, "rm", "--keep-local", "w/c")
	read("w/c/u", "mine\n")

	// svn empties the target of a symlink and then fails.
	must(os.Mkdir("outside", 0o700))
	must(os.WriteFile(filepath.Join("outside", "u"), []byte("mine\n"), 0o600))
	must(os.RemoveAll(filepath.Join("w", "e")))
	if err = os.Symlink(filepath.Join("..", "outside"), filepath.Join("w", "e")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	before = runCLI(t, "st", "w")
	stderr.Reset()
	if code := run(t.Context(), []string{"rm", "--force", "w/e/u"}, nil, &stdout, &stderr); code == 0 {
		t.Error("rm through a symlink succeeded")
	}
	if after := runCLI(t, "st", "w"); after != before {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	runCLI(t, "rm", "--force", "w/e")
	read("w/e/u", "mine\n")
	if code := run(t.Context(), []string{"rm", "--force", "w/e/u"}, nil, &stdout, &stderr); code == 0 {
		t.Error("rm through the symlink of a deleted directory succeeded")
	}
	read("w/e/u", "mine\n")
}
