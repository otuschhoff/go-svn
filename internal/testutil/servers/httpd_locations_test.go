package servers

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/repos"
)

func TestCompileDualDaemonConfigsAllModesAndRedirects(t *testing.T) {
	t.Parallel()
	apacheWork := t.TempDir()
	apacheRepos := t.TempDir()
	goWork := t.TempDir()
	goRepos := t.TempDir()

	opts := DaemonSuiteOptions{
		Host:          "127.0.0.1",
		Realm:         "Subversion Repository",
		MountPrefix:   "/svn",
		RequireUser:   false,
		DisableV2:     true,
		TLS:           true,
		BulkUpdates:   BulkUpdatesOff,
		MaxRequestMiB: 4,
		MaxConcurrent: 16,
		AuthzContent:  "[/]\n$anonymous = r\nalice = rw\n",
		Users:         map[string]string{"alice": "secret", "ALICE": "secret", "bob": "pass2"},
		Groups:        map[string][]string{"readers": {"alice", "bob"}},
		ExtraMounts: []ExtraMountSpec{
			{Prefix: "/single", Kind: ExtraMountRepo, Dir: "basic"},
			{Prefix: "/extra-parent", Kind: ExtraMountParent, ApacheDir: apacheRepos, GoDir: goRepos},
		},
		StartupTimeout: 5 * time.Second,
		Locations: []DaemonLocationSpec{
			{Prefix: "/anon", Mode: LocationModeAnonymous, ListParentPath: true},
			{Prefix: "/mixed", Mode: LocationModeMixed, ListParentPath: true},
			{Prefix: "/inrepo", Mode: LocationModeMixed, AuthzFile: "^/authz"},
			{Prefix: "/noauth", Mode: LocationModeNoAuthWhenAnonymous},
			{Prefix: "/user", Mode: LocationModeUser, Lowercase: true, DenyRecursiveRoot: true},
			{Prefix: "/anonoff", Mode: LocationModeAnonymousOff},
			{Prefix: "/grp", Mode: LocationModeGroup, Group: "readers"},
			{Prefix: "/any", Mode: LocationModeAny, Header: "ALLOW", Value: "1"},
			{Prefix: "/all", Mode: LocationModeAll, Header: "ALLOW", Value: "1"},
			{Prefix: "/plain", Mode: LocationModePlain},
		},
		Redirects: []DaemonRedirectSpec{
			{From: "/old-perm/", To: "/svn/", Status: 301},
			{From: "/old-temp/", To: "/svn/", Status: 302},
			{From: "/v307/", To: "/mixed/", Status: 307},
			{From: "/v308/", To: "/mixed/", Status: 308},
		},
	}

	artifacts, err := CompileDualDaemonConfigs(
		t,
		apacheWork, apacheRepos,
		goWork, goRepos,
		"127.0.0.1:18080", "/tmp/cert.pem", "/tmp/key.pem",
		[]string{`LoadModule dav_svn_module "/tmp/mod_dav_svn.so"`},
		opts,
	)
	if err != nil {
		t.Fatalf("CompileDualDaemonConfigs: %v", err)
	}

	for _, want := range []string{
		"SSLEngine On",
		"SVNAdvertiseV2Protocol Off",
		"SVNAllowBulkUpdates Off",
		"Require valid-user",
		"<Limit GET PROPFIND OPTIONS REPORT>",
		"SVNPath " + directiveQuote(filepath.Join(apacheRepos, "basic")),
		"SVNListParentPath Off",
		"SVNListParentPath On",
		"Satisfy Any",
		`AuthzSVNAccessFile "^/authz"`,
		"AuthzSVNNoAuthWhenAnonymousAllowed On",
		"AuthzForceUsernameCase Lower",
		"DontDoThatConfigFile ",
		"AuthzSVNAnonymous Off",
		"AuthGroupFile ",
		"Require group readers",
		"AuthzSVNAuthoritative Off",
		"<RequireAny>",
		"Require expr req('ALLOW') == '1'",
		"<RequireAll>",
		"Alias /plain ",
		"RedirectMatch 301 ^/old-perm/(.*)$ /svn/$1",
		"RedirectMatch 302 ^/old-temp/(.*)$ /svn/$1",
		"RedirectMatch 307 ^/v307/(.*)$ /mixed/$1",
		"RedirectMatch 308 ^/v308/(.*)$ /mixed/$1",
	} {
		if !strings.Contains(artifacts.ApacheConfig, want) {
			t.Errorf("ApacheConfig missing %q:\n%s", want, artifacts.ApacheConfig)
		}
	}
	if strings.Contains(artifacts.ApacheConfig, "AuthzSVNReposRelativeAccessFile") {
		t.Errorf("ApacheConfig must use AuthzSVNAccessFile (not AuthzSVNReposRelativeAccessFile) for ^/authz:\n%s", artifacts.ApacheConfig)
	}
	if strings.Contains(artifacts.ApacheConfig, goRepos) || strings.Contains(artifacts.ApacheConfig, strings.Trim(directiveQuote(goRepos), `"`)) {
		t.Errorf("ApacheConfig leaked goRepos path %q:\n%s", goRepos, artifacts.ApacheConfig)
	}
	joinedGoArgs := strings.Join(artifacts.GoArgs, " ")
	if !strings.Contains(joinedGoArgs, "/single=repo:"+filepath.Join(goRepos, "basic")) ||
		!strings.Contains(joinedGoArgs, "/extra-parent=parent:"+goRepos) ||
		strings.Contains(joinedGoArgs, apacheRepos) {
		t.Errorf("unexpected side-isolated ExtraMounts in GoArgs: %v", artifacts.GoArgs)
	}

	// Single-repo primary mount (--root-path / SVNPath) with RequireUser=true.
	singleOpts := DaemonSuiteOptions{
		MountPrefix:    "/rootrepo",
		SingleRepoName: "only",
		RequireUser:    true,
		Users:          map[string]string{"alice": "secret"},
	}
	singleArtifacts, err := CompileDualDaemonConfigs(
		t, t.TempDir(), apacheRepos, t.TempDir(), goRepos,
		"127.0.0.1:18081", "", "", nil, singleOpts,
	)
	if err != nil {
		t.Fatalf("CompileDualDaemonConfigs(single repo): %v", err)
	}
	if !strings.Contains(singleArtifacts.ApacheConfig, "SVNPath ") || strings.Contains(singleArtifacts.ApacheConfig, "Satisfy Any") {
		t.Fatalf("unexpected single-repo ApacheConfig:\n%s", singleArtifacts.ApacheConfig)
	}
	if needsSatisfyCompat(singleOpts) {
		t.Fatal("needsSatisfyCompat(RequireUser=true) = true, want false")
	}
	if !needsSatisfyCompat(DaemonSuiteOptions{MountPrefix: "/svn", Users: map[string]string{"alice": "secret"}}) {
		t.Fatal("needsSatisfyCompat(CLI mount with Users and RequireUser=false) = false, want true")
	}
	joinedArgs := strings.Join(singleArtifacts.GoArgs, " ")
	if !strings.Contains(joinedArgs, "--root-path") || !strings.Contains(joinedArgs, "--require-user") {
		t.Fatalf("unexpected single-repo GoArgs: %v", singleArtifacts.GoArgs)
	}

	// Verify generated locations.json round-trips cleanly with unknown-field disallowance.
	var parsed gosvnJSONConfig
	dec := json.NewDecoder(strings.NewReader(artifacts.GoLocationsJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("decode generated locations.json: %v", err)
	}
	if len(parsed.Locations) != len(opts.Locations) || len(parsed.Redirects) != len(opts.Redirects) {
		t.Fatalf("parsed locations/redirects counts = (%d, %d), want (%d, %d)",
			len(parsed.Locations), len(parsed.Redirects), len(opts.Locations), len(opts.Redirects))
	}
}

func TestDaemonSuiteOptionsValidationRejectsInvalidSpecs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		opts DaemonSuiteOptions
	}{
		{"newline in realm", DaemonSuiteOptions{Realm: "bad\nrealm"}},
		{"bad bulk updates", DaemonSuiteOptions{BulkUpdates: "Invalid"}},
		{"empty username", DaemonSuiteOptions{Users: map[string]string{"": "pw"}}},
		{"colon in group name", DaemonSuiteOptions{Groups: map[string][]string{"bad:grp": {"alice"}}}},
		{"space in group member", DaemonSuiteOptions{Groups: map[string][]string{"grp": {"alice bob"}}}},
		{"bad extra mount", DaemonSuiteOptions{ExtraMounts: []ExtraMountSpec{{Prefix: "rel", Kind: ExtraMountRepo, Dir: "basic"}}}},
		{"shared absolute extra mount", DaemonSuiteOptions{ExtraMounts: []ExtraMountSpec{{Prefix: "/shared", Kind: ExtraMountRepo, Dir: t.TempDir()}}}},
		{"partial side-specific extra mount", DaemonSuiteOptions{ExtraMounts: []ExtraMountSpec{{Prefix: "/half", Kind: ExtraMountRepo, ApacheDir: t.TempDir()}}}},
		{"user mode without users", DaemonSuiteOptions{Locations: []DaemonLocationSpec{{Prefix: "/u", Mode: LocationModeUser}}}},
		{"group mode without group", DaemonSuiteOptions{
			Users:     map[string]string{"a": "b"},
			Groups:    map[string][]string{"g": {"a"}},
			Locations: []DaemonLocationSpec{{Prefix: "/g", Mode: LocationModeGroup}},
		}},
		{"any mode without header", DaemonSuiteOptions{
			Users:     map[string]string{"a": "b"},
			Locations: []DaemonLocationSpec{{Prefix: "/any", Mode: LocationModeAny}},
		}},
		{"unknown mode", DaemonSuiteOptions{Locations: []DaemonLocationSpec{{Prefix: "/x", Mode: "bogus"}}}},
		{"bad redirect status", DaemonSuiteOptions{Redirects: []DaemonRedirectSpec{{From: "/a/", To: "/b/", Status: 303}}}},
		{"relative redirect", DaemonSuiteOptions{Redirects: []DaemonRedirectSpec{{From: "a/", To: "/b/", Status: 301}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.applyDefaults()
			if err := tc.opts.validate(); err == nil {
				t.Fatalf("expected validation error for %+v", tc.opts)
			}
		})
	}

	var nilGosvn *GosvnHTTPD
	if got := nilGosvn.Output(); got != "" {
		t.Fatalf("nil GosvnHTTPD.Output() = %q, want empty", got)
	}
	if err := nilGosvn.StopGraceful(time.Second); err != nil {
		t.Fatalf("nil GosvnHTTPD.StopGraceful() = %v, want nil", err)
	}
	nilGosvn.Close()
}

