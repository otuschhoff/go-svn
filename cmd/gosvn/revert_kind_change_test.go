package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// The expected results are those of svn 1.15.0, apart from the order of the lines.
func TestRevertReplacesItemOfOtherKind(t *testing.T) {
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
		if writeErr := os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	read := func(name, want string) {
		t.Helper()
		if text, readErr := os.ReadFile(filepath.FromSlash(name)); readErr != nil || string(text) != want {
			t.Errorf("%s: %q, %v", name, text, readErr)
		}
	}
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d", "w/d/s")
	write("w/d/s/f", "f\n")
	write("w/c", "c\n")
	runCLI(t, "add", "w/d/s/f", "w/c")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")

	// A file in the place of a directory: added, copied, unversioned.
	const directory = "Reverted 'w/d'\nReverted 'w/d/s'\nReverted 'w/d/s/f'\n"
	runCLI(t, "rm", "w/d")
	write("w/d", "new\n")
	runCLI(t, "add", "w/d")
	check(directory, "revert", "-R", "w/d")
	runCLI(t, "rm", "w/d")
	runCLI(t, "cp", "w/c", "w/d")
	check(directory, "revert", "-R", "w")
	runCLI(t, "rm", "w/d")
	write("w/d", "new\n")
	check(directory, "revert", "-R", "w/d")
	check("", "st", "w")
	read("w/d/s/f", "f\n")

	// A directory in the place of a file: added, copied, unversioned.
	runCLI(t, "rm", "w/c")
	runCLI(t, "mkdir", "w/c")
	check("Reverted 'w/c'\n", "revert", "-R", "w/c")
	runCLI(t, "rm", "w/c")
	runCLI(t, "cp", "w/d", "w/c")
	write("w/c/unversioned", "u\n")
	runCLI(t, "revert", "-R", "w/c")
	runCLI(t, "rm", "w/c")
	if err = os.Mkdir(filepath.Join("w", "c"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("w/c/unversioned", "u\n")
	check("Reverted 'w/c'\n", "revert", "w/c")
	check("", "st", "w")
	read("w/c", "c\n")

	// A working copy in the place of a file stays.
	const skipped = "Skipped 'w/c' -- An obstructing working copy was found\n"
	runCLI(t, "rm", "w/c")
	runCLI(t, "co", repo.URL()+"/d/s", "w/c")
	check(skipped+"Reverted 'w/c'\n", "revert", "-R", "w")
	check(skipped, "revert", "-R", "w")
	read("w/c/f", "f\n")
	if err = os.RemoveAll(filepath.Join("w", "c")); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "revert", "w/c")

	// Nothing is removed through a symlink.
	if err = os.Mkdir("outside", 0o700); err != nil {
		t.Fatal(err)
	}
	write("outside/s", "mine\n")
	runCLI(t, "rm", "w/d")
	if err = os.Symlink(filepath.Join("..", "outside"), filepath.Join("w", "d")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"revert", "-R", "w/d"}, nil, &stdout, &stderr); code == 0 {
		t.Errorf("revert through a symlink: %q", stdout.String())
	}
	read("outside/s", "mine\n")
}

