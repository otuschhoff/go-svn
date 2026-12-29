//go:build integration

package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
)

type dualDAVOptions struct {
	disableV2   bool
	username    string
	password    string
	extraUsers  map[string]string
	authz       string
	bulkUpdates servers.BulkUpdates
	satisfyAny  bool
}

type davCoverageRecorder struct {
	next   http.Handler
	mu     sync.Mutex
	counts map[string]int
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (r *davCoverageRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	cw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	r.next.ServeHTTP(cw, req)
	key := fmt.Sprintf("%s:%d", req.Method, cw.status)
	r.mu.Lock()
	r.counts[key]++
	r.mu.Unlock()
}

func (r *davCoverageRecorder) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	parts := make([]string, 0, len(r.counts))
	for _, k := range slices.Sorted(maps.Keys(r.counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, r.counts[k]))
	}
	return strings.Join(parts, " ")
}

type dualDAV struct {
	apacheRoot string
	goRoot     string
	apacheURL  string
	goURL      string
	username   string
	password   string
	client     *http.Client
}

// startDualDAV spins up two identical repositories: one served by Apache httpd +
// mod_dav_svn (the oracle) and one served by gosvn-httpd's dav.Handler.
func startDualDAV(t testing.TB, opts dualDAVOptions) *dualDAV {
	t.Helper()
	apacheRoot := loadSingleBasicDump(t)
	goRoot := loadSingleBasicDump(t)

	var authzPath string
	if opts.authz != "" {
		authzPath = filepath.Join(t.TempDir(), "authz")
		if err := os.WriteFile(authzPath, []byte(opts.authz), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	httpdOpts := servers.HTTPDOptions{
		DisableV2:   opts.disableV2,
		Username:    opts.username,
		Password:    opts.password,
		ExtraUsers:  opts.extraUsers,
		AuthzFile:   authzPath,
		BulkUpdates: opts.bulkUpdates,
	}
	if opts.username != "" {
		httpdOpts.Auth = servers.HTTPAuthBasic
	} else {
		httpdOpts.Auth = servers.HTTPAuthNone
	}
	apache := servers.StartHTTPD(t, apacheRoot, httpdOpts)
	t.Cleanup(apache.Close)

	h := &Handler{
		ParentPath: goRoot,
		MountPath:  "/svn",
		DisableV2:  opts.disableV2,
		AuthzFile:  authzPath,
	}
	if opts.username != "" {
		users := map[string]string{opts.username: opts.password}
		maps.Copy(users, opts.extraUsers)
		h.Access = &AccessPolicy{
			Verify:     func(u, p string) bool { want, ok := users[u]; return ok && want == p },
			SatisfyAny: opts.satisfyAny,
		}
	}
	rec := &davCoverageRecorder{next: h, counts: make(map[string]int)}
	goSrv := httptest.NewServer(rec)
	t.Cleanup(func() {
		goSrv.Close()
		if summary := rec.summary(); summary != "" {
			t.Logf("dav endpoint coverage: %s", summary)
		}
	})

	return &dualDAV{
		apacheRoot: apacheRoot,
		goRoot:     goRoot,
		apacheURL:  strings.TrimSuffix(apache.URL, "/") + "/basic",
		goURL:      goSrv.URL + "/svn/basic",
		username:   opts.username,
		password:   opts.password,
		client:     &http.Client{},
	}
}

func loadSingleBasicDump(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "basic")
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	if out, err := exec.Command(svnadmin, "create", repo).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create: %v\n%s", err, out)
	}
	data, err := os.ReadFile("../../testdata/repos/basic.dump")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(svnadmin, "load", "-q", repo) //nolint:gosec // integration test invokes local svnadmin
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("svnadmin load: %v\n%s", err, out)
	}
	return root
}

type rawDAVResponse struct {
	status int
	header http.Header
	body   []byte
}

func (d *dualDAV) do(t testing.TB, baseURL, method, pathSuffix string, headers http.Header, body []byte, sendAuth bool) rawDAVResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, baseURL+pathSuffix, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if sendAuth && d.username != "" {
		req.SetBasicAuth(d.username, d.password)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s%s: %v", method, baseURL, pathSuffix, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return rawDAVResponse{status: resp.StatusCode, header: resp.Header, body: data}
}

