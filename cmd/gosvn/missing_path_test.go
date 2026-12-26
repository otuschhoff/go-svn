package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The messages are those of svn 1.15.0 with a file:// URL.
func TestMissingPathErrors(t *testing.T) {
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
		if err := os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", "wc/a")
	runCLI(t, "ci", "-mx", "wc")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"ls", u + "/none"}, "warning: W160013: Path '/none' not found\n"},
		{[]string{"ls", u + "/a/none"}, "warning: W160013: Path '/a/none' not found\n"},
		{[]string{"cat", u + "/none"}, "warning: W160013: '/none' path not found\n"},
		{[]string{"blame", u + "/none"}, "warning: W160013: '/none' path not found\n"},
		{[]string{"blame", u + "/d"}, "warning: W160017: '/d' is not a file\n"},
		{[]string{"blame", "wc/d"}, "warning: W160017: '/d' is not a file in revision "},
		{[]string{"diff", "-r1:2", u + "/none"}, "E160013: Diff target '" + u + "/none' was not found in the repository at revisions '1' and '2'\n"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%q: exit %d, %s\nwant: %s", tt.args, code, stderr.String(), tt.want)
		}
	}
}
