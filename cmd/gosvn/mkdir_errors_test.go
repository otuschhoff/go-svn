package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestMkdirAndFileErrors(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/d")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"wc/a"} {
		if err = os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile("mixed", []byte("a\r\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	abs := func(name string) string { return filepath.Join(cwd, filepath.FromSlash(name)) }
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"mkdir", "wc/d"}, "Try 'svn add' or 'svn add --non-recursive' instead?\n"},
		{[]string{"mkdir", "wc/d"}, "Can't create directory '" + abs("wc/d") + "': "},
		{[]string{"mkdir", "wc/none/new"}, "Try 'svn mkdir --parents' instead?\n"},
		{[]string{"mkdir", "wc/none/new"}, "Can't create directory '" + abs("wc/none/new") + "': "},
		{[]string{"mkdir", "-mx", u + "/none/new"}, "Try 'svn mkdir --parents' instead?\n"},
		{[]string{"mkdir", "-F", "none", u + "/new"}, "Can't open file 'none': "},
		{[]string{"mkdir", "-F", "mixed", u + "/new"}, "E135000: Inconsistent line ending style"},
		{[]string{"rm", "-mx", u + "/d", u + "/none"}, "E160013: URL '" + u + "/none' does not exist"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%q: exit %d, %s\nwant: %s", tt.args, code, stderr.String(), tt.want)
		}
	}
	if got := runCLI(t, "ls", u); got != "d/\n" {
		t.Errorf("a failed command changed the repository:\n%s", got)
	}
}