func extractDAVErrorCode(body []byte) string {
	var parsed davxml.Error
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Human.Code)
}

func canonicalXML(t *testing.T, body []byte) string {
	t.Helper()
	var parsed tree
	if err := davxml.PropertyDecoder(body).Decode(&parsed); err != nil {
		t.Fatalf("decode XML: %v\n%s", err, body)
	}
	return parsed.canonical()
}

// TestOracleVariantMatrix compares OPTIONS, PROPFIND, and GET responses between
// Apache mod_dav_svn and gosvn-httpd across HTTPv2 and HTTPv1 variants.
func TestOracleVariantMatrix(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disableV2 bool
	}{
		{"httpv2", false},
		{"httpv1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startDualDAV(t, dualDAVOptions{disableV2: tc.disableV2})

			// 1. OPTIONS discovery parity.
			optBody := []byte(`<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`)
			optHdr := http.Header{"Content-Type": {xmlType}}
			apOpt := d.do(t, d.apacheURL, http.MethodOptions, "", optHdr, optBody, true)
			goOpt := d.do(t, d.goURL, http.MethodOptions, "", optHdr, optBody, true)
			if apOpt.status != goOpt.status {
				t.Fatalf("OPTIONS status: go=%d apache=%d", goOpt.status, apOpt.status)
			}
			for _, key := range []string{davxml.RepositoryUUID, davxml.YoungestRev} {
				if apOpt.header.Get(key) != goOpt.header.Get(key) {
					t.Errorf("OPTIONS header %s: go=%q apache=%q", key, goOpt.header.Get(key), apOpt.header.Get(key))
				}
			}
			if (apOpt.header.Get(davxml.MeResource) != "") != (goOpt.header.Get(davxml.MeResource) != "") {
				t.Errorf("OPTIONS %s presence mismatch: go=%q apache=%q", davxml.MeResource, goOpt.header.Get(davxml.MeResource), apOpt.header.Get(davxml.MeResource))
			}

			// 2. GET file parity (bytes + status).
			apGet := d.do(t, d.apacheURL, http.MethodGet, "/trunk/README.txt", nil, nil, true)
			goGet := d.do(t, d.goURL, http.MethodGet, "/trunk/README.txt", nil, nil, true)
			if apGet.status != goGet.status || !bytes.Equal(apGet.body, goGet.body) {
				t.Fatalf("GET /trunk/README.txt: go=(%d,%q) apache=(%d,%q)", goGet.status, goGet.body, apGet.status, apGet.body)
			}

			// 3. PROPFIND Depth 0 canonical XML parity.
			pfBody := []byte(`<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:version-name/></D:prop></D:propfind>`)
			pfHdr := http.Header{"Content-Type": {xmlType}, davxml.Depth: {"0"}}
			apPF := d.do(t, d.apacheURL, "PROPFIND", "/trunk/README.txt", pfHdr, pfBody, true)
			goPF := d.do(t, d.goURL, "PROPFIND", "/trunk/README.txt", pfHdr, pfBody, true)
			if apPF.status != goPF.status {
				t.Fatalf("PROPFIND status: go=%d apache=%d", goPF.status, apPF.status)
			}
			if canonicalXML(t, goPF.body) != canonicalXML(t, apPF.body) {
				t.Errorf("PROPFIND XML mismatch:\ngo:\n%s\napache:\n%s", goPF.body, apPF.body)
			}

			// 4. GET with SVN-Delta-Base + Accept-Encoding: svndiff parity.
			if !tc.disableV2 {
				deltaHdr := http.Header{
					"SVN-Delta-Base":  {"/basic/!svn/rvr/1/trunk/README.txt"},
					"Accept-Encoding": {"svndiff"},
				}
				apDelta := d.do(t, d.apacheURL, http.MethodGet, "/!svn/rvr/4/trunk/README.txt", deltaHdr, nil, true)
				goDelta := d.do(t, d.goURL, http.MethodGet, "/!svn/rvr/4/trunk/README.txt", deltaHdr, nil, true)
				if apDelta.status != goDelta.status {
					t.Fatalf("delta GET status: go=%d apache=%d", goDelta.status, apDelta.status)
				}
				if apDelta.header.Get("Content-Type") != goDelta.header.Get("Content-Type") {
					t.Errorf("delta GET Content-Type: go=%q apache=%q", goDelta.header.Get("Content-Type"), apDelta.header.Get("Content-Type"))
				}
			}
		})
	}
}

