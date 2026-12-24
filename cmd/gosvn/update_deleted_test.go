package main

import (
	"os"
	"strings"
	"testing"
)

func TestUpdateInsideDeletedDirectory(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"d/s/f": "1\n"})
	f.write("wc/trunk/d/s/f", "1\n2\n")
	runCLI(t, "ci", "wc", "-mown") // The directories stay at the older revision.
	runCLI(t, "rm", "wc/trunk/d")
	f.check("Updating 'wc':\nAt revision 4.\n", "up", "wc")
	if got := runCLI(t, "st", "wc"); strings.Contains(got, "conflict") {
		t.Fatalf("an update without incoming changes raised a conflict:\n%s", got)
	}

	runCLI(t, "co", f.u, "other")
	f.write("other/trunk/d/s/f", "1\n2\n3\n")
	runCLI(t, "ci", "other", "-mincoming")
	if got := runCLI(t, "up", "--accept", "postpone", "wc"); !strings.Contains(got, "Tree conflicts: 1") {
		t.Fatalf("an incoming change below a deleted directory raised no conflict:\n%s", got)
	}

	runCLI(t, "revert", "-R", "wc")
	f.write("wc/trunk/d/s/f", "own\n")
	runCLI(t, "ci", "wc", "-mown")
	if err := os.RemoveAll("wc/trunk/d"); err != nil {
		t.Fatal(err)
	}
	f.write("wc/trunk/d", "a file in place of the directory\n")
	f.check("Updating 'wc':\nAt revision 6.\n", "up", "wc")
}
