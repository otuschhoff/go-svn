package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestErrorsNameTheAbsolutePath(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	missing, err := filepath.Abs("wc/none")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"merge", repo.URL(), "wc/none"},
		{"blame", "wc/none"},
		{"pg", "p", "wc/none"},
		{"cleanup", "wc/none"},
	} {
		var out bytes.Buffer
		if run(t.Context(), args, strings.NewReader(""), &out, &out) == 0 || !strings.Contains(out.String(), "'"+missing+"'") {
			t.Errorf("%s: %s", args[0], out.String())
		}
	}
}
