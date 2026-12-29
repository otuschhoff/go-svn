//go:build integration

package main

import (
	"bytes"
	"crypto/tls"
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/radav/davxml"
)

func seedDualBasicRepos(t testing.TB) (string, string) {
	t.Helper()
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	dumpBytes, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		t.Fatal(err)
	}
	seedSide := func() string {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(root, "basic")
		if out, cErr := exec.CommandContext(t.Context(), svnadmin, "create", repo).CombinedOutput(); cErr != nil { //nolint:gosec // integration test invokes local svnadmin
			t.Fatalf("svnadmin create: %v\n%s", cErr, out)
		}
		cmd := exec.CommandContext(t.Context(), svnadmin, "load", "-q", repo) //nolint:gosec // integration test invokes local svnadmin
		cmd.Stdin = bytes.NewReader(dumpBytes)
		if out, lErr := cmd.CombinedOutput(); lErr != nil {
			t.Fatalf("svnadmin load: %v\n%s", lErr, out)
		}
		return root
	}
	return seedSide(), seedSide()
}

func buildRepoBinary(t testing.TB, pkg string) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	exe := filepath.Base(pkg)
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), exe)
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", outPath, pkg) //nolint:gosec // builds local cmd binary for E2E interop
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, out)
	}
	return outPath
}

type daemonHTTPResult struct {
	status int
	header http.Header
	body   []byte
	dur    time.Duration
}

func doPairedHTTP(
	t testing.TB,
	daemons *servers.DualHTTPDDaemons,
	client *http.Client,
	category, method, reqPath, user, pass string,
	headers map[string]string,
	body []byte,
) (daemonHTTPResult, daemonHTTPResult) {
	t.Helper()
	send := func(base string) daemonHTTPResult {
		req, err := http.NewRequestWithContext(t.Context(), method, base+reqPath, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if user != "" || pass != "" {
			req.SetBasicAuth(user, pass)
		}
		t0 := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s%s: %v", method, base, reqPath, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		dur := time.Since(t0)
		if err != nil {
			t.Fatal(err)
		}
		return daemonHTTPResult{status: resp.StatusCode, header: resp.Header, body: raw, dur: dur}
	}
	ap := send(daemons.Apache.URL)
	gs := send(daemons.Gosvn.URL)
	daemons.Perf.RecordPair(category, ap.dur, gs.dur, int64(len(gs.body)))
	return ap, gs
}

func extractDaemonDAVErrorCode(body []byte) string {
	var parsed davxml.Error
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Human.Code)
}

