package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestMergeAddsExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no executable bit")
	}
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", u+"/trunk", "-m1")
	runCLI(t, "cp", u+"/trunk", u+"/branch", "-m2")
	runCLI(t, "co", u, "wc")
	if err = os.WriteFile("wc/trunk/run", []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/trunk/run")
	runCLI(t, "ps", "svn:executable", "*", "wc/trunk/run")
	runCLI(t, "ci", "wc", "-m3")
	runCLI(t, "up", "wc")
	runCLI(t, "merge", u+"/trunk", "wc/branch")
	stat, err := os.Stat("wc/branch/run")
	if err != nil {
		t.Fatal(err)
	}
	if stat.Mode()&0o100 == 0 {
		t.Errorf("mode of the merged file: %v", stat.Mode())
	}
}
