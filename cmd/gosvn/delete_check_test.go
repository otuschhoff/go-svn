package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestDeleteChecksAllTargetsFirst(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	a, dir, mod, none := filepath.Join("wc", "a"), filepath.Join("wc", "dir"), filepath.Join("wc", "mod"), filepath.Join("wc", "none")
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(name+t.Name()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(a)
	write(mod)
	runCLI(t, "add", a, mod)
	runCLI(t, "mkdir", dir)
	runCLI(t, "ci", "-mx", "wc")
	if err := os.WriteFile(mod, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "new"))
	const force = ": Use --force to override this restriction (local modifications may be lost)\n"
	for _, tt := range []struct{ target, code, want string }{
		{none, "E200005", "' is not under version control\n"},
		{dir, "E200005", "new' is not under version control\n"},
		{mod, "E195006", "mod' has local modifications -- commit or revert them first\n"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"rm", a, tt.target}, strings.NewReader(""), &stdout, &stderr)
		if got := stderr.String(); code != 1 || stdout.Len() > 0 || !strings.Contains(got, tt.code+force) || !strings.HasSuffix(got, tt.want) {
			t.Errorf("rm %s: exit %d\nstdout: %s\nstderr: %s", tt.target, code, &stdout, got)
		}
		if _, err := os.Stat(a); err != nil {
			t.Fatalf("rm %s: the first target is gone: %v", tt.target, err)
		}
	}
	runCLI(t, "rm", "--force", a, mod, dir)
}
