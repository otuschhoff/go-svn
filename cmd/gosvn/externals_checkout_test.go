package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The expected output is that of svn 1.15.0.
func TestDroppedExternals(t *testing.T) {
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
	url := repo.URL()
	runCLI(t, "mkdir", "-mx", url+"/a", url+"/l")
	runCLI(t, "co", url, "w")
	runCLI(t, "ps", "svn:externals", "^/a ext", "w/l")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	check(" U   w/l\nRemoved external 'w/l/ext'\nChecked out revision 1.\n", "co", "-r1", url, "w")
	check("", "st", "w")
	runCLI(t, "up", "w")
	check("Removed external 'w/l/ext'\nChecked out revision 2.\n", "co", "--depth", "immediates", url, "w")
	runCLI(t, "up", "--set-depth", "infinity", "w")

	// A new working copy inside another one does not take over its externals.
	runCLI(t, "co", url, "outer")
	runCLI(t, "ps", "svn:externals", "^/a ext", "outer")
	runCLI(t, "up", "outer")
	runCLI(t, "co", url+"/a", "outer/new/ext")
	check("Checked out revision 2.\n", "co", url+"/a", "outer/new")
	check("?       outer/new/ext\n", "st", "outer/new")

	runCLI(t, "mkdir", "outer/gone")
	if err = os.RemoveAll(filepath.Join("outer", "gone")); err != nil {
		t.Fatal(err)
	}
	check("Checked out revision 2.\n", "co", url+"/a", "outer/gone")

	// A locked external stays registered until an update can remove it.
	lock := func(rel ...string) {
		t.Helper()
		parts := append(append([]string(nil), rel...), ".svn", "wc.db")
		db, openErr := sql.Open("sqlite", filepath.Join(parts...))
		if openErr != nil {
			t.Fatal(openErr)
		}
		_, openErr = db.ExecContext(t.Context(), "INSERT INTO WC_LOCK VALUES(1,'',-1)")
		if closeErr := db.Close(); openErr != nil || closeErr != nil {
			t.Fatal(openErr, closeErr)
		}
	}
	lock("w", "l", "ext")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"--non-interactive", "up", "-r1", "w"}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.HasSuffix(stdout.String(), " locked.\nUpdated to revision 1.\n") || !strings.Contains(stderr.String(), "warning: W205011: Error handling externals definition for '"+filepath.FromSlash("w/l/ext")+"':\n") {
		t.Errorf("up: %d\n%s\n%s", code, stdout.String(), stderr.String())
	}
	check("X       w/l/ext\n\nPerforming status on external item at 'w/l/ext':\n  L     w/l/ext\n", "st", "w")
	runCLI(t, "cleanup", "w/l/ext")
	check("Updating 'w':\nRemoved external 'w/l/ext'\nUpdated to revision 1.\n", "up", "-r1", "w")
	check("", "st", "w")

	// The same if the directory with the definition is gone.
	runCLI(t, "up", "w")
	runCLI(t, "rm", "-mx", url+"/l")
	lock("w", "l", "ext")
	if code := run(t.Context(), []string{"--non-interactive", "up", "w"}, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Errorf("up: %d", code)
	}
	runCLI(t, "cleanup", "w/l/ext")
	check("Updating 'w':\nRemoved external 'w/l/ext'\nUpdated to revision 3.\n", "up", "w")
	check("", "st", "w")

	// An update of the parent also removes the externals that an external lost.
	runCLI(t, "mkdir", "-mx", url+"/b", url+"/c")
	runCLI(t, "co", url+"/b", "b")
	runCLI(t, "ps", "svn:externals", "^/a in", "b")
	runCLI(t, "ci", "-mx", "b")
	runCLI(t, "co", url+"/c", "c")
	runCLI(t, "ps", "svn:externals", "^/b ext", "c")
	runCLI(t, "up", "c")
	runCLI(t, "pd", "svn:externals", "b")
	runCLI(t, "ci", "-mx", "b")
	check("Updating 'c':\n\nFetching external item into 'c/ext':\n U   c/ext\nRemoved external 'c/ext/in'\nUpdated external to revision 6.\n\nAt revision 6.\n", "up", "c")

	// A locked nested external survives both a direct external update and a
	// subsequent parent update when its defining directory is deleted, and is
	// removed once unlocked. Per svn 1.15.0, direct update prints W205011 for
	// the child while parent update suppresses W205011 for the child.
	runCLI(t, "mkdir", "-mx", url+"/b/d")
	runCLI(t, "up", "b")
	runCLI(t, "ps", "svn:externals", "^/a in", "b/d")
	runCLI(t, "ci", "-mx", "b")
	runCLI(t, "up", "c")
	runCLI(t, "rm", "-mx", url+"/b/d")
	lock("c", "ext", "d", "in")

	childWarn := "warning: W205011: Error handling externals definition for '" + filepath.FromSlash("c/ext/d/in") + "':\n"
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"--non-interactive", "up", "c/ext"}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), childWarn) || !strings.Contains(stderr.String(), "warning: W155004:") {
		t.Errorf("direct up c/ext: %d\n%s\n%s", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"--non-interactive", "up", "c"}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		strings.Contains(stderr.String(), childWarn) || !strings.Contains(stderr.String(), "warning: W155004:") {
		t.Errorf("parent up c: %d\n%s\n%s", code, stdout.String(), stderr.String())
	}

	runCLI(t, "cleanup", "c/ext/d/in")
	check("Updating 'c':\n\nFetching external item into 'c/ext':\nRemoved external 'c/ext/d/in'\nUpdated external to revision 9.\n\nAt revision 9.\n", "up", "c")
	check("", "st", "c/ext")

	// Excluding a defining directory while a multi-component external
	// (vendor/ext) is locked still excludes w/e, keeps the registration until
	// cleanup, and removes the external plus empty intermediate/excluded
	// directories on the next update (matching svn 1.15.0).
	runCLI(t, "mkdir", "-mx", url+"/e")
	runCLI(t, "up", "w")
	runCLI(t, "ps", "svn:externals", "^/a vendor/ext", "w/e")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	lock("w", "e", "vendor", "ext")
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"--non-interactive", "up", "--set-depth", "exclude", "w/e"}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.Contains(filepath.ToSlash(stdout.String()), "D    w/e\n") ||
		!strings.Contains(stderr.String(), "warning: W205011: Error handling externals definition for '"+filepath.FromSlash("w/e/vendor/ext")+"':\n") ||
		!strings.Contains(stderr.String(), "warning: W155004:") {
		t.Errorf("exclude w/e: %d\n%s\n%s", code, stdout.String(), stderr.String())
	}
	runCLI(t, "cleanup", "w/e/vendor/ext")
	check("Updating 'w':\nRemoved external 'w/e/vendor/ext'\nUpdated to revision 11.\n", "up", "w")
	check("", "st", "w")
	if _, statErr := os.Lstat(filepath.Join("w", "e")); !os.IsNotExist(statErr) {
		t.Errorf("excluded parent dir w/e still exists: %v", statErr)
	}

	// Matching Apache svn 1.15.0 (libsvn_wc/wc_db.c:delete_node and
	// libsvn_client/externals.c):
	// - `svn rm --keep-local` immediately unregisters file externals (deleting
	//   their file_external=1 NODES and EXTERNALS rows while leaving the files
	//   on disk as unversioned '?'), while retaining directory-external
	//   registrations so `st` still reports them as 'X' until reconciled;
	// - a subsequent `svn up` reconciles remaining directory-external
	//   registrations against active normal/incomplete directories, removing
	//   clean directory externals (and pruning empty deleted parents) while
	//   preserving locally modified directory externals as unversioned
	//   ("Left local modifications") and leaving already-unregistered file
	//   externals and obstructing directories untouched on disk.
	runCLI(t, "mkdir", "-mx", url+"/k", url+"/km", url+"/kf", url+"/kfm", url+"/kfo")
	runCLI(t, "up", "w")
	if err = os.WriteFile(filepath.Join("w", "a", "base.txt"), []byte("orig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "w/a/base.txt")
	runCLI(t, "ps", "svn:externals", "^/a ext", "w/k")
	runCLI(t, "ps", "svn:externals", "^/a ext", "w/km")
	runCLI(t, "ps", "svn:externals", "^/a/base.txt fext.txt", "w/kf")
	runCLI(t, "ps", "svn:externals", "^/a/base.txt fext.txt", "w/kfm")
	runCLI(t, "ps", "svn:externals", "^/a/base.txt fext.txt", "w/kfo")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	if err = os.WriteFile(filepath.Join("w", "km", "ext", "dirty.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join("w", "kfm", "fext.txt"), []byte("orig\nedited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join("w", "kfo", "fext.txt")); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join("w", "kfo", "fext.txt"), 0o750); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "rm", "--keep-local", "w/k", "w/km", "w/kf", "w/kfm", "w/kfo")
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"--non-interactive", "up", "w"}, strings.NewReader(""), &stdout, &stderr); code != 0 ||
		!strings.Contains(filepath.ToSlash(stdout.String()), "Removed external 'w/k/ext'\n") ||
		!strings.Contains(filepath.ToSlash(stdout.String()), "Left local modifications as 'w/km/ext'\n") ||
		strings.Contains(filepath.ToSlash(stdout.String()), "fext.txt") {
		t.Errorf("up after delete --keep-local: %d\n%s\n%s", code, stdout.String(), stderr.String())
	}
	check("D       w/k\nD       w/kf\n?       w/kf/fext.txt\nD       w/kfm\n?       w/kfm/fext.txt\nD       w/kfo\n?       w/kfo/fext.txt\nD       w/km\n?       w/km/ext\n", "st", "w")
	if _, statErr := os.Lstat(filepath.Join("w", "k")); !os.IsNotExist(statErr) {
		t.Errorf("deleted parent dir w/k still exists after clean external removal: %v", statErr)
	}
	if got, readErr := os.ReadFile(filepath.Join("w", "km", "ext", "dirty.txt")); readErr != nil || string(got) != "keep\n" {
		t.Errorf("modified dir external file under w/km/ext = (%q, %v), want preserved", got, readErr)
	}
	if got, readErr := os.ReadFile(filepath.Join("w", "kf", "fext.txt")); readErr != nil || string(got) != "orig\n" {
		t.Errorf("clean file external w/kf/fext.txt kept by --keep-local = (%q, %v), want preserved", got, readErr)
	}
	if got, readErr := os.ReadFile(filepath.Join("w", "kfm", "fext.txt")); readErr != nil || string(got) != "orig\nedited\n" {
		t.Errorf("modified file external w/kfm/fext.txt = (%q, %v), want preserved", got, readErr)
	}
	if stat, statErr := os.Lstat(filepath.Join("w", "kfo", "fext.txt")); statErr != nil || !stat.IsDir() {
		t.Errorf("obstructing empty dir w/kfo/fext.txt = (%v, %v), want preserved directory", stat, statErr)
	}
}
