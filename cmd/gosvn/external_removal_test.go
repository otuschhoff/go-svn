package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestRemovedExternals(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/t", url+"/x/k")
	if err = os.WriteFile("f", []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "import", "-m", "add f", "f", url+"/f")
	runCLI(t, "co", url+"/t", "w")
	define := func(value string) string {
		t.Helper()
		runCLI(t, "ps", "svn:externals", value, "w")
		return runCLI(t, "up", "w")
	}
	define("^/x p/q/a\n^/f fe")
	if err = os.WriteFile("w/fe", []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An edited file external stays, as an unversioned file.
	if out := define("^/x p/q/a"); !strings.Contains(out, "Left local modifications as '"+filepath.FromSlash("w/fe")+"'\n") {
		t.Errorf("removal of an edited file external:\n%s", out)
	}
	if data, readErr := os.ReadFile("w/fe"); readErr != nil || string(data) != "edited\n" {
		t.Errorf("edited file external: %q, %v", data, readErr)
	}
	if out := runCLI(t, "st", "w/fe"); !strings.HasPrefix(out, "?") {
		t.Errorf("status of the former external: %s", out)
	}
	// The empty directories of the old external do not obstruct the new one for good.
	define("^/x other")
	if _, err = os.Lstat("w/p"); !os.IsNotExist(err) {
		t.Errorf("empty parent directory: %v", err)
	}
	define("^/x p")
	if _, err = os.Stat("w/p/k"); err != nil {
		t.Error(err)
	}
}
