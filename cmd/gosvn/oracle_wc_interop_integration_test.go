//go:build integration

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/repos"
)

// TestOracleWCNGInteropHandOff verifies bidirectional WC-NG (wc.db)
// interoperability between gosvn and Apache's native svn CLI:
//  1. Checkout, add, propset with gosvn -> verify `svn status --xml` and
//     commit with Apache `svn`.
//  2. Edit and propset with Apache `svn` -> verify `gosvn status` and commit
//     with `gosvn`, then verify Apache `svnadmin verify` passes.
func TestOracleWCNGInteropHandOff(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnadminBin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")

	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := repo.Close(); closeErr != nil {
			t.Errorf("close repo: %v", closeErr)
		}
	})
	repoURL := repo.URL()

	runApache := func(args ...string) string {
		t.Helper()
		full := append([]string{"--non-interactive", "--no-auth-cache"}, args...)
		out, runErr := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput() //nolint:gosec // integration test invokes local svn
		if runErr != nil {
			t.Fatalf("svn %v: %v\n%s", full, runErr, out)
		}
		return string(out)
	}

	wcDir := filepath.Join(t.TempDir(), "wc")

	// Phase 1: gosvn checks out, adds file + property -> Apache svn inspects & commits.
	runCLI(t, "co", repoURL, wcDir)
	f1 := filepath.Join(wcDir, "from-gosvn.txt")
	if err = os.WriteFile(f1, []byte("created by gosvn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", f1)
	runCLI(t, "ps", "custom:origin", "gosvn", f1)

	stOut := runApache("status", "--xml", wcDir)
	stNorm, err := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcDir), "WC_ROOT")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stNorm, "WC_ROOT/from-gosvn.txt|wc=added/") {
		t.Fatalf("Apache svn did not see gosvn-staged add:\n%s", stNorm)
	}
	if propVal := strings.TrimSpace(runApache("propget", "custom:origin", f1)); propVal != "gosvn" {
		t.Fatalf("Apache svn propget custom:origin = %q, want %q", propVal, "gosvn")
	}
	runApache("ci", "-m", "commit gosvn wc with apache svn", wcDir)

	// Phase 2: Apache svn adds a second file -> gosvn inspects & commits.
	f2 := filepath.Join(wcDir, "from-apache.txt")
	if err = os.WriteFile(f2, []byte("created by apache svn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runApache("add", f2)
	runApache("ps", "svn:mime-type", "text/plain", f2)

	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"status", wcDir}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "from-apache.txt") {
		t.Fatalf("gosvn status after apache add: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	runCLI(t, "ci", "-m", "commit apache wc with gosvn", wcDir)
	if got := runApache("cat", repoURL+"/from-apache.txt"); got != "created by apache svn\n" {
		t.Fatalf("committed from-apache.txt contents = %q", got)
	}
	if got := strings.TrimSpace(runApache("propget", "svn:mime-type", repoURL+"/from-apache.txt")); got != "text/plain" {
		t.Fatalf("committed svn:mime-type = %q, want text/plain", got)
	}

	// Phase 3: Apache svnadmin verify must accept the resulting FSFS repository.
	if out, verifyErr := exec.CommandContext(t.Context(), svnadminBin, "verify", "-q", repoDir).CombinedOutput(); verifyErr != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin verify failed: %v\n%s", verifyErr, out)
	}
}
