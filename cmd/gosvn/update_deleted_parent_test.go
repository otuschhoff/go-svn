package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0, except for the switched directory, which svn cannot delete.
func TestUpdateBelowDeletedDirectory(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	check := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, args...)); got != want {
			t.Errorf("%q:\n%s\nwant:\n%s", args, got, want)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	url := repo.URL()
	runCLI(t, "co", url, "o")
	runCLI(t, "mkdir", "--parents", "o/h/i")
	write("o/h/i/f", "a\n")
	runCLI(t, "add", "o/h/i/f")
	runCLI(t, "ci", "-mx", "o")
	runCLI(t, "cp", "-mx", url+"/h", url+"/k")
	write("o/h/i/f", "b\n")
	write("o/h/i/n", "n\n")
	runCLI(t, "add", "o/h/i/n")
	runCLI(t, "ci", "-mx", "o")
	runCLI(t, "co", "-r2", url, "w")

	runCLI(t, "rm", "w/h")
	check("Updating 'w/h/i':\n   U w/h/i/f\n   A w/h/i/n\n   U w/h/i\n   U w/h\nUpdated to revision 3.\n", "up", "w/h/i")
	check("D       w/h\n", "st", "w")
	runCLI(t, "revert", "-R", "w")
	check("", "st", "w")
	check("Updating 'w':\nAt revision 3.\n", "up", "w")
	runCLI(t, "up", "-r2", "w")

	// The conflict of a moved directory is reported twice and counted once.
	runCLI(t, "mv", "w/h", "w/m")
	check("Updating 'w/h/i':\n   C w/h\n   U w/h/i/f\n   A w/h/i/n\n   U w/h/i\n   C w/h\nUpdated to revision 3.\nSummary of conflicts:\n  Tree conflicts: 1\n", "up", "w/h/i")
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "up", "-r2", "w")

	// A deleted directory keeps the location it was switched to.
	runCLI(t, "switch", url+"/h", "w/k")
	runCLI(t, "up", "-r2", "w/k")
	runCLI(t, "rm", "w/k")
	runCLI(t, "up", "w/k")
	runCLI(t, "revert", "-R", "w")
	check("    S   w/k\n", "st", "w")
	check("b\n", "cat", "w/k/i/f")
	runCLI(t, "up", "-r2", "w")
	runCLI(t, "rm", "w/k")
	runCLI(t, "up", "w")
	runCLI(t, "revert", "-R", "w")
	check("    S   w/k\n", "st", "w")
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "switch", url+"/k", "w/k")

	// Below a replacement only BASE changes: neither its files nor its properties are those of the copy.
	runCLI(t, "up", "o")
	runCLI(t, "ps", "p", "h", "o/h/i", "o/h/i/f")
	runCLI(t, "ps", "p", "k", "o/k/i", "o/k/i/f")
	write("o/k/i/n", "copy\n")
	runCLI(t, "add", "o/k/i/n")
	runCLI(t, "ci", "-mx", "o")
	write("o/h/i/f", "b\nc\n")
	runCLI(t, "rm", "o/h/i/n")
	runCLI(t, "ci", "-mx", "o")
	runCLI(t, "up", "-r4", "w")
	runCLI(t, "rm", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	write("w/h/i/f", "local\n")
	check("Updating 'w/h/i':\n   D w/h/i/n\n   U w/h/i/f\n   U w/h/i\n   U w/h\nUpdated to revision 5.\n", "up", "w/h/i")
	check("R  +    w/h\nM  +    w/h/i/f\n", "st", "w")
	if text, readErr := os.ReadFile(filepath.Join("w", "h", "i", "n")); readErr != nil || string(text) != "copy\n" {
		t.Errorf("copied file: %q, %v", text, readErr)
	}
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "up", "w")
	check("", "st", "w")
	check("b\nc\n", "cat", "w/h/i/f")
	check("h\n", "pg", "p", "w/h/i")
	check("h\n", "pg", "p", "w/h/i/f")

	// The delete markers of a copy inside the replacement stay.
	runCLI(t, "up", "-r4", "w")
	runCLI(t, "rm", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	runCLI(t, "rm", "w/h/i")
	runCLI(t, "up", "w/h/i")
	check("R  +    w/h\nD  +    w/h/i\n", "st", "w")
	runCLI(t, "revert", "-R", "w/h/i")
	check("R  +    w/h\n", "st", "w")
	runCLI(t, "revert", "-R", "w")

	// Conflicts are counted for each target of the update.
	runCLI(t, "up", "-r4", "w")
	runCLI(t, "rm", "w/h/i", "w/k/i")
	write("o/k/i/f", "k\n")
	runCLI(t, "ci", "-mx", "o")
	check("Updating 'w':\n   C w/h/i\n   D w/h/i/n\n   U w/h/i/f\n   C w/k/i\n   U w/k/i/f\nUpdated to revision 6.\nSummary of conflicts:\n  Tree conflicts: 2\n", "up", "w")

	// So do those of a folder that is new in BASE below it.
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "up", "o")
	runCLI(t, "mkdir", "o/h/i/new")
	write("o/h/i/new/f", "new\n")
	runCLI(t, "add", "o/h/i/new/f")
	runCLI(t, "ci", "-mx", "o")
	runCLI(t, "up", "-r6", "w")
	runCLI(t, "rm", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	runCLI(t, "rm", "w/h/i")
	runCLI(t, "up", "w/h/i")
	runCLI(t, "revert", "-R", "w/h/i")
	check("R  +    w/h\n", "st", "w")
	if _, statErr := os.Stat(filepath.Join("w", "h", "i", "new")); !os.IsNotExist(statErr) {
		t.Errorf("folder of BASE in the copy: %v", statErr)
	}

	// A local copy at the place of the new folder does not change that.
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "up", "-r6", "w")
	runCLI(t, "rm", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	runCLI(t, "cp", "w/k", "w/h/i/new")
	runCLI(t, "up", "w/h/i")
	runCLI(t, "revert", "-R", "w/h/i/new")
	if removeErr := os.RemoveAll(filepath.Join("w", "h", "i", "new")); removeErr != nil {
		t.Fatal(removeErr)
	}
	check("R  +    w/h\n", "st", "w") // a node of BASE would be missing

	// The copy keeps its externals when their folder is deleted from BASE only.
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "mkdir", "-mx", url+"/e")
	runCLI(t, "up", "o")
	runCLI(t, "ps", "svn:externals", "^/e ext", "o/k/i", "o/h/i/new")
	runCLI(t, "ci", "-mx", "o")
	runCLI(t, "cp", "-mx", url+"/h/i/new", url+"/k/i/new")
	runCLI(t, "up", "w")
	runCLI(t, "rm", "-mx", url+"/h/i/new")
	runCLI(t, "rm", "--force", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	runCLI(t, "up", "-r9", "w")
	check("Updating 'w/h/i':\n   D w/h/i/new\n   U w/h/i\n   U w/h\nUpdated to revision 11.\n", "up", "--depth", "immediates", "w/h/i")
	if _, statErr := os.Stat(filepath.Join("w", "h", "i", "new", "ext", ".svn")); statErr != nil {
		t.Errorf("external of the copy: %v", statErr)
	}

	// A folder deleted from the copy defines none.
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "up", "-r10", "w")
	runCLI(t, "rm", "--force", "w/h")
	runCLI(t, "cp", "w/k", "w/h")
	runCLI(t, "up", "-r9", "w")
	runCLI(t, "rm", "--force", "w/h/i/new")
	runCLI(t, "up", "w/h/i")
	if _, statErr := os.Stat(filepath.Join("w", "h", "i", "new")); !os.IsNotExist(statErr) {
		t.Errorf("deleted folder of the copy: %v", statErr)
	}
}

