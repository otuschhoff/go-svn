package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The repository is gone, so only what update does before it connects can succeed.
func TestUpdateBeforeConnecting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), dir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	t.Chdir(t.TempDir())
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "co", u, "wc")
	write("wc/f", "1\n")
	write("wc/g", "1\n")
	runCLI(t, "add", "wc/f", "wc/g")
	runCLI(t, "ci", "wc", "-mx")
	runCLI(t, "co", u, "other")
	write("other/f", "2\n")
	write("other/g", "2\n")
	runCLI(t, "ci", "other", "-mx")
	write("wc/f", "3\n")
	write("wc/g", "3\n")
	runCLI(t, "up", "--accept", "postpone", "wc")
	for _, name := range []string{"wc/g.mine", "wc/g.r1", "wc/g.r2"} {
		if err := os.Remove(filepath.FromSlash(name)); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "mkdir", "wc/new")
	runCLI(t, "mkdir", "wc/new/sub")
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".gone"); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		target, want string
		fails        bool
	}{
		{"wc", "Updating 'wc':\n", true},
		{"wc/none", "Updating 'wc/none':\n", true},
		{"wc/g", "Updating 'wc/g':\n", true}, // Without its marker files the conflict is resolved.
		{"wc/none/x", "Skipped 'wc/none/x'\n", true},
		{"wc/f", "Skipped 'wc/f' -- Node remains in conflict\nSummary of conflicts:\n  Skipped paths: 1\n", false},
		{"wc/new/sub", "Skipped 'wc/new/sub' -- Has no versioned parent\nSummary of conflicts:\n  Skipped paths: 1\n", false},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"up", filepath.FromSlash(tt.target)}, strings.NewReader(""), &stdout, &stderr)
		if got := strings.ReplaceAll(stdout.String(), `\`, "/"); got != tt.want || (code != 0) != tt.fails {
			t.Errorf("up %s: exit %d, stderr %s\ngot:\n%s\nwant:\n%s", tt.target, code, &stderr, got, tt.want)
		}
	}
}
