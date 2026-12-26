package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestCopyDestinationErrors(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/d")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"wc/a", "wc/b", "wc/d/a"} {
		if err = os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", "wc/a", "wc/b", "wc/d/a")
	runCLI(t, "ci", "-mx", "wc")
	if err = os.WriteFile("wc/u", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir("wc/v", 0o700); err != nil {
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
		{[]string{"cp", "wc/a", "wc/b"}, "E155010: Path '" + abs("wc/b") + "' is not a directory"},
		{[]string{"mv", "wc/a", "wc/b"}, "E155010: Path '" + abs("wc/b") + "' is not a directory"},
		{[]string{"cp", u + "/a", "wc/b"}, "E155010: Path '" + abs("wc/b") + "' is not a directory"},
		{[]string{"cp", "wc/a", "wc/u"}, "E155010: Path '" + abs("wc/u") + "' is not a directory"},
		{[]string{"cp", "wc/a", "wc/b", "wc/none"}, "E155010: Path '" + abs("wc/none") + "' is not a directory"},
		{[]string{"cp", "wc/a", "wc/b/new"}, "E155010: Path '" + abs("wc/b") + "' is not a directory"},
		{[]string{"cp", "wc/a", "wc/none/new"}, "E155010: Path '" + abs("wc/none") + "' is not a directory"},
		{[]string{"cp", "wc/a", "wc/v/new"}, "E155010: Directory '" + abs("wc/v") + "' is not under version control"},
		{[]string{"cp", "wc/a", "wc/d"}, "E150002: Path '" + abs("wc/d/a") + "' already exists"},
		{[]string{"mv", "wc/a", "wc/d"}, "E150002: Path '" + abs("wc/d/a") + "' already exists"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%q: exit %d, %s\nwant: %s", tt.args, code, stderr.String(), tt.want)
		}
	}
}