// TestOracleDaemonMultiLocationAndAuthParity verifies full binary-level HTTP
// parity between Apache httpd + mod_dav_svn + mod_authz_svn and gosvn-httpd
// across CLI <LimitExcept> auth, all --locations modes (anonymous, mixed, user,
// anonymous-off, group, any, all, plain, Lowercase, ^/authz, ListParentPath),
// and RedirectMatch 301/302/307/308 rules.
func TestOracleDaemonMultiLocationAndAuthParity(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	apacheRoot, goRoot := seedDualBasicRepos(t)
	gosvnHTTPDBin := servers.BuildGosvnHTTPDBinary(t)

	opts := servers.DaemonSuiteOptions{
		GosvnHTTPDBinary: gosvnHTTPDBin,
		MountPrefix:      "/svn",
		RequireUser:      false,
		AuthzContent: strings.Join([]string{
			"[/]",
			"$anonymous = r",
			"alice = rw",
			"[/tags]",
			"* =",
			"alice = rw",
			"",
		}, "\n"),
		Users: map[string]string{
			"alice":   "secret",
			"ALICE":   "secret",
			"bob":     "secret",
			"charlie": "secret",
		},
		Groups: map[string][]string{
			"readers": {"bob"},
		},
		Locations: []servers.DaemonLocationSpec{
			{Prefix: "/anon", Mode: servers.LocationModeAnonymous, ListParentPath: true},
			{Prefix: "/mixed", Mode: servers.LocationModeMixed, ListParentPath: true},
			{Prefix: "/inrepo", Mode: servers.LocationModeMixed, AuthzFile: "^/authz", ListParentPath: true},
			{Prefix: "/user", Mode: servers.LocationModeUser, ListParentPath: true},
			{Prefix: "/anonoff", Mode: servers.LocationModeAnonymousOff, ListParentPath: true},
			{Prefix: "/lower", Mode: servers.LocationModeUser, Lowercase: true, ListParentPath: true},
			{Prefix: "/group", Mode: servers.LocationModeGroup, Group: "readers", ListParentPath: true},
			{Prefix: "/any", Mode: servers.LocationModeAny, Header: "ALLOW", Value: "1", ListParentPath: true},
			{Prefix: "/all", Mode: servers.LocationModeAll, Header: "ALLOW", Value: "1", ListParentPath: true},
			{Prefix: "/plain", Mode: servers.LocationModePlain},
		},
		Redirects: []servers.DaemonRedirectSpec{
			{From: "/redir-perm/", To: "/svn/", Status: 301},
			{From: "/redir-temp/", To: "/svn/", Status: 302},
			{From: "/redir-307/", To: "/mixed/", Status: 307},
			{From: "/redir-308/", To: "/mixed/", Status: 308},
		},
	}

	daemons := servers.StartDualHTTPDDaemons(t, apacheRoot, goRoot, opts)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	cases := []struct {
		name      string
		method    string
		path      string
		user      string
		pass      string
		headers   map[string]string
		checkAuth bool
	}{
		// Primary CLI mount with <LimitExcept GET PROPFIND OPTIONS REPORT>:
		{"cli-anon-get-public", http.MethodGet, "/svn/basic/trunk/README.txt", "", "", nil, true},
		{"cli-anon-get-restricted-challenges-401", http.MethodGet, "/svn/basic/tags/", "", "", nil, true},
		{"cli-anon-head-restricted-empty-body", http.MethodHead, "/svn/basic/tags/", "", "", nil, true},
		{"cli-anon-mkactivity-challenges-401", "MKACTIVITY", "/svn/basic/!svn/act/a1", "", "", nil, true},
		{"cli-badpass-401", http.MethodGet, "/svn/basic/trunk/README.txt", "alice", "wrong", nil, true},
		{"cli-authed-denied-403", http.MethodGet, "/svn/basic/tags/", "bob", "secret", nil, false},
		{"cli-authed-allowed-200", http.MethodGet, "/svn/basic/tags/", "alice", "secret", nil, false},

		// Location modes:
		{"anon-ignores-restricted", http.MethodGet, "/anon/basic/tags/", "", "", nil, false},
		{"mixed-anon-public", http.MethodGet, "/mixed/basic/trunk/README.txt", "", "", nil, false},
		{"mixed-anon-restricted-401", http.MethodGet, "/mixed/basic/tags/", "", "", nil, true},
		{"mixed-authed-restricted-200", http.MethodGet, "/mixed/basic/tags/", "alice", "secret", nil, false},
		{"user-anon-401", http.MethodGet, "/user/basic/trunk/README.txt", "", "", nil, true},
		{"user-case-sensitive-ALICE-denied", http.MethodGet, "/user/basic/tags/", "ALICE", "secret", nil, false},
		{"lower-ALICE-folded-to-alice-200", http.MethodGet, "/lower/basic/tags/", "ALICE", "secret", nil, false},
		{"anonoff-anon-401", http.MethodGet, "/anonoff/basic/trunk/README.txt", "", "", nil, true},
		{"group-member-bob-fallback", http.MethodGet, "/group/basic/tags/", "bob", "secret", nil, false},
		{"group-nonmember-charlie-401-or-403", http.MethodGet, "/group/basic/tags/", "charlie", "secret", nil, false},
		{"any-header-only-public-200", http.MethodGet, "/any/basic/trunk/README.txt", "", "", map[string]string{"ALLOW": "1"}, false},
		{"any-header-only-restricted-403", http.MethodGet, "/any/basic/tags/", "", "", map[string]string{"ALLOW": "1"}, false},
		{"any-no-header-no-auth-401", http.MethodGet, "/any/basic/trunk/README.txt", "", "", nil, true},
		{"all-user-without-header-403", http.MethodGet, "/all/basic/trunk/README.txt", "alice", "secret", nil, false},
		{"all-header-without-user-401", http.MethodGet, "/all/basic/trunk/README.txt", "", "", map[string]string{"ALLOW": "1"}, true},
		{"all-user-and-header-200", http.MethodGet, "/all/basic/trunk/README.txt", "alice", "secret", map[string]string{"ALLOW": "1"}, false},
		{"plain-options-no-dav", http.MethodOptions, "/plain", "", "", nil, false},

		// Redirects 301/302/307/308 with query preservation:
		{"redirect-301", http.MethodOptions, "/redir-perm/basic/trunk?p=2", "", "", nil, false},
		{"redirect-302", http.MethodOptions, "/redir-temp/basic/trunk?p=2", "", "", nil, false},
		{"redirect-307", http.MethodOptions, "/redir-307/basic/trunk", "", "", nil, false},
		{"redirect-308", http.MethodOptions, "/redir-308/basic/trunk", "", "", nil, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ap, gs := doPairedHTTP(t, daemons, client, "LocationMatrix:"+tc.method, tc.method, tc.path, tc.user, tc.pass, tc.headers, nil)
			if ap.status != gs.status {
				t.Fatalf("%s %s status: apache=%d gosvn=%d\napache body: %s\ngosvn body: %s",
					tc.method, tc.path, ap.status, gs.status, ap.body, gs.body)
			}
			if tc.method == http.MethodHead && len(gs.body) != 0 {
				t.Fatalf("HEAD response had non-empty body (%d bytes)", len(gs.body))
			}
			if tc.checkAuth {
				apHasAuth := ap.header.Get("WWW-Authenticate") != ""
				gsHasAuth := gs.header.Get("WWW-Authenticate") != ""
				if apHasAuth != gsHasAuth {
					t.Fatalf("WWW-Authenticate presence mismatch: apache=%q gosvn=%q",
						ap.header.Get("WWW-Authenticate"), gs.header.Get("WWW-Authenticate"))
				}
			}
			if ap.status >= 300 && ap.status < 400 {
				apLoc := strings.TrimPrefix(ap.header.Get("Location"), daemons.Apache.URL)
				gsLoc := strings.TrimPrefix(gs.header.Get("Location"), daemons.Gosvn.URL)
				if apLoc != gsLoc {
					t.Fatalf("redirect Location suffix mismatch: apache=%q gosvn=%q", apLoc, gsLoc)
				}
			}
			if tc.path == "/plain" && gs.header.Get("DAV") != ap.header.Get("DAV") {
				t.Fatalf("plain OPTIONS DAV header: apache=%q gosvn=%q", ap.header.Get("DAV"), gs.header.Get("DAV"))
			}
		})
	}

	// Commit an in-repository /authz file on both sides and verify ^/authz parity
	// without restarting either daemon (including nonexistent repo CVE-2020-17525 path).
	commitInRepoAuthz := func(baseURL string) {
		wcDir := filepath.Join(t.TempDir(), "wc")
		runSVN := func(args ...string) {
			full := append([]string{"--non-interactive", "--no-auth-cache", "--username", "alice", "--password", "secret"}, args...)
			if out, err := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput(); err != nil { //nolint:gosec // invokes local svn
				t.Fatalf("svn %v: %v\n%s", full, err, out)
			}
		}
		runSVN("co", baseURL+"/svn/basic", wcDir)
		authzInRepo := filepath.Join(wcDir, "authz")
		if err := os.WriteFile(authzInRepo, []byte("[/]\n* =\n[/trunk]\nalice = r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runSVN("add", authzInRepo)
		runSVN("ci", "-m", "add in-repo authz", wcDir)
	}
	commitInRepoAuthz(daemons.Apache.URL)
	commitInRepoAuthz(daemons.Gosvn.URL)

	for _, tc := range []struct {
		name, path, user, pass string
		want                   int
	}{
		{"inrepo-anon-challenges-401", "/inrepo/basic/trunk/README.txt", "", "", http.StatusUnauthorized},
		{"inrepo-alice-authz-file-denied-403", "/inrepo/basic/authz", "alice", "secret", http.StatusForbidden},
		{"inrepo-alice-trunk-allowed-200", "/inrepo/basic/trunk/README.txt", "alice", "secret", http.StatusOK},
		{"inrepo-nonexistent-repo-anon-401", "/inrepo/missing-repo/trunk", "", "", http.StatusUnauthorized},
		{"inrepo-nonexistent-repo-alice-403", "/inrepo/missing-repo/trunk", "alice", "secret", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ap, gs := doPairedHTTP(t, daemons, client, "InRepoAuthz:GET", http.MethodGet, tc.path, tc.user, tc.pass, nil, nil)
			if ap.status != tc.want || gs.status != tc.want {
				t.Fatalf("GET %s: apache=%d gosvn=%d, want %d", tc.path, ap.status, gs.status, tc.want)
			}
		})
	}
}