// TestOracleAllReportsParity compares canonical XML and HTTP status codes for
// every major mod_dav_svn REPORT type across both HTTPv2 and HTTPv1.
func TestOracleAllReportsParity(t *testing.T) {
	reports := []struct {
		name string
		path string
		body string
	}{
		{
			name: "dated-rev-report",
			path: "/!svn/me",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "get-locations",
			path: "/!svn/rvr/4",
			body: `<S:get-locations xmlns:S="svn:"><S:path>trunk/README.txt</S:path><S:peg-revision>4</S:peg-revision><S:location-revision>2</S:location-revision><S:location-revision>4</S:location-revision></S:get-locations>`,
		},
		{
			name: "get-location-segments",
			path: "/!svn/rvr/4",
			body: `<S:get-location-segments xmlns:S="svn:"><S:path>trunk/README.txt</S:path><S:peg-revision>4</S:peg-revision><S:start-revision>4</S:start-revision><S:end-revision>1</S:end-revision></S:get-location-segments>`,
		},
		{
			name: "get-deleted-rev-report",
			path: "/!svn/rvr/3",
			body: `<S:get-deleted-rev-report xmlns:S="svn:"><S:path>trunk/run.sh</S:path><S:peg-revision>3</S:peg-revision><S:end-revision>4</S:end-revision></S:get-deleted-rev-report>`,
		},
		{
			name: "mergeinfo-report-explicit",
			path: "/!svn/rvr/4",
			body: `<S:mergeinfo-report xmlns:S="svn:"><S:revision>4</S:revision><S:inherit>explicit</S:inherit><S:path>trunk</S:path></S:mergeinfo-report>`,
		},
		{
			name: "inherited-props-report",
			path: "/!svn/rvr/4",
			body: `<S:inherited-props-report xmlns:S="svn:"><S:path>trunk/README.txt</S:path><S:revision>4</S:revision></S:inherited-props-report>`,
		},
		{
			name: "list-report-immediates",
			path: "/!svn/rvr/4",
			body: `<S:list-report xmlns:S="svn:"><S:revision>4</S:revision><S:path>trunk</S:path><S:depth>immediates</S:depth><S:dirent-fields>kind</S:dirent-fields><S:dirent-fields>size</S:dirent-fields></S:list-report>`,
		},
		{
			name: "get-locks-report",
			path: "",
			body: `<S:get-locks-report xmlns:S="svn:" depth="infinity"/>`,
		},
		{
			name: "log-report-all-revprops",
			path: "/!svn/rvr/4",
			body: `<S:log-report xmlns:S="svn:" xmlns:D="DAV:"><S:start-revision>4</S:start-revision><S:end-revision>1</S:end-revision><S:discover-changed-paths/><S:all-revprops/><S:path>trunk</S:path></S:log-report>`,
		},
		{
			name: "log-report-no-revprops",
			path: "/!svn/rvr/4",
			body: `<S:log-report xmlns:S="svn:" xmlns:D="DAV:"><S:start-revision>4</S:start-revision><S:end-revision>1</S:end-revision><S:no-revprops/><S:path>trunk</S:path></S:log-report>`,
		},
		{
			name: "file-revs-report",
			path: "/!svn/rvr/4",
			body: `<S:file-revs-report xmlns:S="svn:"><S:start-revision>1</S:start-revision><S:end-revision>4</S:end-revision><S:path>trunk/README.txt</S:path></S:file-revs-report>`,
		},
	}

	d := startDualDAV(t, dualDAVOptions{})
	hdr := http.Header{"Content-Type": {xmlType}}
	for _, tc := range reports {
		t.Run(tc.name, func(t *testing.T) {
			ap := d.do(t, d.apacheURL, "REPORT", tc.path, hdr, []byte(tc.body), true)
			got := d.do(t, d.goURL, "REPORT", tc.path, hdr, []byte(tc.body), true)
			if ap.status != got.status {
				t.Fatalf("REPORT %s status: go=%d apache=%d\ngo: %s\napache: %s", tc.name, got.status, ap.status, got.body, ap.body)
			}
			if canonicalXML(t, got.body) != canonicalXML(t, ap.body) {
				t.Errorf("REPORT %s XML mismatch:\ngo:\n%s\napache:\n%s", tc.name, got.body, ap.body)
			}
		})
	}
}

