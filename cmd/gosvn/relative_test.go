package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// Every command expands ^/ targets, but not property names and values.
func TestRelativeTargets(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", repo.URL()+"/dir", "-mseed")
	runCLI(t, "co", repo.URL(), "wc")
	t.Chdir("wc")
	runCLI(t, "mkdir", "^/new", "-mmkdir")
	runCLI(t, "ps", "p", "^/value", "dir")
	runCLI(t, "ci", "-mprop")
	runCLI(t, "co", "^/dir", filepath.Join("..", "absent"))
	runCLI(t, "export", "^/dir", filepath.Join("..", "exported"))
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"^/value", []string{"pg", "p", "^/dir"}},
		{"  p\n", []string{"pl", "^/dir"}},
		{"r2 |", []string{"log", "^/new"}},
		{"youngest common ancestor", []string{"mergeinfo", "^/dir", "dir"}},
		{"+^/value", []string{"diff", "--old", "^/dir@1", "--new", "^/dir"}},
	} {
		if got := runCLI(t, tc.args...); !strings.Contains(got, tc.want) {
			t.Errorf("%q: %s", tc.args, got)
		}
	}
	runCLI(t, "rm", "^/new", "-mrm")
	if got := runCLI(t, "ls", "^/"); got != "dir/\n" {
		t.Error(got)
	}
}

func TestTargetOperands(t *testing.T) {
	t.Parallel()
	for _, tc := range [][2]string{
		{"log ^/a", "^/a"},
		{"log --quiet -- ^/a b", "^/a b"},
		{"ps ^/n ^/v a", "a"},
		{"ps --file=x -- ^/n a", "a"},
		{"pg ^/n a", "a"},
		{"pl ^/a", "^/a"},
		{"cl ^/n a", "a"},
		{"help ^/a", ""},
		{"ps ^/n", ""},
		{"ls", ""},
	} {
		if got := targetOperands(strings.Fields(tc[0])); !slices.Equal(got, strings.Fields(tc[1])) {
			t.Errorf("%s: %q", tc[0], got)
		}
	}
}
