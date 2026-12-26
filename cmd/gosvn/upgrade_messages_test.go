package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The messages are those of svn 1.15.0.
func TestUpgradeMessages(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "w")
	if err = os.Mkdir("u", 0o700); err != nil {
		t.Fatal(err)
	}
	u, err := filepath.Abs("u")
	if err != nil {
		t.Fatal(err)
	}
	const hint = "svn: The target working copy 'w' is at version 1.8; the highest version supported by this client can be specified with '--compatible-version=1.15'.\n"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"w"}, hint},
		{[]string{"-q", "w"}, ""},
		{[]string{"--compatible-version=1.8", "w"}, ""},
		{[]string{"--compatible-version=1.15", "w"}, "Upgraded 'w'\n"},
		{[]string{"w"}, ""}, // the newest format
	} {
		if got := runCLI(t, append([]string{"upgrade"}, tt.args...)...); got != tt.want {
			t.Errorf("%q: %q, want %q", tt.args, got, tt.want)
		}
	}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"upgrade", "u"}, strings.NewReader(""), &stdout, &stderr)
	want := "gosvn: E155019: Can't upgrade '" + u + "' as it is not a working copy root\n" +
		"gosvn: E000002: Working copy database '" + filepath.Join(u, ".svn", "wc.db") + "' not found\n" +
		"gosvn: E200042: Additional errors:\n"
	entries := "Can't open file '" + filepath.Join(u, ".svn", "entries") + "': "
	if rest, ok := strings.CutPrefix(stderr.String(), want); code != 1 || !ok || !strings.Contains(rest, entries) {
		t.Errorf("exit %d\n%s\nwant:\n%s... %s", code, stderr.String(), want, entries)
	}
}