// Copies and local edits that revert must not touch.
func TestRevertKeepsObstructingContent(t *testing.T) {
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
	write := func(name, text string) {
		t.Helper()
		must(os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600))
	}
	read := func(name, want string) {
		t.Helper()
		if text, readErr := os.ReadFile(filepath.FromSlash(name)); readErr != nil || string(text) != want {
			t.Errorf("%s: %q, %v", name, text, readErr)
		}
	}
	fresh := func() {
		t.Helper()
		must(os.RemoveAll("w"))
		runCLI(t, "co", repo.URL(), "w")
	}
	fresh()
	runCLI(t, "mkdir", "w/d", "w/d/s", "w/k")
	write("w/d/s/f", "f\n")
	write("w/c", "c\n")
	runCLI(t, "add", "w/d/s/f", "w/c")
	runCLI(t, "ci", "-mx", "w")

	// A checkout in the place of a directory that is scheduled to become a file.
	fresh()
	runCLI(t, "rm", "w/d")
	write("w/d", "new\n")
	runCLI(t, "add", "w/d")
	must(os.Remove(filepath.Join("w", "d")))
	runCLI(t, "co", repo.URL()+"/d", "w/d")
	write("w/d/s/f", "edit\n")
	if out := runCLI(t, "revert", "-R", "w"); !strings.Contains(out, "Skipped") {
		t.Errorf("revert over a checkout: %q", out)
	}
	read("w/d/s/f", "edit\n")

	// A checkout of the old format stays, a directory with the name of the database is no checkout.
	fresh()
	must(os.Remove(filepath.Join("w", "c")))
	must(os.MkdirAll(filepath.Join("w", "c", ".svn"), 0o700))
	write("w/c/.svn/entries", "10\n")
	write("w/c/mine", "mine\n")
	runCLI(t, "revert", "-R", "w")
	read("w/c/mine", "mine\n")
	must(os.RemoveAll(filepath.Join("w", "c")))
	must(os.MkdirAll(filepath.Join("w", "c", ".svn", "wc.db"), 0o700))
	runCLI(t, "revert", "-R", "w")
	read("w/c", "c\n")

	// A copy below a directory that is now a file.
	runCLI(t, "cp", "w/c", "w/d/copied")
	must(os.RemoveAll(filepath.Join("w", "d")))
	write("w/d", "new\n")
	runCLI(t, "revert", "-R", "w")
	read("w/d/s/f", "f\n")

	// A symlink to a working copy is no checkout.
	must(os.Remove(filepath.Join("w", "c")))
	if err = os.Symlink(".", filepath.Join("w", "c")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	runCLI(t, "revert", "-R", "w")
	read("w/c", "c\n")
	must(os.Remove(filepath.Join("w", "c")))
	must(os.Symlink("k", filepath.Join("w", "c")))
	write("w/k/mine", "mine\n")
	runCLI(t, "revert", "-R", "w")
	read("w/c", "c\n")
	read("w/k/mine", "mine\n") // only the link is removed
	must(os.Remove(filepath.Join("w", "k", "mine")))

	// A symlink in the place of a directory: revert fails and changes nothing.
	runCLI(t, "cp", "w/c", "w/d/copied")
	must(os.RemoveAll(filepath.Join("w", "d")))
	must(os.Symlink("k", filepath.Join("w", "d")))
	write("w/k/copied", "mine\n")
	before := runCLI(t, "st", "w")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"revert", "-R", "w"}, nil, &stdout, &stderr); code == 0 {
		t.Errorf("revert through a symlink: %q", stdout.String())
	}
	if after := runCLI(t, "st", "w"); after != before {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	read("w/k/copied", "mine\n")
	if _, err = os.Lstat(filepath.Join("w", "k", "s")); !os.IsNotExist(err) {
		t.Errorf("created through a symlink: %v", err)
	}
}