// Only the moves whose source goes away become copies. The expected output is that of svn 1.15.0.
func TestUpdateBreaksMovesBelowDeletedDirectory(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/h/i/f", url+"/h/i/j/x", url+"/z/x", url+"/out")
	runCLI(t, "co", url, "w")
	runCLI(t, "mv", "w/h/i/f", "w/out/f")
	runCLI(t, "mv", "w/h/i/j", "w/out/j")
	runCLI(t, "mv", "w/z", "w/out/j0")
	runCLI(t, "rm", "w/h")
	runCLI(t, "rm", "-mx", url+"/h/i/f", url+"/h/i/j")
	want := "Updating 'w/h/i':\n   D w/h/i/f\n   D w/h/i/j\n   U w/h/i\n   U w/h\nUpdated to revision 2.\n"
	if got := filepath.ToSlash(runCLI(t, "up", "w/h/i")); got != want {
		t.Errorf("update:\n%s\nwant:\n%s", got, want)
	}
	want = "D       w/h\nA  +    w/out/f\nA  +    w/out/j\nA  +    w/out/j0\n        > moved from w/z\nD       w/z\n        > moved to w/out/j0\n"
	if got := filepath.ToSlash(runCLI(t, "st", "w")); got != want {
		t.Errorf("status:\n%s\nwant:\n%s", got, want)
	}
}

// Deleting a folder forgets its externals at once, so a later update leaves alone what the user puts at their paths.
func TestUpdateKeepsWorkingCopyAtDeletedExternal(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/p/h", url+"/plain", url+"/ext/d", url+"/mine/d")
	runCLI(t, "co", url, "w")
	runCLI(t, "ps", "svn:externals", "^/ext e", "w/p/h")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "rm", "-mx", url+"/p/h")
	runCLI(t, "rm", "--force", "w/p/h")
	runCLI(t, "cp", "w/plain", "w/p/h")
	runCLI(t, "up", "--depth", "immediates", "w/p")
	runCLI(t, "co", url+"/mine", "w/p/h/e")
	if got, want := runCLI(t, "up", "w"), "Updating 'w':\nAt revision 3.\n"; filepath.ToSlash(got) != want {
		t.Errorf("update:\n%s\nwant:\n%s", got, want)
	}
	for _, name := range []string{".svn", "d"} {
		if _, statErr := os.Stat(filepath.Join("w", "p", "h", "e", name)); statErr != nil {
			t.Errorf("independent working copy: %v", statErr)
		}
	}
}

// A commit of a copy with --depth empty leaves file_external=0 on its children, which are no externals.
func TestRevertDeletedShallowCommittedCopy(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/src/s")
	runCLI(t, "co", url, "w")
	if err := os.WriteFile(filepath.Join("w", "src", "s", "f"), []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "w/src/s/f")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "cp", "w/src", "w/c")
	runCLI(t, "ci", "--depth", "empty", "-mx", "w/c")
	runCLI(t, "rm", "w/c")
	runCLI(t, "revert", "-R", "w/c")
	if text, readErr := os.ReadFile(filepath.Join("w", "c", "s", "f")); readErr != nil || string(text) != "f\n" {
		t.Errorf("reverted file: %q, %v", text, readErr)
	}
}
