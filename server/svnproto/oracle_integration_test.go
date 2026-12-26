//go:build integration

package svnproto

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/server"
)

func loadBasicSvnserveRepo(t *testing.T, svnadmin, svnserveConf string, extraConf map[string]string) (string, string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "basic")
	if out, err := exec.CommandContext(t.Context(), svnadmin, "create", repo).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create: %v\n%s", err, out)
	}
	data, err := os.ReadFile("../../testdata/repos/basic.dump")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), svnadmin, "load", "-q", repo) //nolint:gosec // integration test invokes local svnadmin
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("svnadmin load: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "conf", "svnserve.conf"), []byte(svnserveConf), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range extraConf {
		if err := os.WriteFile(filepath.Join(repo, "conf", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root, repo
}

// TestOracleSvnserveParity runs identical SVN write/lock/status/log workflows
// against Apache svnserve and gosvnserve (server/svnproto), asserting
// canonicalized svn status -u --xml and canonicalized svnadmin dump parity.
func TestOracleSvnserveParity(t *testing.T) {
	svnExe := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")

	const conf = "[general]\nanon-access = write\n"
	apRoot, apRepo := loadBasicSvnserveRepo(t, svnadmin, conf, nil)
	goRoot, goRepo := loadBasicSvnserveRepo(t, svnadmin, conf, nil)

	apSrv := servers.StartSvnserve(t, apRoot, servers.SvnserveOptions{AnonymousAccess: servers.AccessWrite})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	goSrv := &Server{Locator: server.Locator{Root: goRoot}}
	go func() { _ = goSrv.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })

	runWorkflow := func(url string) string {
		wcDir := filepath.Join(t.TempDir(), "wc")
		run := func(args ...string) string {
			t.Helper()
			full := append([]string{"--non-interactive", "--no-auth-cache"}, args...)
			out, runErr := exec.CommandContext(t.Context(), svnExe, full...).CombinedOutput() //nolint:gosec // integration test invokes local svn
			if runErr != nil {
				t.Fatalf("svn %v: %v\n%s", full, runErr, out)
			}
			return string(out)
		}
		run("co", url, wcDir)
		p := filepath.Join(wcDir, "trunk", "svnproto-oracle.txt")
		if err := os.WriteFile(p, []byte("svn:// parity\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run("add", p)
		run("ps", "oracle:key", "val", p)
		run("ci", "-m", "svnserve oracle commit", wcDir)
		stOut := run("status", "-u", "--xml", wcDir)
		stNorm, stErr := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcDir), "WC_ROOT")))
		if stErr != nil {
			t.Fatal(stErr)
		}
		return stNorm
	}

	apStatus := runWorkflow(strings.TrimSuffix(apSrv.URL, "/") + "/basic")
	goStatus := runWorkflow("svn://" + ln.Addr().String() + "/basic")
	if apStatus != goStatus {
		t.Errorf("svn:// status XML mismatch:\n%s", testutil.DiffLines("apache svnserve", apStatus, "gosvnserve", goStatus))
	}

	testutil.AssertEquivalentRepoDumps(t, "apache svnserve", apRepo, "gosvnserve", goRepo)
}

// TestOracleSvnserveLockAndAuthzParity verifies authenticated lock/unlock
// lifecycle and partial-access authz parity between Apache svnserve and
// gosvnserve (server/svnproto).
func TestOracleSvnserveLockAndAuthzParity(t *testing.T) {
	svnExe := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")

	const conf = "[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\nauthz-db = authz\n"
	extraConf := map[string]string{ //nolint:gosec // integration test fixture credentials
		"passwd": "[users]\nalice = secret\n",
		"authz":  "[/]\nalice = rw\n[/trunk/run.sh]\nalice =\n",
	}
	apRoot, apRepo := loadBasicSvnserveRepo(t, svnadmin, conf, extraConf)
	goRoot, goRepo := loadBasicSvnserveRepo(t, svnadmin, conf, extraConf)

	apSrv := servers.StartSvnserve(t, apRoot, servers.SvnserveOptions{
		Username:            "alice",
		Password:            "secret",
		AnonymousAccess:     servers.AccessNone,
		AuthenticatedAccess: servers.AccessWrite,
	})
	t.Cleanup(apSrv.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	goSrv := &Server{Locator: server.Locator{Root: goRoot}}
	go func() { _ = goSrv.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })

	runLocks := func(url string) string {
		wcDir := filepath.Join(t.TempDir(), "wc")
		run := func(args ...string) string {
			t.Helper()
			full := append([]string{"--non-interactive", "--no-auth-cache", "--username", "alice", "--password", "secret"}, args...)
			out, runErr := exec.CommandContext(t.Context(), svnExe, full...).CombinedOutput() //nolint:gosec // integration test invokes local svn
			if runErr != nil {
				t.Fatalf("svn %v: %v\n%s", full, runErr, out)
			}
			return string(out)
		}
		run("co", url, wcDir)
		if _, statErr := os.Stat(filepath.Join(wcDir, "trunk", "run.sh")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected restricted /trunk/run.sh to be absent, got err=%v", statErr)
		}
		readme := filepath.Join(wcDir, "trunk", "README.txt")
		run("lock", "-m", "svnserve lock", readme)
		if err := os.WriteFile(readme, []byte("locked edit over svn://\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run("ci", "--no-unlock", "-m", "commit keeping lock", wcDir)
		run("unlock", readme)
		stOut := run("status", "-u", "--xml", wcDir)
		stNorm, stErr := testutil.CanonicalizeStatusXML([]byte(strings.ReplaceAll(filepath.ToSlash(stOut), filepath.ToSlash(wcDir), "WC_ROOT")))
		if stErr != nil {
			t.Fatal(stErr)
		}
		return stNorm
	}

	apStatus := runLocks(strings.TrimSuffix(apSrv.URL, "/") + "/basic")
	goStatus := runLocks("svn://" + ln.Addr().String() + "/basic")
	if apStatus != goStatus {
		t.Errorf("svn:// lock+authz status XML mismatch:\n%s", testutil.DiffLines("apache svnserve", apStatus, "gosvnserve", goStatus))
	}
	testutil.AssertEquivalentRepoDumps(t, "apache svnserve", apRepo, "gosvnserve", goRepo)
}