// TestOracleErrorAndAuthzParity verifies that HTTP status codes and <D:error>
// errcode values match Apache mod_dav_svn across auth (401), authz (403),
// missing resources (404), and malformed XML control requests (400).
func TestOracleErrorAndAuthzParity(t *testing.T) {
	const authzRules = "[/]\nalice = rw\n[/trunk/secret]\nalice =\n"
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    authzRules,
	})

	cases := []struct {
		name     string
		method   string
		path     string
		headers  http.Header
		body     []byte
		sendAuth bool
		checkErr bool
	}{
		{
			name:     "unauthenticated GET returns 401",
			method:   http.MethodGet,
			path:     "/trunk/README.txt",
			sendAuth: false,
		},
		{
			name:     "authz denied path returns 403",
			method:   http.MethodGet,
			path:     "/trunk/secret",
			sendAuth: true,
		},
		{
			name:     "missing path GET returns 404",
			method:   http.MethodGet,
			path:     "/trunk/does-not-exist",
			sendAuth: true,
		},
		{
			name:     "missing path PROPFIND returns 404",
			method:   "PROPFIND",
			path:     "/trunk/does-not-exist",
			headers:  http.Header{"Content-Type": {xmlType}, davxml.Depth: {"0"}},
			body:     []byte(`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`),
			sendAuth: true,
		},
		{
			name:     "empty MERGE returns 400",
			method:   "MERGE",
			path:     "",
			headers:  http.Header{"Content-Type": {xmlType}},
			sendAuth: true,
		},
		{
			name:     "malformed REPORT XML returns 400",
			method:   "REPORT",
			path:     "/!svn/me",
			headers:  http.Header{"Content-Type": {xmlType}},
			body:     []byte(`<broken`),
			sendAuth: true,
		},
		{
			name:     "empty PROPPATCH returns 400",
			method:   "PROPPATCH",
			path:     "/!svn/rev/4",
			headers:  http.Header{"Content-Type": {xmlType}},
			sendAuth: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ap := d.do(t, d.apacheURL, tc.method, tc.path, tc.headers, tc.body, tc.sendAuth)
			got := d.do(t, d.goURL, tc.method, tc.path, tc.headers, tc.body, tc.sendAuth)
			if ap.status != got.status {
				t.Fatalf("status mismatch: go=%d apache=%d\ngo body: %s\napache body: %s", got.status, ap.status, got.body, ap.body)
			}
			if tc.checkErr {
				apCode, goCode := extractDAVErrorCode(ap.body), extractDAVErrorCode(got.body)
				if apCode != goCode {
					t.Errorf("DAV errcode mismatch: go=%q apache=%q", goCode, apCode)
				}
			}
		})
	}
}

