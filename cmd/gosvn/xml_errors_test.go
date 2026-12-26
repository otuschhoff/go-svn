package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// Like svn, keep the output of the other targets and the frame of the document when a target fails.
func TestXMLOutputWithErrors(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/x y")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"wc/a", "wc/b"} {
		if err = os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", "wc/a", "wc/b")
	runCLI(t, "ps", "p", "v", "wc/b")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const header = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"ls", "--xml", u + "/none", u + "/x y@1"}, header + "<lists>\n<list\n   path=\"" + u + "/none\">\n</list>\n<list\n   path=\"" + u + "/x%20y\">\n</list>\n</lists>\n"},
		{[]string{"log", "--xml", u + "/none"}, header + "<log>\n"},
		{[]string{"pg", "--xml", "p", "wc/a", "wc/b"}, header + "<properties>\n<target\n   path=\"" + filepath.Join(cwd, "wc", "b") + "\">\n<property\n   name=\"p\">v</property>\n</target>\n</properties>\n"},
		{[]string{"pg", "p", "wc/a", "wc/b"}, filepath.Join("wc", "b") + " - v\n"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || stdout.String() != tt.want {
			t.Errorf("%q: exit %d, %s\n%s\nwant:\n%s", tt.args, code, stderr.String(), stdout.String(), tt.want)
		}
	}
	if got := runCLI(t, "log", "--search", "nothing", u); got != separatorLine+"\n" {
		t.Errorf("log without a match: %q", got)
	}
}
