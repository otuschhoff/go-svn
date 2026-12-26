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

// The messages are those of svn 1.15.0.
func TestCleanupLocks(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", repo.URL()+"/d", repo.URL()+"/e")
	runCLI(t, "co", repo.URL(), "w")
	if err = os.Mkdir("u", 0o700); err != nil {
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
	others := "gosvn: E155004: Working copy locked; if no other Subversion client is currently using the working copy, try running '" + name + " cleanup' without the --remove-unversioned and --remove-ignored options first.\n"
	locked := func(target, owner string) string {
		return hint + others + "gosvn: E155004: Working copy '" + abs(target) + "' locked.\ngosvn: E155004: '" + abs(owner) + "' is already locked.\n"
	}
	notDirectory := "gosvn: E205000: Try '" + name + " help cleanup' for more information\ngosvn: E205000: Cannot remove unversioned or ignored items from something that is not a working copy\ngosvn: E155007: '" + abs("u") + "' is not a working copy directory\n"
	for _, tt := range []struct {
		lock   string // locked by another client
		levels int
		args   []string
		want   string
		kept   bool // the lock is still there afterwards
	}{
		{"w", -1, []string{"--vacuum-pristines", "w"}, locked("w", "w"), true},
		{"w", -1, []string{"--remove-ignored", "w/d"}, locked("w", "w"), true},
		{"w/e", -1, []string{"--vacuum-pristines", "w"}, locked("w", "w/e"), true},
		{"w/e", -1, []string{"--remove-unversioned", "w/d"}, "", true},
		{"w/e", -1, []string{"w/d"}, "", true},
		{"w", 0, []string{"w/d"}, "", true},
		{"w", -1, []string{"w/d"}, "", false},
		{"w/e", -1, []string{"w"}, "", false},
		{"w", 0, []string{"u"}, "gosvn: E155007: '" + abs("u") + "' is not a working copy directory\n", true},
		{"w", 0, []string{"none"}, "gosvn: E000002: '" + abs("none") + "' does not exist\n", true},
		{"w", 0, []string{"--remove-unversioned", "u"}, notDirectory, true},
	} {
		lock, lockErr := db.AcquireLock(t.Context(), tt.lock, tt.levels)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"cleanup"}, tt.args...), strings.NewReader(""), &stdout, &stderr)
		if stderr.String() != tt.want || (code == 0) != (tt.want == "") {
			t.Errorf("%q: exit %d\n%s\nwant:\n%s", tt.args, code, stderr.String(), tt.want)
		}
		if releaseErr := lock.Release(t.Context()); (releaseErr == nil) != tt.kept {
			t.Errorf("%q: release: %v, want kept %v", tt.args, releaseErr, tt.kept)
		}
	}
}
