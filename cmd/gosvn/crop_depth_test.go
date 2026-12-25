package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// A smaller sticky depth is applied before the update starts, and keeps local modifications.
func TestSetDepthCrops(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	t.Chdir("wc")
	kept, dir := filepath.Join("d", "kept"), filepath.Join("d", "e")
	runCLI(t, "mkdir", "d", dir, "g")
	for _, name := range []string{kept, filepath.Join("d", "deleted"), filepath.Join(dir, "f"), filepath.Join("g", "f")} {
		if err := os.WriteFile(name, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", name)
	}
	runCLI(t, "ci", "-mx")
	runCLI(t, "up")
	if err := os.WriteFile(kept, []byte("local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "rm", filepath.Join("d", "deleted"))

	want := "D         " + filepath.Join("d", "deleted") + "\nD         " + dir + "\nD         g\nUpdating '.':\n"
	if got := runCLI(t, "up", "--set-depth", "empty"); !strings.HasPrefix(got, want) {
		t.Errorf("update printed %q, want prefix %q", got, want)
	}
	if got := runCLI(t, "st"); got != "M       "+kept+"\n" {
		t.Errorf("status %q", got)
	}
	if got := runCLI(t, "info", "d"); !strings.Contains(got, "Depth: empty\n") {
		t.Errorf("a directory kept for its modified file has depth empty:\n%s", got)
	}
	if got := runCLI(t, "up", "--set-depth", "exclude", "d"); got != "" {
		t.Errorf("exclude of a modified directory printed %q", got)
	}
	runCLI(t, "up", "--set-depth", "infinity")
	if got := runCLI(t, "up", "--set-depth", "exclude", "g"); got != "D    g\n" {
		t.Errorf("exclude printed %q", got)
	}
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"up", "--set-depth", "exclude", "g"}, strings.NewReader(""), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "E155010") {
		t.Errorf("exclude of an excluded directory: %d %q", code, stderr.String())
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != "local\n" { //nolint:gosec // the test names the file
		t.Errorf("kept file %q, %v", data, err)
	}
}