func TestRevertObstructionLimits(t *testing.T) {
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
	write := func(name, text string) {
		t.Helper()
		must(os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600))
	}
	read := func(name, want string) {
		t.Helper()
		if text, readErr := os.ReadFile(filepath.FromSlash(name)); readErr != nil || string(text) != want {
			t.Errorf("%s: %q, %v", name, text, readErr)
		}
	}
	fails := func(args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), args, nil, &stdout, &stderr); code == 0 {
			t.Errorf("%q succeeded: %q", args, stdout.String())
		}
	}
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d", "w/d/s", "w/e")
	write("w/c", "c\n")
	write("w/d/s/f", "f\n")
	runCLI(t, "add", "w/c", "w/d/s/f")
	runCLI(t, "ci", "-mx", "w")

	// The text base cannot be fetched: the content in the place of the file stays.
	runCLI(t, "co", "--store-pristine=no", repo.URL(), "n")
	must(os.Remove(filepath.Join("n", "c")))
	must(os.Mkdir(filepath.Join("n", "c"), 0o700))
	write("n/c/mine", "mine\n")
	format := filepath.Join(repo.Path(), "format")
	must(os.Rename(format, format+".off"))
	fails("revert", "-R", "n")
	read("n/c/mine", "mine\n")
	must(os.Rename(format+".off", format))
	runCLI(t, "revert", "-R", "n")
	read("n/c", "c\n")
	must(os.RemoveAll(filepath.Join("n", "d")))
	write("n/d", "mine\n")
	must(os.Rename(format, format+".off"))
	fails("revert", "-R", "n")
	read("n/d", "mine\n")
	must(os.Rename(format+".off", format))
	runCLI(t, "revert", "-R", "n")
	read("n/d/s/f", "f\n")

	// A failed fetch keeps conflicts, their files and scheduled additions too.
	write("w/c", "c2\n")
	runCLI(t, "ci", "-mx", "w")
	write("n/c", "mine\n")
	runCLI(t, "up", "--accept=postpone", "n")
	runCLI(t, "cp", "n/d/s/f", "n/copy")
	write("n/copy", "mine\n")
	must(os.Remove(filepath.Join("n", "d", "s", "f")))
	before := runCLI(t, "st", "n")
	must(os.Rename(format, format+".off"))
	fails("revert", "-R", "n")
	read("n/c.mine", "mine\n")
	read("n/copy", "mine\n")
	if after := runCLI(t, "st", "n"); after != before {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	must(os.Rename(format+".off", format))
	runCLI(t, "revert", "-R", "n")
	read("n/c", "c2\n")
	read("n/d/s/f", "f\n")
	write("w/c", "c\n")
	runCLI(t, "ci", "-mx", "w")

	// A checkout of the old format is skipped as a whole, before anything below it is removed.
	runCLI(t, "cp", "w/c", "w/d/copied")
	must(os.RemoveAll(filepath.Join("w", "d")))
	must(os.MkdirAll(filepath.Join("w", "d", ".svn"), 0o700))
	write("w/d/.svn/entries", "10\n")
	write("w/d/copied", "mine\n")
	if out := runCLI(t, "revert", "-R", "w"); !strings.HasPrefix(out, "Skipped") || strings.Contains(out, "Reverted") {
		t.Errorf("revert over an old checkout: %q", out)
	}
	read("w/d/copied", "mine\n")
	must(os.RemoveAll(filepath.Join("w", "d")))
	runCLI(t, "revert", "-R", "w")

	// The working copy is reached through a symlink.
	if err = os.Symlink(".", "alias"); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	write("w/c", "edit\n")
	runCLI(t, "revert", "-R", "alias/w")
	read("w/c", "c\n")

	// Text bases that only a working file has: expanded keywords, and an unchanged link to a directory.
	write("w/k", "$Rev$\n")
	must(os.Symlink("e", filepath.Join("w", "l")))
	runCLI(t, "add", "w/k", "w/l")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "n")
	runCLI(t, "ps", "svn:keywords", "Rev", "n/k")
	write("n/k", "$Rev: 1 $\n")
	must(os.Rename(format, format+".off"))
	runCLI(t, "revert", "-R", "n")
	must(os.Rename(format+".off", format))
	read("n/k", "$Rev$\n")
	if link, linkErr := os.Readlink(filepath.Join("n", "l")); linkErr != nil || link != "e" {
		t.Errorf("versioned symlink: %q, %v", link, linkErr)
	}

	// Resolving a conflict of a move does not drop the text base of the link again.
	write("w/d/s/f", "f2\n")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "mv", "n/d", "n/moved")
	if out := runCLI(t, "up", "--accept=postpone", "n"); !strings.Contains(out, "Tree conflicts: 1") {
		t.Errorf("update below a moved directory: %q", out)
	}
	must(os.Rename(format, format+".off"))
	runCLI(t, "revert", "-R", "n")
	must(os.Rename(format+".off", format))
	if link, linkErr := os.Readlink(filepath.Join("n", "l")); linkErr != nil || link != "e" {
		t.Errorf("versioned symlink: %q, %v", link, linkErr)
	}
	must(os.RemoveAll(filepath.Join("n", "moved")))

	// The file of a property conflict is not removed through a symlink.
	runCLI(t, "ps", "p", "theirs", "w/e")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "ps", "p", "mine", "n/e")
	runCLI(t, "up", "--accept=postpone", "n")
	if _, err = os.Stat(filepath.Join("n", "e", "dir_conflicts.prej")); err != nil {
		t.Fatal(err)
	}
	// Nothing to remove if a file is in the place of the directory.
	must(os.RemoveAll(filepath.Join("n", "e")))
	write("n/e", "mine\n")
	runCLI(t, "revert", "n/e")
	if out := runCLI(t, "st", "n/e"); out != "" {
		t.Errorf("status of a reverted directory: %q", out)
	}
	runCLI(t, "up", "-r", "PREV", "n/e")
	runCLI(t, "ps", "p", "mine", "n/e")
	runCLI(t, "up", "--accept=postpone", "n/e")
	must(os.Mkdir("outside", 0o700))
	write("outside/dir_conflicts.prej", "mine\n")
	must(os.RemoveAll(filepath.Join("n", "e")))
	must(os.Symlink(filepath.Join("..", "outside"), filepath.Join("n", "e")))
	runCLI(t, "revert", "n/e")
	read("outside/dir_conflicts.prej", "mine\n")

	// Nor through one in the place of a parent: resolve stops before any change, rm leaves the file.
	runCLI(t, "ps", "p", "theirs", "w/d/s")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "ps", "p", "mine", "n/d/s")
	runCLI(t, "up", "--accept=postpone", "n/d")
	if runtime.GOOS != "windows" && os.Geteuid() != 0 { // An unreadable parent is an error, not a symlink.
		before = runCLI(t, "st", "n")
		must(os.Chmod(filepath.Join("n", "d"), 0o600))
		fails("rm", "--keep-local", "n/d")
		must(os.Chmod(filepath.Join("n", "d"), 0o700))
		if after := runCLI(t, "st", "n"); after != before {
			t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
		}
	}
	must(os.Rename(filepath.Join("n", "d"), "moved"))
	must(os.Symlink(filepath.Join("..", "moved"), filepath.Join("n", "d")))
	before = runCLI(t, "st", "n")
	fails("resolve", "--accept=working", "n/d/s")
	if after := runCLI(t, "st", "n"); after != before || !strings.Contains(after, "Property conflicts: 1") {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	runCLI(t, "rm", "--keep-local", "n/d")
	if _, err = os.Stat(filepath.Join("moved", "s", "dir_conflicts.prej")); err != nil {
		t.Error(err)
	}

	// A symlink in the place of an empty directory stays, one with children is an error.
	for _, target := range []string{"../w/c", "nowhere", "."} {
		must(os.RemoveAll(filepath.Join("w", "e")))
		must(os.Symlink(target, filepath.Join("w", "e")))
		runCLI(t, "revert", "w/e")
		if out := runCLI(t, "revert", "-R", "w"); strings.Contains(out, "Skipped") {
			t.Errorf("revert with a symlink to %s: %q", target, out)
		}
		if link, linkErr := os.Readlink(filepath.Join("w", "e")); linkErr != nil || filepath.ToSlash(link) != target {
			t.Errorf("symlink to %s: %q, %v", target, link, linkErr)
		}
	}
	must(os.RemoveAll(filepath.Join("w", "d")))
	must(os.Symlink(".", filepath.Join("w", "d")))
	fails("revert", "-R", "w")
}

