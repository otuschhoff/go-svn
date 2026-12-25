package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestURLCommitProgress(t *testing.T) {
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	u := repo.URL()
	dir := filepath.Join("i", "d")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{filepath.Join(dir, "f"): "f\n", filepath.Join("i", "g.bin"): "\x00\x01\x02\xff"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const committing = "Committing transaction...\n"
	added := "Adding         " + dir + "\nAdding         " + filepath.Join(dir, "f") + "\nAdding  (bin)  " + filepath.Join("i", "g.bin") + "\n" + committing
	if got, want := runCLI(t, "import", "-mx", "i", u+"/n/e"), added+"Committed revision 1.\n"; got != want {
		t.Errorf("import:\n%s\nwant:\n%s", got, want)
	}
	runCLI(t, "co", u, "wc")
	if got := runCLI(t, "cp", "-mx", filepath.Join("wc", "n"), u+"/c"); !strings.HasPrefix(got, "Adding copy of        ") || !strings.HasSuffix(got, committing+"Committed revision 2.\n") {
		t.Errorf("copy: %q", got)
	}

	if runtime.GOOS == "windows" {
		return
	}
	for name, body := range map[string]string{"pre-commit": "[ ! -e \"$1/reject\" ]", "post-commit": "echo no mail >&2; exit 1"} {
		if err := os.WriteFile(filepath.Join(repoDir, "hooks", name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const warning = "\nWarning: post-commit hook failed (exit code 1) with output:\nno mail"
	if got := runCLI(t, "mkdir", "-mx", u+"/new"); !strings.HasPrefix(got, committing+"Committed revision 3.\n"+warning) {
		t.Errorf("mkdir with a failed post-commit hook: %q", got)
	}
	editor := filepath.Join(t.TempDir(), "editor")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\necho v >\"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := runCLI(t, "pe", "-mx", "p", "--editor-cmd", editor, u+"/new"), "Set new value for property 'p' on '"+u+"/new'\nCommitted revision 4.\n"+warning; !strings.HasPrefix(got, want) {
		t.Errorf("propedit of a URL: %q", got)
	}
	if got := runCLI(t, "pe", "p", "--editor-cmd", editor, "wc"); got != "Set new value for property 'p' on 'wc'\n" {
		t.Errorf("propedit: %q", got)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "reject"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"import", "-mx", "i", u + "/r"}, nil, &out, &errOut); code == 0 || out.String() != added {
		t.Errorf("rejected import: code %d\n%s", code, out.String())
	}
}
