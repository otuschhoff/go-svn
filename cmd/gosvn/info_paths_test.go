package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func infoLines(output string, labels ...string) string {
	var lines []string
	for line := range strings.Lines(filepath.ToSlash(output)) {
		for _, label := range labels {
			if strings.HasPrefix(strings.TrimSpace(line), label) {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// The expected lines are those of svn 1.15.0.
func TestInfoPaths(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "--parents", "-mx", u+"/t/d/e")
	runCLI(t, "co", u, "w")
	if err = os.WriteFile("w/t/d/f", []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "w/t/d/f")
	runCLI(t, "ci", "-mx", "w")
	runCLI(t, "up", "w")
	runCLI(t, "co", u+"/t", "w2")
	runCLI(t, "mv", "w/t/d", "w/t/k")
	for _, tt := range []struct {
		args   []string
		labels []string
		want   string
	}{
		{[]string{"-R", u + "/t"}, []string{"Path", "Name"}, "Path: t\nPath: d\nPath: d/e\nPath: d/f\nName: f"},
		{[]string{"-rHEAD", "w/t/d/f"}, []string{"Path", "Name"}, "Path: f\nName: f"},
		{[]string{"--show-item", "kind", "-R", u + "/t/d"}, []string{"dir", "file"}, "dir        " + u + "/t/d\ndir        " + u + "/t/d/e\nfile       " + u + "/t/d/f"},
		{[]string{"w/t/d/f"}, []string{"Moved", "Text Last"}, "Moved To: w/t/k/f"},
		{[]string{"--xml", "w/t/d/f"}, []string{"<moved", "<text-u"}, "<moved-to>t/k/f</moved-to>"},
		{[]string{"--xml", "w/t/k"}, []string{"<moved"}, "<moved-from>t/d</moved-from>"},
	} {
		if got := infoLines(runCLI(t, append([]string{"info"}, tt.args...)...), tt.labels...); got != tt.want {
			t.Errorf("info %q:\n%s\nwant:\n%s", tt.args, got, tt.want)
		}
	}

	// The kind of an unversioned victim is unknown once it is gone.
	runCLI(t, "revert", "-R", "w")
	runCLI(t, "mkdir", "w/t/n")
	runCLI(t, "ci", "-mx", "w/t/n")
	if err = os.Mkdir("w2/n", 0o700); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "up", "--accept", "postpone", "w2")
	for _, want := range []string{"local dir unversioned, incoming dir add upon update", "local unversioned, incoming dir add upon update"} {
		if got := runCLI(t, "info", "w2/n"); !strings.Contains(got, "Tree conflict: "+want+"\n") {
			t.Errorf("%s\nwant: %s", got, want)
		}
		if err = os.RemoveAll("w2/n"); err != nil {
			t.Fatal(err)
		}
	}
}