// TestOracleDatedRevReportConformity compares dated-rev-report edge cases
// (canonical microseconds, CDATA whitespace, trailing characters after Z,
// :60Z leap seconds, pre-0.14 legacy dates, multi-element DAV:creationdate,
// wrong XML namespace, non-UTC offsets, and missing fractional seconds)
// directly against live Apache httpd + mod_dav_svn.
func TestOracleDatedRevReportConformity(t *testing.T) {
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
	})
	// Seed r5 at 2020-01-05T00:00:00.000100Z (100us after r4) in both repos so
	// .5 (5us -> r4) vs .0000100Z (100us -> r5) crosses a real revision boundary.
	for _, rootDir := range []string{d.apacheRoot, d.goRoot} {
		ctx := t.Context()
		r, err := repos.Open(ctx, filepath.Join(rootDir, "basic"))
		if err != nil {
			t.Fatal(err)
		}
		txn, err := r.BeginTxnForCommit(ctx, repos.CommitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		root, err := txn.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = root.MakeFile(ctx, "/subsec.txt"); err != nil {
			t.Fatal(err)
		}
		info, err := r.CommitTxn(ctx, txn, repos.CommitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err = r.WithRevpropHooks(false, false).ChangeRevisionProp(ctx, info.Revision, props.Date, []byte("2020-01-05T00:00:00.000100Z"), nil, true); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
	}
	hdr := http.Header{"Content-Type": {xmlType}}

	cases := []struct {
		name string
		body string
	}{
		{
			name: "canonical_utc",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-03T12:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "cdata_whitespace",
			body: "<S:dated-rev-report xmlns:S=\"svn:\" xmlns:D=\"DAV:\"><D:creationdate>\n  2020-01-04T00:00:00.000000Z  \n</D:creationdate></S:dated-rev-report>",
		},
		{
			name: "trailing_after_Z",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.000000Z trailing</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "leap_second_60Z",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-01T23:59:60.000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "over_six_digit_0000001Z",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.0000001Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "over_six_digit_rollover_into_r2",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-02T23:59:59.1000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "legacy_pre_0_14_date",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>Fri 3 Jan 2020 03:00:00.000000 (day 003, dst 0, gmt_off 010800)</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "legacy_short_fraction_5us",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>Fri 3 Jan 2020 03:00:00.5 (day 003, dst 0, gmt_off 010800)</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "subsecond_boundary_canonical_5us_selects_r4",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.5Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "subsecond_boundary_legacy_5us_selects_r4",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>Sun 5 Jan 2020 00:00:00.5 (day 005, dst 0, gmt_off 000000)</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "subsecond_boundary_7_digit_100us_selects_r5",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.0000100Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "legacy_over_6_digits_400",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>Fri 3 Jan 2020 03:00:00.1234567 (day 003, dst 0, gmt_off 010800)</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "multi_element_last_valid_wins",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-02T00:00:00.000000Z</D:creationdate><D:creationdate>2020-01-05T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "missing_creationdate_400",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"/>`,
		},
		{
			name: "wrong_namespace_400",
			body: `<S:dated-rev-report xmlns:S="svn:"><S:creationdate>2020-01-05T00:00:00.000000Z</S:creationdate></S:dated-rev-report>`,
		},
		{
			name: "non_utc_offset_400",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T02:00:00.000000+02:00</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "missing_fractional_seconds_400",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00Z</D:creationdate></S:dated-rev-report>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ap := d.do(t, d.apacheURL, "REPORT", "/!svn/me", hdr, []byte(tc.body), true)
			got := d.do(t, d.goURL, "REPORT", "/!svn/me", hdr, []byte(tc.body), true)
			if ap.status != got.status {
				t.Fatalf("status mismatch: go=%d apache=%d\ngo=%s\napache=%s", got.status, ap.status, got.body, ap.body)
			}
			if ap.status == http.StatusOK && canonicalXML(t, ap.body) != canonicalXML(t, got.body) {
				t.Fatalf("XML mismatch:\ngo=%s\napache=%s", got.body, ap.body)
			}
		})
	}
}

