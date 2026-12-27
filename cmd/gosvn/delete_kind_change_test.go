package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestDeleteBelowItemOfOtherKind(t *testing.T) {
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
	write := func(name, text string) {
		t.Helper()
		must(os.MkdirAll(filepath.Dir(name), 0o700))
		must(os.WriteFile(name, []byte(text), 0o600))
	}
	for _, name := range []string{"w/c", "w/d/f", "w/d/g", "w/e/f"} {
		write(name, "aaa\n")
	}
	runCLI(t, "add", "w/c", "w/d", "w/e")
	runCLI(t, "ci", "-mx", "w")

	must(os.RemoveAll("w/d"))
	write("w/d", "mine\n")
	if out := runCLI(t, "st", "w/d/f"); !strings.HasPrefix(out, "!  ") {
		t.Errorf("st: %q", out)
	}
	if out := runCLI(t, "diff", "w/d/f"); out != "" {
		t.Errorf("diff: %q", out)
	}
	runCLI(t, "rm", "w/d/f")
	runCLI(t, "revert", "-R", "w/d")
	must(os.RemoveAll("w/d"))
	write("w/d", "mine\n")
	runCLI(t, "rm", "--force", "w/d/f", "w/d/g")
	runCLI(t, "rm", "--force", "w/d", "w/d/f")
	if data, err := os.ReadFile("w/d"); err != nil || string(data) != "mine\n" {
		t.Errorf("w/d: %q, %v", data, err)
	}

	// The refused rm must not save the size and time of the file outside as those of the text base.
	write("outside/f", "aaa\n")
	write("outside/sub/x", "")
	write("outside/c", "mine\n")
	stamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	must(os.Chtimes("outside/f", stamp, stamp))
	must(os.RemoveAll("w/e"))
	if err := os.Symlink(filepath.Join("..", "outside"), "w/e"); err != nil {
		t.Skip(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"rm", "w/e/f"}, nil, &stdout, &stderr); code == 0 {
		t.Error("rm through a symlink succeeded")
	}
	must(os.Remove("w/e"))
	write("w/e/f", "bbb\n")
	must(os.Chtimes("w/e/f", stamp, stamp))
	if out := runCLI(t, "st", "w/e"); !strings.HasPrefix(out, "M ") {
		t.Errorf("modified file: status %q", out)
	}

	must(os.RemoveAll("w/e"))
	must(os.Symlink(filepath.Join("..", "outside", "sub"), "w/e"))
	// mv checks the directory that it moves: the nested checkout would lose its .svn.
	write("outside/d/x", "")
	must(os.Remove("w/d"))
	runCLI(t, "revert", "-R", "w/d")
	runCLI(t, "co", repo.URL()+"/e", "w/d/nested")
	if code := run(t.Context(), []string{"mv", "w/e/../d", "w/z"}, nil, &stdout, &stderr); code == 0 {
		t.Error("mv of a nested checkout succeeded")
	}
	if _, err := os.Lstat("w/d/nested/.svn"); err != nil {
		t.Error(err)
	}
	runCLI(t, "rm", "--force", "w/e/../c")
	if _, err := os.Lstat("w/c"); !os.IsNotExist(err) {
		t.Errorf("w/c: %v", err)
	}
	if _, err := os.Lstat("outside/c"); err != nil {
		t.Error(err)
	}
}
