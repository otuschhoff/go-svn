package main

import (
	"os"
	"strings"
	"testing"
)

func TestDeleteDeleted(t *testing.T) {
	setup := func(t *testing.T) mergeFixture {
		return newMergeFixture(t, map[string]string{"d/f": "1\n", "d/g": "1\n"})
	}
	conflict := func(t *testing.T, f mergeFixture) {
		runCLI(t, "co", f.u, "other")
		f.write("other/trunk/d/f", "1\n2\n")
		runCLI(t, "ci", "-mx", "other")
		runCLI(t, "up", "--accept=postpone", "wc")
	}
	t.Run("deleted directory keeps its conflict", func(t *testing.T) {
		f := setup(t)
		runCLI(t, "rm", "wc/trunk/d")
		conflict(t, f)
		if got := runCLI(t, "rm", "--force", "wc/trunk/d"); got != "" {
			t.Error(got)
		}
		if got := runCLI(t, "st", "wc"); !strings.Contains(got, "D     C") {
			t.Error(got)
		}
	})
	t.Run("file in its place is removed", func(t *testing.T) {
		f := setup(t)
		runCLI(t, "rm", "wc/trunk/d")
		f.write("wc/trunk/d", "new\n")
		runCLI(t, "rm", "--keep-local", "wc/trunk/d")
		f.text("wc/trunk/d", "new\n")
		runCLI(t, "rm", "--force", "wc/trunk/d")
		if _, err := os.Lstat("wc/trunk/d"); !os.IsNotExist(err) {
			t.Error(err)
		}
	})
	t.Run("deleted child is not reported again", func(t *testing.T) {
		setup(t)
		runCLI(t, "rm", "wc/trunk/d/f")
		if got := runCLI(t, "rm", "wc/trunk/d"); strings.Count(got, "\n") != 2 || strings.Contains(got, "f\n") {
			t.Error(got)
		}
	})
	t.Run("tree conflict below does not stop it", func(t *testing.T) {
		f := setup(t)
		runCLI(t, "rm", "wc/trunk/d/f")
		conflict(t, f)
		runCLI(t, "rm", "wc/trunk/d")
		if got := runCLI(t, "st", "wc"); strings.Contains(got, "C") {
			t.Error(got)
		}
	})
}
