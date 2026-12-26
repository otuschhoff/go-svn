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
	// An external that is gone in part still makes room.
	define("^/x r/s/a")
	if err = os.RemoveAll(filepath.FromSlash("w/r/s")); err != nil {
		t.Fatal(err)
	}
	define("^/x other")
	if _, err = os.Lstat("w/r"); !os.IsNotExist(err) {
		t.Errorf("empty parent directory above a missing one: %v", err)
	}
	// Directories that another external versions stay.
	runCLI(t, "mkdir", "--parents", "-mx", url+"/o/q")
	define("^/o v\n^/x v/q/a")
	define("^/o v")
	if _, err = os.Stat(filepath.FromSlash("w/v/q")); err != nil {
		t.Errorf("directory of the outer external: %v", err)
	}
	// Files left in an external do not keep the directory above it from exclusion.
	runCLI(t, "mkdir", "w/d")
	runCLI(t, "ps", "svn:externals", "^/x e", "w/d")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	unversioned := filepath.FromSlash("w/d/e/u")
	if err = os.WriteFile(unversioned, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := runCLI(t, "up", "--set-depth", "exclude", "w/d"); !strings.Contains(out, "Left local modifications as '"+filepath.FromSlash("w/d/e")+"'\n") || !strings.Contains(out, "D    "+filepath.FromSlash("w/d")+"\n") {
		t.Errorf("exclusion:\n%s", out)
	}
	if _, err = os.Stat(unversioned); err != nil {
		t.Error(err)
	}
	if out := runCLI(t, "up", "w"); strings.Contains(out, filepath.FromSlash("w/d")) {
		t.Errorf("update after the exclusion:\n%s", out)
	}
	// Unversioned directories inside another external make room too.
	define("^/o v\n^/x v/n/m/a")
	define("^/o v")
	if _, err = os.Lstat(filepath.FromSlash("w/v/n")); !os.IsNotExist(err) {
		t.Errorf("empty directory in the outer external: %v", err)
	}
	define("^/o v\n^/x v/n")
	if _, err = os.Stat(filepath.FromSlash("w/v/n/k")); err != nil {
		t.Error(err)
	}
	// Other local files beside the leftovers keep the directory.
	runCLI(t, "mkdir", "w/g")
	runCLI(t, "ps", "svn:externals", "^/x p/e", "w/g")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	for _, name := range []string{"w/g/p/e/u", "w/g/p/mine"} {
		if err = os.WriteFile(filepath.FromSlash(name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "up", "--set-depth", "exclude", "w/g")
	if out := runCLI(t, "info", "w/g"); !strings.Contains(out, "Depth: empty\n") {
		t.Errorf("directory with other local files:\n%s", out)
	}
}