func TestStartGosvnHTTPDSubprocessTLSAndGracefulShutdown(t *testing.T) {
	binPath := BuildGosvnHTTPDBinary(t)
	parentDir := t.TempDir()
	repoDir := filepath.Join(parentDir, "sample")
	repo, err := repos.Create(t.Context(), repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.Close(); err != nil {
		t.Fatal(err)
	}

	authzPath := filepath.Join(t.TempDir(), "authz")
	if err = os.WriteFile(authzPath, []byte("[/]\n$anonymous = r\nalice = rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apacheWork := t.TempDir()
	goWork := t.TempDir()
	opts := DaemonSuiteOptions{
		Users:        map[string]string{"alice": "secret"},
		Groups:       map[string][]string{"devs": {"alice"}},
		AuthzContent: "[/]\n$anonymous = r\nalice = rw\n",
		Locations: []DaemonLocationSpec{
			{Prefix: "/mixed", Mode: LocationModeMixed, ListParentPath: true},
			{Prefix: "/plain", Mode: LocationModePlain},
		},
		Redirects: []DaemonRedirectSpec{
			{From: "/legacy/", To: "/mixed/", Status: 301},
		},
	}
	artifacts, err := CompileDualDaemonConfigs(
		t, apacheWork, parentDir, goWork, parentDir,
		"127.0.0.1:18082", "", "", nil, opts,
	)
	if err != nil {
		t.Fatal(err)
	}

	perf := testutil.NewParityPerfTracker("gosvn-subprocess-e2e", "apache-httpd", "gosvn-httpd")
	srv := StartGosvnHTTPD(t, binPath, true, "/plain", 10*time.Second, perf, artifacts.GoArgs...)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test certificate
		},
	}

	// 1. Plain location OPTIONS over HTTPS.
	optReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.URL+"/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	optResp, err := client.Do(optReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, optResp.Body)
	_ = optResp.Body.Close()
	perf.RecordTarget("HTTPS:OPTIONS:plain", time.Since(t0), 0)
	if optResp.StatusCode != http.StatusOK || optResp.Header.Get("DAV") != "" {
		t.Fatalf("OPTIONS /plain = (%d, DAV=%q), want (200, empty)", optResp.StatusCode, optResp.Header.Get("DAV"))
	}

	// 2. Redirect preserves HTTPS scheme, suffix, and query string.
	redirReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/legacy/sample?p=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	redirResp, err := client.Do(redirReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, redirResp.Body)
	_ = redirResp.Body.Close()
	wantLoc := srv.URL + "/mixed/sample?p=0"
	if redirResp.StatusCode != http.StatusMovedPermanently || redirResp.Header.Get("Location") != wantLoc {
		t.Fatalf("GET /legacy/sample?p=0 = (%d, Location=%q), want (301, %q)",
			redirResp.StatusCode, redirResp.Header.Get("Location"), wantLoc)
	}

	// 3. Mixed location serves parent repository listing over HTTPS (HTTP/2 negotiated by Go TLS).
	listReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/mixed/", nil)
	if err != nil {
		t.Fatal(err)
	}
	listResp, err := client.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if listResp.StatusCode != http.StatusOK || !strings.Contains(string(body), "sample/") {
		t.Fatalf("GET /mixed/ = (%d, proto=%s, body=%q), want 200 containing sample/",
			listResp.StatusCode, listResp.Proto, string(body))
	}

	// 4. Graceful SIGTERM drain exits cleanly and records shutdown latency.
	if err := srv.StopGraceful(5 * time.Second); err != nil {
		t.Fatalf("StopGraceful: %v", err)
	}
	snap := perf.Snapshot()
	if len(snap) < 3 {
		t.Fatalf("expected startup, request, and shutdown perf categories, got %+v", snap)
	}
}
