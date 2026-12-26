//go:build integration

package dav

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
)

// TestOracleTLSParity verifies checkout, commit, status, and canonical dump
// parity over HTTPS (TLS) between Apache httpd + mod_dav_svn and gosvn-httpd.
func TestOracleTLSParity(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")

	apacheRoot := loadSingleBasicDump(t)
	goRoot := loadSingleBasicDump(t)

	apache := servers.StartHTTPD(t, apacheRoot, servers.HTTPDOptions{
		Auth:     servers.HTTPAuthBasic,
		Username: "alice",
		Password: "secret",
		TLS:      true,
	})
	t.Cleanup(apache.Close)

	goSrv := httptest.NewTLSServer(&Handler{
		ParentPath: goRoot,
		MountPath:  "/svn",
		Access: &AccessPolicy{
			Verify: func(u, p string) bool { return u == "alice" && p == "secret" },
		},
	})
	t.Cleanup(goSrv.Close)

	runTLS := func(baseURL string) string {
		wcDir := filepath.Join(t.TempDir(), "wc")
		run := func(args ...string) string {
			t.Helper()
			full := append([]string{
				"--non-interactive", "--no-auth-cache",
				"--trust-server-cert-failures=unknown-ca,cn-mismatch",
				"--username", "alice", "--password", "secret",
			}, args...)
			out, err := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput() //nolint:gosec // integration test invokes local svn
			if err != nil {
				t.Fatalf("svn %v: %v\n%s", full, err, out)
			}
			return string(out)
		}
		run("co", baseURL, wcDir)
		f := filepath.Join(wcDir, "trunk", "tls-check.txt")
		if err := os.WriteFile(f, []byte("over https\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run("add", f)
		run("ci", "-m", "tls commit", wcDir)
		stOut := run("status", "-u", "--xml", wcDir)
		stNorm, err := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcDir), "WC_ROOT")))
		if err != nil {
			t.Fatal(err)
		}
		return stNorm
	}

	apStatus := runTLS(strings.TrimSuffix(apache.URL, "/") + "/basic")
	goStatus := runTLS(goSrv.URL + "/svn/basic")
	if apStatus != goStatus {
		t.Errorf("HTTPS status XML mismatch:\n%s", testutil.DiffLines("apache https", apStatus, "gosvn-httpd https", goStatus))
	}
	assertEquivalentDumps(t, filepath.Join(apacheRoot, "basic"), filepath.Join(goRoot, "basic"))
}