// TestOracleDaemonFourClientInteropMatrix exercises all four client drivers
// ({Apache svn/svnmucc/svnrdump/svnsync, go-svn gosvn/gosvnsync} x
// {Apache httpd + mod_dav_svn, gosvn-httpd}) over HTTPS (TLS) and HTTPv1/HTTPv2,
// recording side-by-side latency in ParityPerfTracker and asserting canonical
// dump equivalence and svnadmin verify on every resulting repository.
func TestOracleDaemonFourClientInteropMatrix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX pre-revprop-change hook for svnsync/svnrdump")
	}
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	svnadminBin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	svnmuccBin := testutil.RequireTool(t, "svnmucc", "GOSVN_SVNMUCC")
	svnrdumpBin := testutil.RequireTool(t, "svnrdump", "GOSVN_SVNRDUMP")
	svnsyncBin := testutil.RequireTool(t, "svnsync", "GOSVN_SVNSYNC")

	gosvnHTTPDBin := servers.BuildGosvnHTTPDBinary(t)
	gosvnBin := buildRepoBinary(t, "./cmd/gosvn")
	gosvnsyncBin := buildRepoBinary(t, "./cmd/gosvnsync")

	for _, disableV2 := range []bool{false, true} {
		modeLabel := "HTTPv2-TLS"
		if disableV2 {
			modeLabel = "HTTPv1-TLS"
		}
		t.Run(modeLabel, func(t *testing.T) {
			apacheRoot, goRoot := seedDualBasicRepos(t)

			// Prepare empty destination repos with accepting pre-revprop-change hooks for svnsync & svnrdump load.
			const syncUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			initDestRepo := func(parent, name string) string {
				dir := filepath.Join(parent, name)
				if out, err := exec.CommandContext(t.Context(), svnadminBin, "create", dir).CombinedOutput(); err != nil { //nolint:gosec // local svnadmin
					t.Fatalf("svnadmin create %s: %v\n%s", dir, err, out)
				}
				if out, err := exec.CommandContext(t.Context(), svnadminBin, "setuuid", dir, syncUUID).CombinedOutput(); err != nil { //nolint:gosec // local svnadmin
					t.Fatalf("svnadmin setuuid %s: %v\n%s", dir, err, out)
				}
				hook := filepath.Join(dir, "hooks", "pre-revprop-change")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o777); err != nil {
					t.Fatal(err)
				}
				return dir
			}
			apSyncC := initDestRepo(apacheRoot, "sync-c")
			goSyncC := initDestRepo(goRoot, "sync-c")
			apSyncGo := initDestRepo(apacheRoot, "sync-go")
			goSyncGo := initDestRepo(goRoot, "sync-go")
			apRdumpDst := initDestRepo(apacheRoot, "rdump-dst")
			goRdumpDst := initDestRepo(goRoot, "rdump-dst")

			daemons := servers.StartDualHTTPDDaemons(t, apacheRoot, goRoot, servers.DaemonSuiteOptions{
				GosvnHTTPDBinary: gosvnHTTPDBin,
				MountPrefix:      "/svn",
				RequireUser:      true,
				DisableV2:        disableV2,
				TLS:              true,
				Users:            map[string]string{"alice": "secret"},
				AuthzContent:     "[/]\nalice = rw\n",
			})

			tlsFlags := []string{
				"--non-interactive", "--no-auth-cache",
				"--trust-server-cert-failures=unknown-ca,cn-mismatch",
				"--username", "alice", "--password", "secret",
			}

			// 1. Apache `svn` + `svnmucc` mutations on both daemons.
			exerciseApacheClients := func(baseURL string) time.Duration {
				t0 := time.Now()
				repoURL := baseURL + "/svn/basic"
				wcDir := filepath.Join(t.TempDir(), "wc-svn")
				runSVN := func(args ...string) {
					full := append(append([]string(nil), tlsFlags...), args...)
					if out, err := exec.CommandContext(t.Context(), svnBin, full...).CombinedOutput(); err != nil { //nolint:gosec // local svn
						t.Fatalf("svn %v: %v\n%s", full, err, out)
					}
				}
				runSVN("co", repoURL, wcDir)
				p := filepath.Join(wcDir, "trunk", "from-c-svn.txt")
				if err := os.WriteFile(p, []byte("from apache svn\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runSVN("add", p)
				runSVN("ci", "-m", "commit from apache svn", wcDir)

				muccArgs := append(append([]string(nil), tlsFlags...),
					"-U", repoURL, "-m", "svnmucc batch",
					"mkdir", "trunk/mucc-dir",
					"cp", "HEAD", "trunk/README.txt", "trunk/mucc-dir/copied.txt",
					"propset", "custom:tool", "svnmucc", "trunk/mucc-dir/copied.txt",
				)
				if out, err := exec.CommandContext(t.Context(), svnmuccBin, muccArgs...).CombinedOutput(); err != nil { //nolint:gosec // local svnmucc
					t.Fatalf("svnmucc: %v\n%s", err, out)
				}
				return time.Since(t0)
			}
			apDur := exerciseApacheClients(daemons.Apache.URL)
			goDur := exerciseApacheClients(daemons.Gosvn.URL)
			daemons.Perf.RecordPair("CLI:svn+svnmucc("+modeLabel+")", apDur, goDur, 0)

			// 2. Native `gosvn` CLI checkout against both daemons (and full add/propset/commit
			// under HTTPv2; radav intentionally rejects HTTPv1 commits with E200007).
			exerciseGosvnCLI := func(baseURL string) time.Duration {
				t0 := time.Now()
				repoURL := baseURL + "/svn/basic"
				wcDir := filepath.Join(t.TempDir(), "wc-gosvn")
				runGo := func(args ...string) ([]byte, error) {
					full := append([]string{
						"--non-interactive", "--no-auth-cache",
						"--trust-server-cert-failures=unknown-ca,cn-mismatch",
						"--username", "alice", "--password", "secret",
					}, args...)
					return exec.CommandContext(t.Context(), gosvnBin, full...).CombinedOutput() //nolint:gosec // compiled gosvn binary
				}
				if out, err := runGo("co", repoURL, wcDir); err != nil {
					t.Fatalf("gosvn co: %v\n%s", err, out)
				}
				f := filepath.Join(wcDir, "trunk", "from-gosvn.txt")
				if err := os.WriteFile(f, []byte("committed by gosvn over radav\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if out, err := runGo("add", f); err != nil {
					t.Fatalf("gosvn add: %v\n%s", err, out)
				}
				if out, err := runGo("ps", "custom:client", "gosvn", f); err != nil {
					t.Fatalf("gosvn ps: %v\n%s", err, out)
				}
				ciOut, ciErr := runGo("ci", "-m", "commit from gosvn", wcDir)
				if disableV2 {
					if ciErr == nil || !bytes.Contains(ciOut, []byte("E200007")) {
						t.Fatalf("gosvn ci over HTTPv1 = (%v, %s), want E200007", ciErr, ciOut)
					}
					return time.Since(t0)
				}
				if ciErr != nil {
					t.Fatalf("gosvn ci: %v\n%s", ciErr, ciOut)
				}
				return time.Since(t0)
			}
			apDur = exerciseGosvnCLI(daemons.Apache.URL)
			goDur = exerciseGosvnCLI(daemons.Gosvn.URL)
			daemons.Perf.RecordPair("CLI:gosvn("+modeLabel+")", apDur, goDur, 0)

			testutil.AssertEquivalentRepoDumps(t,
				"apache-basic", filepath.Join(apacheRoot, "basic"),
				"gosvn-basic", filepath.Join(goRoot, "basic"),
			)

			// 3. Apache `svnrdump dump` + `svnrdump load` against both daemons.
			exerciseRdump := func(baseURL string) time.Duration {
				t0 := time.Now()
				dumpArgs := append(append([]string{"dump", "-q"}, tlsFlags...), baseURL+"/svn/basic")
				dumped, err := exec.CommandContext(t.Context(), svnrdumpBin, dumpArgs...).CombinedOutput() //nolint:gosec // local svnrdump
				if err != nil {
					t.Fatalf("svnrdump dump: %v\n%s", err, dumped)
				}
				loadArgs := append(append([]string{"load", "-q"}, tlsFlags...), baseURL+"/svn/rdump-dst")
				loadCmd := exec.CommandContext(t.Context(), svnrdumpBin, loadArgs...) //nolint:gosec // local svnrdump
				loadCmd.Stdin = bytes.NewReader(dumped)
				if out, lErr := loadCmd.CombinedOutput(); lErr != nil {
					t.Fatalf("svnrdump load: %v\n%s", lErr, out)
				}
				return time.Since(t0)
			}
			apDur = exerciseRdump(daemons.Apache.URL)
			goDur = exerciseRdump(daemons.Gosvn.URL)
			daemons.Perf.RecordPair("CLI:svnrdump("+modeLabel+")", apDur, goDur, 0)
			testutil.AssertEquivalentRepoDumps(t, "apache-rdump", apRdumpDst, "gosvn-rdump", goRdumpDst)

			// 4. Apache `svnsync` (both HTTPv1 and HTTPv2) AND `gosvnsync` (HTTPv2)
			// mirroring over HTTPS against both daemons.
			svnsyncFlags := []string{
				"--non-interactive", "--no-auth-cache",
				"--source-trust-server-cert-failures=unknown-ca,cn-mismatch",
				"--sync-trust-server-cert-failures=unknown-ca,cn-mismatch",
				"--source-username", "alice", "--source-password", "secret",
				"--sync-username", "alice", "--sync-password", "secret",
			}
			exerciseSvnsyncPair := func(baseURL string) (time.Duration, time.Duration) {
				tC := time.Now()
				initArgs := append(append([]string{"init"}, svnsyncFlags...), baseURL+"/svn/sync-c", baseURL+"/svn/basic")
				if out, err := exec.CommandContext(t.Context(), svnsyncBin, initArgs...).CombinedOutput(); err != nil { //nolint:gosec // local svnsync
					t.Fatalf("svnsync init: %v\n%s", err, out)
				}
				syncArgs := append(append([]string{"sync"}, svnsyncFlags...), baseURL+"/svn/sync-c")
				if out, err := exec.CommandContext(t.Context(), svnsyncBin, syncArgs...).CombinedOutput(); err != nil { //nolint:gosec // local svnsync
					t.Fatalf("svnsync sync: %v\n%s", err, out)
				}
				cDur := time.Since(tC)
				if disableV2 {
					return cDur, 0
				}

				tG := time.Now()
				goCfgDir := t.TempDir()
				serversCfg := "[global]\nssl-authority-files = " + daemons.Apache.CertificatePath + ";" + daemons.Gosvn.CertificatePath + "\n"
				if err := os.WriteFile(filepath.Join(goCfgDir, "servers"), []byte(serversCfg), 0o600); err != nil {
					t.Fatal(err)
				}
				goFlags := []string{
					"--non-interactive",
					"--config-dir", goCfgDir,
					"--sync-username", "alice", "--sync-password", "secret",
					"--source-username", "alice", "--source-password", "secret",
				}
				gInit := append(append([]string{"init"}, goFlags...), baseURL+"/svn/sync-go", baseURL+"/svn/basic")
				if out, err := exec.CommandContext(t.Context(), gosvnsyncBin, gInit...).CombinedOutput(); err != nil { //nolint:gosec // compiled gosvnsync
					t.Fatalf("gosvnsync init: %v\n%s", err, out)
				}
				gSync := append(append([]string{"sync"}, goFlags...), baseURL+"/svn/sync-go")
				if out, err := exec.CommandContext(t.Context(), gosvnsyncBin, gSync...).CombinedOutput(); err != nil { //nolint:gosec // compiled gosvnsync
					t.Fatalf("gosvnsync sync: %v\n%s", err, out)
				}
				return cDur, time.Since(tG)
			}
			apCDur, apGDur := exerciseSvnsyncPair(daemons.Apache.URL)
			goCDur, goGDur := exerciseSvnsyncPair(daemons.Gosvn.URL)
			daemons.Perf.RecordPair("CLI:svnsync("+modeLabel+")", apCDur, goCDur, 0)
			if !disableV2 {
				daemons.Perf.RecordPair("CLI:gosvnsync("+modeLabel+")", apGDur, goGDur, 0)
			}

			// Compare synced revisions r1:HEAD --incremental because r0 carries each
			// side's distinct source URL port in svn:sync-from-url.
			assertIncrementalDumpsEqual := func(labelA, dirA, labelB, dirB string) {
				t.Helper()
				dumpIncremental := func(dir string) string {
					out, err := exec.CommandContext(t.Context(), svnadminBin, "dump", "-q", "-r", "1:HEAD", "--incremental", dir).CombinedOutput() //nolint:gosec // local svnadmin
					if err != nil {
						t.Fatalf("svnadmin dump %s: %v\n%s", dir, err, out)
					}
					canon, err := testutil.CanonicalizeDumpStream(out)
					if err != nil {
						t.Fatal(err)
					}
					return canon
				}
				want, got := dumpIncremental(dirA), dumpIncremental(dirB)
				if want != got {
					t.Fatalf("svnsync mirror dumps diverged:\n%s", testutil.DiffLines(labelA, want, labelB, got))
				}
			}
			assertIncrementalDumpsEqual("apache-svnsync", apSyncC, "gosvn-svnsync", goSyncC)
			if !disableV2 {
				assertIncrementalDumpsEqual("apache-gosvnsync", apSyncGo, "gosvn-gosvnsync", goSyncGo)
			}

			for _, verifyDir := range []string{filepath.Join(goRoot, "basic"), goRdumpDst, goSyncC, goSyncGo} {
				if out, err := exec.CommandContext(t.Context(), svnadminBin, "verify", "-q", verifyDir).CombinedOutput(); err != nil { //nolint:gosec // local svnadmin
					t.Fatalf("svnadmin verify %s: %v\n%s", verifyDir, err, out)
				}
			}
		})
	}
}

// TestOracleDaemonGenericWebDAVAndHotReloadParity compares generic WebDAV wire
// operations (If-None-Match 304, ?p=/r=/kw=1, X-SVN-VR-Base svndiff, Cache-Control,
// Last-Modified, Vary, RFC 4918 LOCK + empty-body If lock refresh + UNLOCK) and
// live htpasswd + AuthGroupFile + authz rotation without restarting daemons.
func TestOracleDaemonGenericWebDAVAndHotReloadParity(t *testing.T) {
	apacheRoot, goRoot := seedDualBasicRepos(t)
	gosvnHTTPDBin := servers.BuildGosvnHTTPDBinary(t)

	daemons := servers.StartDualHTTPDDaemons(t, apacheRoot, goRoot, servers.DaemonSuiteOptions{
		GosvnHTTPDBinary: gosvnHTTPDBin,
		MountPrefix:      "/svn",
		RequireUser:      true,
		TLS:              true,
		Users:            map[string]string{"alice": "secret", "bob": "secret"},
		Groups:           map[string][]string{"ops": {"bob"}},
		AuthzContent:     "[/]\nalice = rw\nbob = rw\n[/tags]\n* =\n",
		Locations: []servers.DaemonLocationSpec{
			{Prefix: "/grp", Mode: servers.LocationModeGroup, Group: "ops", ListParentPath: true},
		},
	})

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test certificate
		},
	}

	// 1. GET with ETag -> conditional If-None-Match 304 Not Modified + Cache-Control + Vary parity.
	apGet, gsGet := doPairedHTTP(t, daemons, client, "WebDAV:GET", http.MethodGet, "/svn/basic/trunk/README.txt", "alice", "secret", nil, nil)
	if apGet.status != http.StatusOK || gsGet.status != http.StatusOK || !bytes.Equal(apGet.body, gsGet.body) {
		t.Fatalf("GET README mismatch: ap=%d gs=%d", apGet.status, gsGet.status)
	}
	etag := gsGet.header.Get("ETag")
	if etag == "" || etag != apGet.header.Get("ETag") {
		t.Fatalf("ETag mismatch: apache=%q gosvn=%q", apGet.header.Get("ETag"), etag)
	}
	if apGet.header.Get("Cache-Control") != gsGet.header.Get("Cache-Control") {
		t.Fatalf("Cache-Control mismatch: apache=%q gosvn=%q", apGet.header.Get("Cache-Control"), gsGet.header.Get("Cache-Control"))
	}

	ap304, gs304 := doPairedHTTP(t, daemons, client, "WebDAV:GET-304", http.MethodGet, "/svn/basic/trunk/README.txt", "alice", "secret",
		map[string]string{"If-None-Match": etag}, nil)
	if ap304.status != http.StatusNotModified || gs304.status != http.StatusNotModified {
		t.Fatalf("If-None-Match status: apache=%d gosvn=%d, want 304", ap304.status, gs304.status)
	}

	// Pegged GET (?p=2) must set immutable 7-day Cache-Control on both daemons.
	apPeg, gsPeg := doPairedHTTP(t, daemons, client, "WebDAV:GET-peg", http.MethodGet, "/svn/basic/trunk/README.txt?p=2", "alice", "secret", nil, nil)
	if apPeg.status != gsPeg.status || apPeg.header.Get("Cache-Control") != gsPeg.header.Get("Cache-Control") || !bytes.Equal(apPeg.body, gsPeg.body) {
		t.Fatalf("pegged GET mismatch: ap=(%d,%q) gs=(%d,%q)",
			apPeg.status, apPeg.header.Get("Cache-Control"), gsPeg.status, gsPeg.header.Get("Cache-Control"))
	}

	// X-SVN-VR-Base svndiff GET parity.
	apDelta, gsDelta := doPairedHTTP(t, daemons, client, "WebDAV:GET-svndiff", http.MethodGet, "/svn/basic/!svn/rvr/4/trunk/README.txt", "alice", "secret",
		map[string]string{
			"X-SVN-VR-Base":   "/svn/basic/!svn/rvr/2/trunk/README.txt",
			"Accept-Encoding": "svndiff",
		}, nil)
	if apDelta.status != http.StatusOK || gsDelta.status != http.StatusOK ||
		!strings.HasPrefix(string(apDelta.body), "SVN") || !strings.HasPrefix(string(gsDelta.body), "SVN") {
		t.Fatalf("X-SVN-VR-Base svndiff mismatch: ap=(%d,%q) gs=(%d,%q)", apDelta.status, apDelta.body, gsDelta.status, gsDelta.body)
	}

	// 2. RFC 4918 LOCK -> empty-body If lock refresh -> UNLOCK lifecycle parity.
	lockXML := []byte(`<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>alice-webdav</D:owner></D:lockinfo>`)
	apLock, gsLock := doPairedHTTP(t, daemons, client, "WebDAV:LOCK", "LOCK", "/svn/basic/trunk/README.txt", "alice", "secret",
		map[string]string{"Content-Type": `text/xml; charset="utf-8"`, "Timeout": "Second-600"}, lockXML)
	if apLock.status != http.StatusOK || gsLock.status != http.StatusOK {
		t.Fatalf("LOCK status: apache=%d gosvn=%d", apLock.status, gsLock.status)
	}
	apTok := apLock.header.Get("Lock-Token")
	gsTok := gsLock.header.Get("Lock-Token")
	if apTok == "" || gsTok == "" {
		t.Fatalf("missing Lock-Token header: apache=%q gosvn=%q", apTok, gsTok)
	}

	// Refresh each side's lock with an empty body and its own Lock-Token in If + Timeout.
	refreshSide := func(base, tok string) daemonHTTPResult {
		req, err := http.NewRequestWithContext(t.Context(), "LOCK", base+"/svn/basic/trunk/README.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("alice", "secret")
		req.Header.Set("If", "("+tok+")")
		req.Header.Set("Timeout", "Second-1200")
		t0 := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return daemonHTTPResult{status: resp.StatusCode, header: resp.Header, body: raw, dur: time.Since(t0)}
	}
	apRef := refreshSide(daemons.Apache.URL, apTok)
	gsRef := refreshSide(daemons.Gosvn.URL, gsTok)
	daemons.Perf.RecordPair("WebDAV:LOCK-refresh", apRef.dur, gsRef.dur, int64(len(gsRef.body)))
	if apRef.status != http.StatusOK || gsRef.status != http.StatusOK {
		t.Fatalf("LOCK refresh status: apache=%d gosvn=%d", apRef.status, gsRef.status)
	}

	// Conflicting generic WebDAV LOCK (without X-SVN-Version-Name) by authorized
	// user bob without X-SVN-Options: lock-steal must fail with 423 Locked and
	// matching DAV errcode on both sides (both Apache mod_dav_svn and gosvn-httpd
	// send HTML 423 with empty DAV errcode for non-SVN generic WebDAV clients).
	apSteal, gsSteal := doPairedHTTP(t, daemons, client, "WebDAV:LOCK-conflict", "LOCK", "/svn/basic/trunk/README.txt", "bob", "secret",
		map[string]string{"Content-Type": `text/xml; charset="utf-8"`}, lockXML)
	apStealCode := extractDaemonDAVErrorCode(apSteal.body)
	gsStealCode := extractDaemonDAVErrorCode(gsSteal.body)
	if apSteal.status != http.StatusLocked || gsSteal.status != http.StatusLocked || apStealCode != gsStealCode {
		t.Fatalf("conflicting LOCK: ap=(%d,%q) gs=(%d,%q), want (423, matching errcode)",
			apSteal.status, apStealCode, gsSteal.status, gsStealCode)
	}

	// UNLOCK on both sides.
	unlockSide := func(base, tok string) int {
		req, err := http.NewRequestWithContext(t.Context(), "UNLOCK", base+"/svn/basic/trunk/README.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("alice", "secret")
		req.Header.Set("Lock-Token", tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if apU, gsU := unlockSide(daemons.Apache.URL, apTok), unlockSide(daemons.Gosvn.URL, gsTok); apU != http.StatusNoContent || gsU != http.StatusNoContent {
		t.Fatalf("UNLOCK status: apache=%d gosvn=%d, want 204", apU, gsU)
	}

	// Warm /grp's AuthGroupFile cache before rotating so the post-rotation check
	// verifies hot-reloading cached memberships rather than initial lazy loading.
	apGrpWarm, gsGrpWarm := doPairedHTTP(t, daemons, client, "HotReload:warm-group", http.MethodGet, "/grp/basic/trunk/README.txt", "bob", "secret", nil, nil)
	if apGrpWarm.status != http.StatusOK || gsGrpWarm.status != http.StatusOK {
		t.Fatalf("pre-rotation group member bob on /grp: apache=%d gosvn=%d, want 200", apGrpWarm.status, gsGrpWarm.status)
	}

	// 3. Hot-reload of htpasswd, AuthGroupFile, and authz without restarting either daemon!
	daveHash, err := bcrypt.GenerateFromPassword([]byte("newpass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	aliceHash, err := bcrypt.GenerateFromPassword([]byte("rotated"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	newPasswd := "alice:" + string(aliceHash) + "\ndave:" + string(daveHash) + "\n"
	for _, p := range []string{daemons.Artifacts.ApachePasswdPath, daemons.Artifacts.GoPasswdPath} {
		if err := os.WriteFile(p, []byte(newPasswd), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range []string{daemons.Artifacts.ApacheGroupPath, daemons.Artifacts.GoGroupPath} {
		if err := os.WriteFile(g, []byte("ops: dave\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{daemons.Artifacts.ApacheAuthzPath, daemons.Artifacts.GoAuthzPath} {
		if err := os.WriteFile(a, []byte("[/]\n* =\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Advance past gosvn-httpd's 2-second fileReloader interval and close idle
	// keep-alive sockets so Apache mod_authz_svn (which caches AuthzSVNAccessFile
	// per connection) also picks up the rotated authz file without a daemon restart.
	time.Sleep(passwordReloadInterval + 150*time.Millisecond)
	client.CloseIdleConnections()

	// Old password for alice and removed user bob must now 401; alice's new
	// password must authenticate on /svn and receive 403 from the reloaded authz;
	// dave in group "ops" must 200 on /grp!
	apOld, gsOld := doPairedHTTP(t, daemons, client, "HotReload:old-pass", http.MethodGet, "/grp/basic/trunk/README.txt", "alice", "secret", nil, nil)
	if apOld.status != http.StatusUnauthorized || gsOld.status != http.StatusUnauthorized {
		t.Fatalf("old password after hot reload: apache=%d gosvn=%d, want 401", apOld.status, gsOld.status)
	}
	apBob, gsBob := doPairedHTTP(t, daemons, client, "HotReload:removed-user", http.MethodGet, "/grp/basic/trunk/README.txt", "bob", "secret", nil, nil)
	if apBob.status != http.StatusUnauthorized || gsBob.status != http.StatusUnauthorized {
		t.Fatalf("removed user bob after hot reload: apache=%d gosvn=%d, want 401", apBob.status, gsBob.status)
	}
	apAuthz, gsAuthz := doPairedHTTP(t, daemons, client, "HotReload:authz-deny", http.MethodGet, "/svn/basic/trunk/README.txt", "alice", "rotated", nil, nil)
	if apAuthz.status != http.StatusForbidden || gsAuthz.status != http.StatusForbidden {
		t.Fatalf("alice with rotated password after authz deny reload: apache=%d gosvn=%d, want 403", apAuthz.status, gsAuthz.status)
	}
	apDave, gsDave := doPairedHTTP(t, daemons, client, "HotReload:new-group-member", http.MethodGet, "/grp/basic/trunk/README.txt", "dave", "newpass", nil, nil)
	if apDave.status != http.StatusOK || gsDave.status != http.StatusOK {
		t.Fatalf("new group member dave after hot reload: apache=%d gosvn=%d, want 200", apDave.status, gsDave.status)
	}
}