// The command line refuses these earlier, the Go API does not.
func TestObstructedParentAPI(t *testing.T) {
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
	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d", "w/d/s")
	must(os.WriteFile(filepath.Join("w", "d", "f"), []byte("f\n"), 0o600))
	must(os.WriteFile(filepath.Join("w", "d", "g"), []byte("g\n"), 0o600))
	runCLI(t, "add", "w/d/f", "w/d/g")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "co", repo.URL(), "n")
	must(os.WriteFile(filepath.Join("w", "d", "f"), []byte("f2\n"), 0o600))
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "rm", "n/d/f", "n/d/g")
	runCLI(t, "ps", "p", "v", "n/d/s")
	runCLI(t, "up", "--accept=postpone", "n")
	database, err := wc.Open(t.Context(), "n", wc.Options{Writable: true})
	must(err)
	t.Cleanup(func() { _ = database.Close() })
	unchanged := func(before string, err error) {
		t.Helper()
		if err == nil {
			t.Error("no error")
		}
		if after := runCLI(t, "st", "n"); after != before {
			t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
		}
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		must(os.Remove(filepath.Join("n", "d", "s")))
		must(os.WriteFile(filepath.Join("n", "d", "s"), []byte("mine\n"), 0o600))
		before := runCLI(t, "st", "n")
		for _, name := range []string{"s", "f", "g"} {
			must(os.Chmod(filepath.Join("n", "d"), 0o600))
			err = database.Revert(t.Context(), filepath.Join("n", "d", name), wc.RevertOptions{Depth: svn.DepthInfinity})
			must(os.Chmod(filepath.Join("n", "d"), 0o700))
			unchanged(before, err)
		}

		// A directory that cannot be inspected in the place of a deleted file.
		must(os.MkdirAll(filepath.Join("n", "d", "g", ".svn"), 0o700))
		must(os.Chmod(filepath.Join("n", "d", "g"), 0o600))
		err = database.Revert(t.Context(), filepath.Join("n", "d", "g"), wc.RevertOptions{Depth: svn.DepthInfinity})
		must(os.Chmod(filepath.Join("n", "d", "g"), 0o700))
		must(os.RemoveAll(filepath.Join("n", "d", "g")))
		unchanged(before, err)
	}

	must(os.Rename(filepath.Join("n", "d"), "moved"))
	if err = os.Symlink(filepath.Join("..", "moved"), filepath.Join("n", "d")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	must(os.WriteFile(filepath.Join("moved", "f"), []byte("mine\n"), 0o600))
	before := runCLI(t, "st", "n")
	unchanged(before, database.ResolveWithChoice(t.Context(), filepath.Join("n", "d", "f"), wc.ConflictTheirs))
	if text, readErr := os.ReadFile(filepath.Join("moved", "f")); readErr != nil || string(text) != "mine\n" {
		t.Errorf("file behind the symlink: %q, %v", text, readErr)
	}
}

