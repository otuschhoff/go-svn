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
func TestExportMessages(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/d", u+"/x")
	runCLI(t, "co", u, "wc")
	if err = os.WriteFile("wc/a", []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/a")
	runCLI(t, "ps", "svn:externals", "^/x ext\n^/none bad\n^/a@99 worse\n^/a file", "wc/d")
	runCLI(t, "ci", "-mx", "wc")
	if err = os.WriteFile("f", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir("e", 0o700); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs("e")
	if err != nil {
		t.Fatal(err)
	}
	const file = "exists, and will not be overwritten unless forced"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{u, "e"}, "E155000: Destination directory exists; please remove the directory or use --force to overwrite\ngosvn: E155000: 'e' already exists\n"},
		{[]string{u, "f"}, "E155007: 'f' exists and is not a directory\n"},
		{[]string{u + "/a", "f"}, "E200009: Destination file 'f' " + file},
		{[]string{u + "/none", "n"}, "E170000: URL '" + u + "/none' doesn't exist\n"},
		{[]string{"wc", "e"}, "E000017: Destination directory " + file + "\ngosvn: E000017: Can't create directory '" + abs + "': File exists\n"},
		{[]string{"wc/a", "f"}, "E200009: Destination file '" + filepath.Join(filepath.Dir(abs), "f") + "' " + file},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"export"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), tt.want) || stdout.Len() != 0 {
			t.Errorf("%q: exit %d, %s%s\nwant: %s", tt.args, code, stdout.String(), stderr.String(), tt.want)
		}
	}

	// A failed external does not stop the others.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"export", u + "/d", "out"}, strings.NewReader(""), &stdout, &stderr)
	want := "A    out\n" +
		"\nFetching external item into 'out/ext':\nA    out/ext\nExported external at revision 2.\n\n" +
		"\nFetching external item into 'out/bad':\n\n" +
		"\nFetching external item into 'out/worse':\n\n" +
		"\nFetching external item into 'out/file':\nA    out/file\nExternal export complete.\n\n" +
		"Exported revision 2.\n"
	if got := filepath.ToSlash(stdout.String()); code != 1 || got != want {
		t.Errorf("exit %d\n%s\nwant:\n%s", code, got, want)
	}
	if got := stderr.String(); !strings.Contains(got, "warning: W170000: URL '"+u+"/none' doesn't exist\n") || !strings.Contains(got, "E205011: Failure occurred processing one or more externals definitions\n") {
		t.Error(got)
	}
	// The depth does not leave out the externals of a working copy.
	runCLI(t, "ps", "svn:externals", "^/x sub/ext\n^/a file", "wc/d")
	runCLI(t, "ci", "-mx", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "export", "--depth", "empty", "wc/d", "shallow")
	for _, name := range []string{"shallow/sub/ext", "shallow/file"} {
		if _, err = os.Stat(name); err != nil {
			t.Error(err)
		}
	}
	if got := runCLI(t, "export", "wc/a", "copy"); got != "Export complete.\n" && !strings.HasSuffix(got, "Export complete.\n") {
		t.Error(got)
	}
}
