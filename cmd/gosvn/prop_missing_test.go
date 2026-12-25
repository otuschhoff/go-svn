package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestPropertiesOfUnversionedPaths(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "ps", "p", "v", "wc")
	none := filepath.Join("wc", "none")
	const failed = "E200009: Could not display properties of all targets because some targets are not versioned\n"
	for _, tt := range []struct {
		args           []string
		stdout, stderr string // stderr is a part of it
	}{
		{[]string{"pl", none, "wc"}, "Properties on 'wc':\n  p\n", failed},
		{[]string{"pl", none}, "", failed},
		{[]string{"ps", "p", "v", none}, "'" + none + "' is not under version control\n", "E155010"},
		{[]string{"pd", "p", none}, "'" + none + "' is not under version control\n", "E155010"},
		{[]string{"ps", "p", "v", repo.URL()}, "", "E200009: Targets must be working copy paths\n"},
		{[]string{"ps", "p", "v", repo.URL(), "wc"}, "", "E200009: Cannot mix repository and working copy targets\n"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), tt.args, strings.NewReader(""), &stdout, &stderr)
		if code != 1 || stdout.String() != tt.stdout || !strings.Contains(stderr.String(), tt.stderr) {
			t.Errorf("%v: exit %d\nstdout: %s\nstderr: %s", tt.args, code, &stdout, &stderr)
		}
		if warned := strings.Contains(stderr.String(), "warning: W200005: "); warned != (tt.args[0] == "pl") {
			t.Errorf("%v: warning is %v\n%s", tt.args, warned, &stderr)
		}
	}
}
