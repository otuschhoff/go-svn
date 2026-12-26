package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/wc"
)

// svn 1.15.0 refuses the same commands with the same messages, except that a switch fails there halfway.
func TestWriteCommandsRespectLocks(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/t/d", url+"/t/e")
	runCLI(t, "cp", "-mx", url+"/t", url+"/b")
	runCLI(t, "co", url+"/t", "w")
	for name, content := range map[string]string{"w/d/a": "a\n", "w/f": "f\n", "p": "Index: d/a\n--- d/a\n+++ d/a\n@@ -1 +1,2 @@\n a\n+p\n"} {
		if err = os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", "w/d/a", "w/f")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	if err = os.Mkdir("w/uv", 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	abs := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	db, err := wc.Open(t.Context(), "w", wc.Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	name := programName()
	hint := "gosvn: E155004: Run '" + name + " cleanup' to remove locks (type '" + name + " help cleanup' for details)\n"
	for _, tt := range []struct {
		lock   string // locked by another client
		target string // that the command cannot lock, none if it does not need the locked part
		args   []string
	}{
		{"w", "w/d", []string{"ps", "p", "v", "w/d/a"}},
		{"w", "w", []string{"add", "w/uv"}},
		{"w", "w/d", []string{"mkdir", "w/d/m"}},
		{"w", "w", []string{"up", "w"}},
		{"w/e", "w", []string{"up", "w/d"}},
		{"w", "w/d", []string{"up", "w/d/a"}},
		{"w", "w", []string{"sw", url + "/b", "w"}},
		{"w", "w", []string{"co", url + "/t", "w"}},
		{"w", "w/d", []string{"revert", "w/d/a"}},
		{"w", "w", []string{"cp", "w/d/a", "w/c"}},
		{"w", "w", []string{"cp", url + "/b", "w/c"}},
		{"w", "w/d", []string{"mv", "w/d/a", "w/e/a"}},
		{"w/e", "w/e", []string{"mv", "w/d/a", "w/e/a"}},
		{"w", "w", []string{"rm", "w/f"}},
		{"w", "w", []string{"merge", url + "/b", "w"}},
		{"w", "w", []string{"patch", "--dry-run", "p", "w"}},
		{"w", "w", []string{"lock", "w/f"}},
		{"w", "w", []string{"unlock", "--force", "w/f"}},
		{"w", "", []string{"merge", "--dry-run", url + "/b", "w"}},
		{"w", "", []string{"changelist", "x", "w/f"}},
		{"w/e", "", []string{"ps", "p", "v", "w/d"}},
		{"w/e", "", []string{"revert", "w/d/a"}},
		{"w/e", "", []string{"mv", "w/d/a", "w/d/b"}},
	} {
		lock, lockErr := db.AcquireLock(t.Context(), tt.lock, -1)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		want := ""
		if tt.target != "" {
			want = hint + "gosvn: E155004: Working copy '" + abs(tt.target) + "' locked.\ngosvn: E155004: '" + abs(tt.lock) + "' is already locked.\n"
		}
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), tt.args, strings.NewReader(""), &stdout, &stderr)
		if stderr.String() != want || (code == 0) != (want == "") {
			t.Errorf("%q: exit %d\n%s\nwant:\n%s", tt.args, code, stderr.String(), want)
		}
		if releaseErr := lock.Release(t.Context()); releaseErr != nil {
			t.Errorf("%q: %v", tt.args, releaseErr)
		}
	}
	// None of the commands keeps its own lock, and a move into new parents does not meet it.
	runCLI(t, "mv", "--parents", "w/d/b", "w/n/m/b")
	lock, err := db.AcquireLock(t.Context(), "w", -1)
	if err != nil {
		t.Fatal(err)
	}
	if err = lock.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestLockedExternals(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	url := repo.URL()
	runCLI(t, "mkdir", "--parents", "-mx", url+"/t", url+"/x")
	runCLI(t, "co", url+"/t", "w")
	runCLI(t, "ps", "svn:externals", "^/x a\n^/x b", "w")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "pd", "svn:externals", "w")
	external, err := wc.Open(t.Context(), "w/a", wc.Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = external.Close() })
	if _, err = external.AcquireLock(t.Context(), "w/a", -1); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"up", "w"}, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Errorf("exit code %d", code)
	}
	if !strings.Contains(stdout.String(), "Updated to revision") && !strings.Contains(stdout.String(), "At revision") {
		t.Errorf("the update did not finish:\n%s", &stdout)
	}
	if got := stderr.String(); !strings.Contains(got, "warning: W155004: ") || !strings.HasSuffix(got, "E205011: Failure occurred processing one or more externals definitions\n") {
		t.Errorf("stderr:\n%s", got)
	}
	if _, err = os.Stat("w/a/.svn"); err != nil {
		t.Errorf("locked external: %v", err)
	}
	if _, err = os.Stat("w/b"); !os.IsNotExist(err) {
		t.Errorf("the external after the locked one is still there: %v", err)
	}
}