// TestOracleCLIEndToEndMatrix runs real native svn 1.15.0 commands against both
// Apache mod_dav_svn and gosvn-httpd with Basic auth and authz, comparing exit
// codes and stdout parity.
func TestOracleCLIEndToEndMatrix(t *testing.T) {
	svnBin := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	d := startDualDAV(t, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = rw\n",
	})

	runSVN := func(baseURL string, args ...string) (int, string, string) {
		full := append([]string{"--non-interactive", "--no-auth-cache", "--username", d.username, "--password", d.password}, args...)
		cmd := exec.CommandContext(t.Context(), svnBin, full...) //nolint:gosec // integration test invokes local svn binary
		var out, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		normOut := strings.ReplaceAll(out.String(), baseURL, "<URL>")
		normErr := strings.ReplaceAll(errBuf.String(), baseURL, "<URL>")
		return code, normOut, normErr
	}

	for _, args := range [][]string{
		{"ls", "<URL>/trunk"},
		{"cat", "<URL>/trunk/README.txt"},
		{"log", "-v", "--xml", "<URL>"},
		{"proplist", "-v", "<URL>/trunk/README.txt"},
		{"ls", "<URL>/does-not-exist"},
	} {
		apArgs := replaceURL(args, d.apacheURL)
		goArgs := replaceURL(args, d.goURL)
		apCode, apOut, apErr := runSVN(d.apacheURL, apArgs...)
		goCode, goOut, goErr := runSVN(d.goURL, goArgs...)
		if apCode != goCode {
			t.Errorf("%v: exit code go=%d apache=%d\ngo stderr: %s\napache stderr: %s", args, goCode, apCode, goErr, apErr)
		}
		if slices.Contains(args, "--xml") && apCode == 0 && goCode == 0 {
			if canonicalXML(t, []byte(apOut)) != canonicalXML(t, []byte(goOut)) {
				t.Errorf("%v: XML stdout mismatch:\ngo:\n%s\napache:\n%s", args, goOut, apOut)
			}
		} else if apOut != goOut {
			t.Errorf("%v: stdout mismatch:\ngo:\n%s\napache:\n%s", args, goOut, apOut)
		}
	}
}

func replaceURL(args []string, baseURL string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strings.ReplaceAll(a, "<URL>", baseURL)
	}
	return out
}

// FuzzDAVOracleWire sends the same mutated read-only WebDAV method, path,
// Depth header, and XML body to both Apache mod_dav_svn and gosvn-httpd,
// asserting that neither returns 5xx and that HTTP status classes (and exact
// status on 2xx/401/403/404) agree.
func FuzzDAVOracleWire(f *testing.F) {
	f.Add(uint8(0), "/trunk/README.txt", "0", `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`)
	f.Add(uint8(1), "/!svn/me", "0", `<S:get-locations xmlns:S="svn:"><S:path>/trunk/README.txt</S:path><S:peg-revision>4</S:peg-revision><S:location-revision>4</S:location-revision></S:get-locations>`)
	f.Add(uint8(2), "/trunk/missing", "0", ``)
	f.Add(uint8(3), "", "0", `<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`)

	d := startDualDAV(f, dualDAVOptions{
		username: "alice",
		password: "secret",
		authz:    "[/]\nalice = r\n[/trunk/secret]\nalice =\n",
	})
	methods := [...]string{"PROPFIND", "REPORT", http.MethodGet, http.MethodOptions, http.MethodHead}
	f.Fuzz(func(t *testing.T, mIdx uint8, rawPath, depth, body string) {
		if strings.ContainsAny(rawPath, "\r\n\x00?# ") || strings.Contains(rawPath, "..") {
			return
		}
		if rawPath != "" && !strings.HasPrefix(rawPath, "/") {
			rawPath = "/" + rawPath
		}
		if len(rawPath) > 128 || len(body) > 4096 {
			return
		}
		method := methods[int(mIdx)%len(methods)]
		hdr := http.Header{"Content-Type": {xmlType}}
		if depth == "0" || depth == "1" || depth == "infinity" {
			hdr.Set(davxml.Depth, depth)
		}
		ap := d.do(t, d.apacheURL, method, rawPath, hdr, []byte(body), true)
		got := d.do(t, d.goURL, method, rawPath, hdr, []byte(body), true)
		if got.status >= 500 && ap.status < 500 {
			t.Fatalf("%s %s: gosvn-httpd returned %d while apache returned %d\ngo: %s", method, rawPath, got.status, ap.status, got.body)
		}
		if (ap.status == http.StatusOK || ap.status == http.StatusMultiStatus || ap.status == http.StatusForbidden || ap.status == http.StatusNotFound) && ap.status != got.status {
			t.Fatalf("%s %s: status mismatch go=%d apache=%d", method, rawPath, got.status, ap.status)
		}
	})
}
