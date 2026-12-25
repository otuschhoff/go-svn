package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The branches merge each other, so log leaves out revisions of trunk that are merged again.
func TestLogMergedPaths(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", u+"/trunk", "-mlayout")
	runCLI(t, "cp", u+"/trunk", u+"/br", "-mbranch")
	runCLI(t, "co", u, "wc")
	step := func(args ...string) {
		t.Helper()
		runCLI(t, args...)
		runCLI(t, "ci", "wc", "-mx")
		runCLI(t, "up", "wc")
	}
	step("mkdir", "wc/br/a")
	step("merge", u+"/br", "wc/trunk")
	step("ps", "p", "1", "wc/trunk")
	step("ps", "p", "2", "wc/trunk")
	step("merge", u+"/trunk", "wc/br")
	step("merge", u+"/br", "wc/trunk")

	got := runCLI(t, "log", "-gv", u+"/trunk")
	for entry := range strings.SplitSeq(got, separatorLine+"\n") {
		seen := map[string]bool{}
		for _, m := range regexp.MustCompile(`(?m)^   [AMDR] (/\S+)`).FindAllStringSubmatch(entry, -1) {
			if seen[m[1]] {
				t.Errorf("%s is listed twice:\n%s", m[1], entry)
			}
			seen[m[1]] = true
		}
	}
	xml := runCLI(t, "log", "-g", "--xml", u+"/trunk")
	if first, nested := strings.Index(xml, "<msg>"), strings.Index(xml, "reverse-merge"); first < 0 || nested < first {
		t.Errorf("merged entry before the message:\n%s", xml)
	}
}
