//go:build integration

package servers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

// RunReplayDAV runs the transcript and dump oracles against the same DAV modes.
func RunReplayDAV(t *testing.T, run func(t *testing.T, root string, server *HTTPD, rules string)) {
	for _, tc := range []struct {
		name    string
		v1, tls bool
	}{
		{name: "HTTPv2"}, {name: "HTTPv1", v1: true}, {name: "HTTPS-authz", tls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReplayDAVCase(t, tc.v1, tc.tls, run)
		})
	}
}

func runReplayDAVCase(t *testing.T, v1, tls bool, run func(t *testing.T, root string, server *HTTPD, rules string)) {
	t.Helper()
	root := t.TempDir()
	opts := HTTPDOptions{DisableV2: v1, TLS: tls}
	var rules string
	if tls {
		rules = "[/]\nfixture = r\n[/tags]\nfixture =\n[/branches/feature/moved.txt]\nfixture =\n"
		opts.AuthzFile = filepath.Join(t.TempDir(), "authz")
		if err := os.WriteFile(opts.AuthzFile, []byte(rules), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if s := tryNativeHTTPD(t, root, opts); s != nil {
		defer s.Close()
		run(t, root, s, rules)
		return
	}
	if err := os.Chmod(root, 0o755); err != nil { //nolint:gosec // G302: Docker httpd container runs as another UID and needs read/traverse access to temp dir
		t.Fatal(err)
	}
	s := StartDockerServers(t, root, DockerOptions{DisableV2: opts.DisableV2, TLS: opts.TLS, AuthzFile: opts.AuthzFile})
	run(t, root, &HTTPD{URL: s.HTTPURL, Username: s.Username, Password: s.Password}, rules)
}

func tryNativeHTTPD(t *testing.T, root string, opts HTTPDOptions) *HTTPD {
	t.Helper()
	if dockerRequested() {
		return nil
	}
	path, reason := testutil.FindTool("httpd", "GOSVN_HTTPD")
	opts.Path = path
	if path != "" {
		_, reason = discoverHTTPDModules(opts)
	}
	if reason != "" {
		t.Logf("native httpd unavailable (%s); trying Docker", reason)
		return nil
	}
	return StartHTTPD(t, root, opts)
}