// Changelist-filtered recursive revert must still inspect directories for
// obstructing checkouts before applying the changelist filter (matching svn 1.15.0).
func TestRevertChangelistObstructions(t *testing.T) {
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
	write := func(name, text string) {
		t.Helper()
		must(os.WriteFile(filepath.FromSlash(name), []byte(text), 0o600))
	}
	read := func(name, want string) {
		t.Helper()
		if text, readErr := os.ReadFile(filepath.FromSlash(name)); readErr != nil || string(text) != want {
			t.Errorf("%s: %q, %v", name, text, readErr)
		}
	}

	runCLI(t, "co", repo.URL(), "w")
	runCLI(t, "mkdir", "w/d")
	write("w/a", "a\n")
	write("w/d/f", "f\n")
	write("w/d/u", "u\n")
	runCLI(t, "add", "w/a", "w/d/f", "w/d/u")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "cl", "cl", "w/a", "w/d/f")

	// A nested working copy at w/d must not be entered even when w/d/f is in the outer changelist.
	runCLI(t, "co", repo.URL()+"/d", "nested")
	must(os.RemoveAll(filepath.Join("w", "d")))
	must(os.Rename("nested", filepath.Join("w", "d")))
	write("w/a", "a-mod\n")
	write("w/d/f", "nested-edit\n")
	runCLI(t, "revert", "-R", "--cl", "cl", "w")
	read("w/a", "a\n")
	read("w/d/f", "nested-edit\n")

	// Restore w/d as part of the outer working copy for permission tests.
	must(os.RemoveAll(filepath.Join("w", "d")))
	runCLI(t, "cl", "--remove", "w/d/f")
	runCLI(t, "revert", "-R", "w")

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}

	// An unrelated unreadable regular file does not interfere with changelist revert.
	write("w/a", "a-mod\n")
	must(os.Chmod(filepath.Join("w", "d", "u"), 0o000))
	runCLI(t, "revert", "-R", "--cl", "cl", "w")
	must(os.Chmod(filepath.Join("w", "d", "u"), 0o600))
	read("w/a", "a\n")

	// An unrelated unreadable directory causes preflight inspection to fail
	// (matching svn 1.15.0) without reverting selected files.
	write("w/a", "a-mod\n")
	must(os.Chmod(filepath.Join("w", "d"), 0o600))
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"revert", "-R", "--cl", "cl", "w"}, nil, &stdout, &stderr)
	must(os.Chmod(filepath.Join("w", "d"), 0o700))
	if code == 0 {
		t.Errorf("revert succeeded with unreadable directory: %q", stdout.String())
	}
	read("w/a", "a-mod\n")

	// An unrelated file obstructed by an unreadable directory fails the same way.
	must(os.Remove(filepath.Join("w", "d", "u")))
	must(os.Mkdir(filepath.Join("w", "d", "u"), 0o600))
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"revert", "-R", "--cl", "cl", "w"}, nil, &stdout, &stderr)
	must(os.Chmod(filepath.Join("w", "d", "u"), 0o700))
	if code == 0 {
		t.Errorf("revert succeeded with unreadable obstructing directory: %q", stdout.String())
	}
	read("w/a", "a-mod\n")
}
