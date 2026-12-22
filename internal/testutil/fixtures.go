package testutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// SVNCommand runs only reference Subversion tools selected by the tests.
func SVNCommand(ctx context.Context, tool string, args ...string) *exec.Cmd {
	switch strings.TrimSuffix(filepath.Base(tool), ".exe") {
	case "svn", "svnadmin", "svnlook", "svnmucc", "svnfsfs":
		return exec.CommandContext(ctx, tool, args...) //nolint:gosec // Test-selected SVN binary, arguments passed without a shell.
	default:
		panic("unexpected Subversion test tool: " + tool)
	}
}

// ReadFile reads a required fixture or fails at the caller's location.
func ReadFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // Paths are selected by tests inside their fixtures and temporary trees.
	if err != nil {
		t.Fatal(err)
	}
	return data
}
