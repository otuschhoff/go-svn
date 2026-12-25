package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestMergeRecordsAddedDirectory(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", "--parents", u+"/trunk/d", "-m1")
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m2")
	runCLI(t, "co", u, "wc")
	runCLI(t, "ps", "svn:mergeinfo", "/x:1", "wc/trunk/d")
	runCLI(t, "ci", "wc", "-m3")
	runCLI(t, "up", "wc")
	runCLI(t, "cp", "wc/trunk/d", "wc/trunk/e")
	runCLI(t, "ci", "wc", "-m4")
	runCLI(t, "up", "wc")
	want := "--- Recording mergeinfo for merge of r2 through r4 into 'wc/branch/e':\n U   wc/branch/e\n"
	if got := filepath.ToSlash(runCLI(t, "merge", u+"/trunk", "wc/branch")); !strings.HasSuffix(got, want) {
		t.Errorf("merge:\n%s\nwant at the end:\n%s", got, want)
	}
}
