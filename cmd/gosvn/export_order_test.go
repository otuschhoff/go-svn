package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// Files are written in parallel, but reported in the order of the edit.
func TestExportReportsNodesInOrder(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "co", u, "wc")
	var want strings.Builder
	want.WriteString("A    out\n")
	for i := range 40 {
		dir := fmt.Sprintf("d%02d", i)
		if err := os.Mkdir(filepath.Join("wc", dir), 0o700); err != nil {
			t.Fatal(err)
		}
		// The first files are the slowest to write.
		if err := os.WriteFile(filepath.Join("wc", dir, "f"), make([]byte, (40-i)<<12), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&want, "A    out/%s\nA    out/%s/f\n", dir, dir)
	}
	want.WriteString("Exported revision 1.\n")
	runCLI(t, "add", "--force", "wc")
	runCLI(t, "ci", "-mx", "wc")
	if got := filepath.ToSlash(runCLI(t, "export", u, "out")); got != want.String() {
		t.Errorf("export:\n%s\nwant:\n%s", got, want.String())
	}
}
