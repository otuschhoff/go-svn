package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/server/userdb"
)

const (
	maxFuzzWireBodyBytes   = 32 << 10
	maxFuzzConfigFileBytes = 8 << 10
	fuzzTxnSweepMask       = 0xff // Sweep uncommitted FSFS transactions every 256 fuzz iterations.
	maxFuzzPerfSamples     = 8192
)

type daemonFuzzPerf struct {
	name      string
	startedAt time.Time
	execs     atomic.Int64
	mu        sync.Mutex
	samplesNs []int64
}

func newDaemonFuzzPerf(name string) *daemonFuzzPerf {
	return &daemonFuzzPerf{name: name, startedAt: time.Now()}
}

func (p *daemonFuzzPerf) record(d time.Duration) int64 {
	n := p.execs.Add(1)
	ns := max(int64(0), d.Nanoseconds())
	p.mu.Lock()
	if len(p.samplesNs) < maxFuzzPerfSamples {
		p.samplesNs = append(p.samplesNs, ns)
	}
	p.mu.Unlock()
	return n
}

func (p *daemonFuzzPerf) registerCleanup(f *testing.F) {
	f.Cleanup(func() {
		total := p.execs.Load()
		if total == 0 {
			return
		}
		elapsed := time.Since(p.startedAt)
		p.mu.Lock()
		sorted := slices.Clone(p.samplesNs)
		p.mu.Unlock()
		slices.Sort(sorted)
		var p50, p95 time.Duration
		if len(sorted) > 0 {
			p50 = time.Duration(sorted[(50*len(sorted)+99)/100-1])
			p95 = time.Duration(sorted[min((95*len(sorted)+99)/100-1, len(sorted)-1)])
		}
		var rate float64
		if elapsed > 0 {
			rate = float64(total) / elapsed.Seconds()
		}
		f.Logf("fuzz perf [%s]: execs=%d wall=%s rate=%.1f execs/s p50=%s p95=%s",
			p.name, total, elapsed.Round(time.Millisecond), rate, p50, p95)
	})
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLogBuffer) Drain() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.buf.String()
	l.buf.Reset()
	return s
}

func setupDaemonFuzzStack(tb testing.TB) (http.Handler, string, *lockedLogBuffer) {
	tb.Helper()
	ctx := tb.Context()
	workDir := tb.TempDir()
	parentDir := filepath.Join(workDir, "repos")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	repoDir := filepath.Join(parentDir, "basic")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		tb.Fatal(err)
	}
	dumpBytes, err := os.ReadFile("../../testdata/repos/basic.dump")
	if err != nil {
		_ = repo.Close()
		tb.Fatal(err)
	}
	if loadErr := repo.Load(ctx, bytes.NewReader(dumpBytes), repos.LoadOptions{}); loadErr != nil {
		_ = repo.Close()
		tb.Fatal(loadErr)
	}
	if closeErr := repo.Close(); closeErr != nil {
		tb.Fatal(closeErr)
	}

	const fixtureSHA1Digest = "{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=" // "password"
	passwdPath := filepath.Join(workDir, "passwd")
	passwdData := "alice:" + fixtureSHA1Digest + "\nALICE:" + fixtureSHA1Digest + "\nbob:" + fixtureSHA1Digest + "\n"
	if err = os.WriteFile(passwdPath, []byte(passwdData), 0o600); err != nil {
		tb.Fatal(err)
	}
	groupsPath := filepath.Join(workDir, "groups")
	if err = os.WriteFile(groupsPath, []byte("readers: bob\n"), 0o600); err != nil {
		tb.Fatal(err)
	}
	authzPath := filepath.Join(workDir, "authz")
	// Keep write access restricted so 10m scheduled fuzzing exercises all auth,
	// routing, XML/skel, and DAV read/error code paths without unbounded disk growth.
	authzData := "[/]\n$anonymous = r\nalice = r\n[/tags]\n* =\nalice = r\n"
	if err = os.WriteFile(authzPath, []byte(authzData), 0o600); err != nil {
		tb.Fatal(err)
	}

	locCfg := map[string]any{
		"Locations": []location{
			{Prefix: "/anon", Parent: parentDir, Mode: modeAnonymous, ListParentPath: true},
			{Prefix: "/mixed", Parent: parentDir, Mode: modeMixed, ListParentPath: true},
			{Prefix: "/user", Parent: parentDir, Mode: modeUser, ListParentPath: true},
			{Prefix: "/lower", Parent: parentDir, Mode: modeUser, Lowercase: true},
			{Prefix: "/anonoff", Parent: parentDir, Mode: modeAnonymousOff},
			{Prefix: "/group", Parent: parentDir, Mode: modeGroup, GroupFile: groupsPath, Group: "readers"},
			{Prefix: "/any", Parent: parentDir, Mode: modeAny, Header: "ALLOW", Value: "1"},
			{Prefix: "/all", Parent: parentDir, Mode: modeAll, Header: "ALLOW", Value: "1"},
			{Prefix: "/ddt", Parent: parentDir, Mode: modeUser, DenyRecursiveRoot: true},
			{Prefix: "/plain", Mode: modePlain},
		},
		"Redirects": []redirect{
			{From: "/old-301/", To: "/mixed/", Status: http.StatusMovedPermanently},
			{From: "/old-302/", To: "/svn/", Status: http.StatusFound},
			{From: "/old-307/", To: "/user/", Status: http.StatusTemporaryRedirect},
			{From: "/old-308/", To: "/anon/", Status: http.StatusPermanentRedirect},
		},
	}
	rawLoc, err := json.Marshal(locCfg)
	if err != nil {
		tb.Fatal(err)
	}
	locPath := filepath.Join(workDir, "locations.json")
	if err = os.WriteFile(locPath, rawLoc, 0o600); err != nil {
		tb.Fatal(err)
	}

	var stdout bytes.Buffer
	stderrLog := &lockedLogBuffer{}
	_, handler, code, ok := prepareCLI([]string{
		"--listen", "127.0.0.1:0",
		"--parent-path", parentDir,
		"--mount-path", "/svn",
		"--locations", locPath,
		"--password-file", passwdPath,
		"--authz-file", authzPath,
		"--max-request-size", "1",
		"--max-concurrent-requests", "8",
	}, &stdout, stderrLog)
	if !ok || code != 0 {
		tb.Fatalf("prepareCLI failed: code=%d stderr=%s", code, stderrLog.Drain())
	}
	return handler, repoDir, stderrLog
}

func sweepEphemeralRepoDirs(repoDir string) {
	for _, sub := range []string{
		filepath.Join(repoDir, "db", "transactions"),
		filepath.Join(repoDir, "db", "txn-protorevs"),
		filepath.Join(repoDir, "dav", "activities.d"),
	} {
		entries, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			_ = os.RemoveAll(filepath.Join(sub, ent.Name()))
		}
	}
}

// FuzzHTTPDDaemonWire fuzzes the complete gosvn-httpd HTTP middleware stack
// (redirects -> ServeMux -> Basic auth / <LimitExcept> / unauthorizedBodyAdapter
// -> multi-location policies -> concurrency limiter -> panic recovery -> dav.Handler)
// and enforces strict HTTP/WebDAV/security invariants alongside throughput/latency telemetry.
func FuzzHTTPDDaemonWire(f *testing.F) {
	handler, repoDir, stderrLog := setupDaemonFuzzStack(f)
	perf := newDaemonFuzzPerf("FuzzHTTPDDaemonWire")
	perf.registerCleanup(f)

	// Persistent HTTP server used for HEAD inputs so net/http's real wire
	// framing suppresses handler-written bodies (e.g. http.NotFound on /plain)
	// rather than tripping false failures on ResponseRecorder bytes.
	headSrv := httptest.NewServer(handler)
	f.Cleanup(headSrv.Close)
	headClient := headSrv.Client()
	headClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	f.Add("OPTIONS", "/svn/basic", "example.org:8080", "Basic YWxpY2U6cGFzc3dvcmQ=", "", "", []byte(`<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`))
	f.Add("GET", "/svn/basic/tags/", "example.org", "", "", "", []byte{})
	f.Add("HEAD", "/svn/basic/tags/", "example.org", "", "", "", []byte{})
	f.Add("HEAD", "/plain", "example.org", "", "", "", []byte{})
	f.Add("GET", "/mixed/basic/trunk/README.txt", "[::1]:8080", "", "", "", []byte{})
	f.Add("GET", "/group/basic/tags/", "example.org", "Basic Ym9iOnBhc3N3b3Jk", "", "", []byte{})
	f.Add("GET", "/any/basic/trunk/README.txt", "example.org", "", "1", "", []byte{})
	f.Add("GET", "/all/basic/trunk/README.txt", "example.org", "Basic YWxpY2U6cGFzc3dvcmQ=", "1", "", []byte{})
	f.Add("OPTIONS", "/plain", "example.org", "", "", "", []byte{})
	f.Add("GET", "/old-301/basic/trunk?p=2", "example.org", "", "", "", []byte{})
	f.Add("GET", "/old-302/basic%2ftrunk", "example.org", "", "", "", []byte{})
	f.Add("GET", "/old-307/basic", "evil@example.org", "", "", "", []byte{})
	f.Add("PROPFIND", "/ddt/basic", "example.org", "Basic YWxpY2U6cGFzc3dvcmQ=", "", "infinity", []byte(`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`))
	f.Add("REPORT", "/ddt/basic/!svn/me", "example.org", "Basic YWxpY2U6cGFzc3dvcmQ=", "", "infinity", []byte(`<S:update-report xmlns:S="svn:"><S:src-path>/ddt/basic</S:src-path><S:depth>infinity</S:depth><S:entry rev="4"/></S:update-report>`))
	f.Add("POST", "/svn/basic/!svn/me", "example.org", "", "", "", []byte(`( create-txn )`))
	f.Add("MKACTIVITY", "/svn/basic/!svn/act/1", "example.org", "Basic YmFkOmNyZWQ=", "", "", []byte{})

	f.Fuzz(func(t *testing.T, method, rawTarget, hostHdr, authHdr, allowHdr, depthHdr string, body []byte) {
		if method == "" || !isFuzzValidToken(method) {
			method = http.MethodGet
		}
		if len(body) > maxFuzzWireBodyBytes {
			body = body[:maxFuzzWireBodyBytes]
		}
		baseOrigin := "http://fuzz.local"
		if method == http.MethodHead {
			baseOrigin = headSrv.URL
		}
		req, ok := buildFuzzDaemonRequest(t, baseOrigin, method, rawTarget, hostHdr, authHdr, allowHdr, depthHdr, body)
		if !ok {
			return
		}

		t0 := time.Now()
		var status int
		var hdr http.Header
		var respBody []byte
		if method == http.MethodHead {
			resp, doErr := headClient.Do(req)
			if doErr != nil {
				// Always inspect captured daemon logs first so a server-side
				// post-WriteHeader panic that aborts the connection (EOF) is
				// caught instead of being mistaken for a client serialization error.
				assertDaemonFuzzLogs(t, method, rawTarget, stderrLog.Drain())
				return
			}
			var readErr error
			respBody, readErr = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				t.Fatalf("HEAD %q wire body read failed: %v", rawTarget, readErr)
			}
			status, hdr = resp.StatusCode, resp.Header
		} else {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			status, hdr, respBody = rec.Code, rec.Header(), rec.Body.Bytes()
		}
		iter := perf.record(time.Since(t0))
		if iter&fuzzTxnSweepMask == 0 {
			sweepEphemeralRepoDirs(repoDir)
		}

		assertDaemonFuzzInvariants(t, method, rawTarget, status, hdr, respBody, stderrLog.Drain())
	})
}

func isFuzzValidToken(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := range len(s) {
		if !isHTTPTokenChar(s[i]) {
			return false
		}
	}
	return true
}

func buildFuzzDaemonRequest(t *testing.T, baseOrigin, method, rawTarget, hostHdr, authHdr, allowHdr, depthHdr string, body []byte) (*http.Request, bool) {
	if !strings.HasPrefix(rawTarget, "/") {
		rawTarget = "/" + rawTarget
	}
	if strings.ContainsAny(rawTarget, " \t\r\n\x00") {
		u := &url.URL{Path: rawTarget}
		rawTarget = u.EscapedPath()
	}
	req, err := http.NewRequestWithContext(t.Context(), method, baseOrigin+rawTarget, bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	if hostHdr != "" {
		req.Host = hostHdr
	}
	if authHdr != "" {
		if first, second, multi := strings.Cut(authHdr, "\n"); multi {
			req.Header.Add("Authorization", strings.TrimRight(first, "\r"))
			req.Header.Add("Authorization", strings.TrimRight(second, "\r\n"))
		} else {
			req.Header.Set("Authorization", strings.TrimRight(authHdr, "\r"))
		}
	}
	if allowHdr != "" && !strings.ContainsAny(allowHdr, "\r\n\x00") {
		req.Header.Set("ALLOW", allowHdr)
	}
	if depthHdr != "" && !strings.ContainsAny(depthHdr, "\r\n\x00") {
		req.Header.Set("Depth", depthHdr)
	}
	return req, true
}

func assertDaemonFuzzLogs(t *testing.T, method, rawTarget, logs string) {
	t.Helper()
	if strings.Contains(logs, "request panic") || strings.Contains(logs, "stream panic") {
		t.Fatalf("%s %q triggered daemon panic: %s", method, rawTarget, logs)
	}
	for i := range len(logs) {
		b := logs[i]
		if (b < ' ' && b != '\n') || b == 0x7f {
			t.Fatalf("unsanitized control byte 0x%02x in daemon log: %q", b, logs)
		}
	}
	if strings.Contains(logs, "password") || strings.Contains(logs, "YWxpY2U6cGFzc3dvcmQ=") || strings.Contains(logs, "Ym9iOnBhc3N3b3Jk") {
		t.Fatalf("daemon log leaked credentials: %q", logs)
	}
}

func assertDaemonFuzzInvariants(t *testing.T, method, rawTarget string, status int, hdr http.Header, respBody []byte, logs string) {
	t.Helper()
	// Invariant 1 & 6: Never panic, never emit control bytes, and never leak credentials.
	assertDaemonFuzzLogs(t, method, rawTarget, logs)
	// Invariant 2: Never emit 500 Internal Server Error.
	if status == http.StatusInternalServerError {
		t.Fatalf("%s %q returned 500: %s", method, rawTarget, string(respBody))
	}
	// Invariant 3: HEAD responses must carry an empty body on the wire.
	if method == http.MethodHead && len(respBody) != 0 {
		t.Fatalf("HEAD %q returned %d-byte body (status=%d): %q", rawTarget, len(respBody), status, string(respBody))
	}
	// Invariant 4: 401 responses must advertise WWW-Authenticate and never leak a 403 body.
	if status == http.StatusUnauthorized {
		if hdr.Get("WWW-Authenticate") == "" {
			t.Fatalf("%s %q returned 401 without WWW-Authenticate header", method, rawTarget)
		}
		if bytes.Contains(respBody, []byte("403 Forbidden")) {
			t.Fatalf("%s %q returned 401 with mismatched 403 HTML body: %q", method, rawTarget, string(respBody))
		}
	}
	// Invariant 5: Redirects must never emit protocol-relative // or unparseable Location URLs.
	if status >= 300 && status < 400 && status != http.StatusNotModified {
		loc := hdr.Get("Location")
		if loc == "" || strings.HasPrefix(loc, "//") {
			t.Fatalf("%s %q status=%d unsafe Location=%q", method, rawTarget, status, loc)
		}
		if _, err := url.Parse(loc); err != nil {
			t.Fatalf("%s %q status=%d invalid Location=%q: %v", method, rawTarget, status, loc, err)
		}
	}
}

const (
	fuzzRepoPlaceholder  = "__REPOS__"
	fuzzGroupPlaceholder = "__GROUPS__"
)

// FuzzHTTPDConfigAndAuthFiles fuzzes Apache AuthGroupFile documents, htpasswd
// entries, and --locations JSON files alongside live request evaluation to
// verify bounded parsing and zero panics on arbitrary operator/wire inputs.
func FuzzHTTPDConfigAndAuthFiles(f *testing.F) {
	scratchDir := f.TempDir()
	repoParent := filepath.Join(scratchDir, "repos")
	if err := os.MkdirAll(repoParent, 0o755); err != nil {
		f.Fatal(err)
	}
	if repo, err := repos.Create(f.Context(), filepath.Join(repoParent, "r"), repos.CreateOptions{}); err != nil {
		f.Fatal(err)
	} else {
		_ = repo.Close()
	}
	authzFile := filepath.Join(scratchDir, "authz")
	if err := os.WriteFile(authzFile, []byte("[/]\n* = r\n"), 0o600); err != nil {
		f.Fatal(err)
	}
	groupPath := filepath.Join(scratchDir, "groups")
	locPath := filepath.Join(scratchDir, "locations.json")

	perf := newDaemonFuzzPerf("FuzzHTTPDConfigAndAuthFiles")
	perf.registerCleanup(f)

	// Use portable placeholders in corpus entries and resolve them to each
	// worker's local fixture paths inside the callback.
	f.Add(
		[]byte(`{"Locations":[{"Prefix":"/pub","Parent":"`+fuzzRepoPlaceholder+`","Mode":"mixed"},{"Prefix":"/grp","Parent":"`+fuzzRepoPlaceholder+`","Mode":"group","GroupFile":"`+fuzzGroupPlaceholder+`","Group":"devs"}],"Redirects":[{"From":"/old/","To":"/pub/","Status":301}]}`),
		[]byte("# group file\ndevs: \"alice\" \\\n  'bob'\n"),
		[]byte("alice:{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\nbob:$apr1$salt1234$k8N2yX1qO4mR9zP0vB5cD/\n"),
		"alice", "password", "/grp/r",
	)
	f.Add(
		[]byte(`{"Locations":[{"Prefix":"/plain","Mode":"plain"}]}`),
		[]byte("empty:\n\\\n"),
		[]byte(":bad\x00line\n"),
		"", "", "/plain",
	)

	pSlash := filepath.ToSlash(repoParent)
	gSlash := filepath.ToSlash(groupPath)
	logBuf := &lockedLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))

	f.Fuzz(func(t *testing.T, locJSON, groupBytes, htpasswdBytes []byte, user, pass, reqPath string) {
		if len(locJSON) > maxFuzzConfigFileBytes {
			locJSON = locJSON[:maxFuzzConfigFileBytes]
		}
		if len(groupBytes) > maxFuzzConfigFileBytes {
			groupBytes = groupBytes[:maxFuzzConfigFileBytes]
		}
		if len(htpasswdBytes) > maxFuzzConfigFileBytes {
			htpasswdBytes = htpasswdBytes[:maxFuzzConfigFileBytes]
		}
		// Reject high-cost bcrypt hashes ($2a$31$...) synthesized by the fuzzer so
		// single executions never burn seconds of CPU inside x/crypto/bcrypt.
		if hasHighCostBcrypt(htpasswdBytes) {
			return
		}

		t0 := time.Now()
		defer func() { perf.record(time.Since(t0)) }()

		// 1. Apache AuthGroupFile parser invariants.
		parsedGroups, cost, gErr := parseApacheGroupBytes(groupBytes)
		if bytes.IndexByte(groupBytes, 0) >= 0 && gErr == nil {
			t.Fatal("parseApacheGroupBytes accepted NUL byte")
		}
		if gErr == nil && cost < 0 {
			t.Fatalf("negative group cache cost: %d", cost)
		}
		_ = parsedGroups

		// 2. htpasswd verifier invariants.
		verify := userdb.HTPasswdFile(string(htpasswdBytes))
		_ = wrapSafeVerifier(verify)(user, pass)

		// 3. --locations JSON + live request dispatch when configuration is valid.
		resolvedLocJSON := bytes.ReplaceAll(locJSON, []byte(fuzzRepoPlaceholder), []byte(pSlash))
		resolvedLocJSON = bytes.ReplaceAll(resolvedLocJSON, []byte(fuzzGroupPlaceholder), []byte(gSlash))
		if err := os.WriteFile(groupPath, groupBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(locPath, resolvedLocJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		seen := make(map[string]struct{})
		mount := func(prefix string, next http.Handler) error {
			return mountUniquePrefix(mux, seen, prefix, next)
		}
		h, err := configureWithVerifier(locPath, dav.Handler{AuthzFile: authzFile, MaxRequestSize: maxFuzzWireBodyBytes, Logger: logger}, string(htpasswdBytes), verify, mount, mux)
		if err != nil {
			return
		}
		if !strings.HasPrefix(reqPath, "/") || strings.ContainsAny(reqPath, " \t\r\n\x00") {
			reqPath = "/plain"
		}
		u := &url.URL{Path: reqPath}
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodOptions, "http://fuzz.local"+u.EscapedPath(), nil)
		if reqErr != nil {
			return
		}
		if user != "" && !strings.ContainsAny(user+pass, "\r\n\x00") {
			req.SetBasicAuth(user, pass)
		}
		rec := httptest.NewRecorder()
		recoverMiddleware(logger, h).ServeHTTP(rec, req)
		logs := logBuf.Drain()
		if strings.Contains(logs, "request panic") || strings.Contains(logs, "stream panic") {
			t.Fatalf("config fuzz dispatch triggered recovered panic: %s", logs)
		}
		if rec.Code == http.StatusInternalServerError {
			t.Fatalf("config fuzz dispatch returned 500: body=%q logs=%q", rec.Body.String(), logs)
		}
	})
}

func hasHighCostBcrypt(data []byte) bool {
	for i := 0; i+6 <= len(data); i++ {
		if data[i] != '$' || data[i+1] != '2' {
			continue
		}
		// Match $2$<dd>$ or $2x$<dd>$ and reject cost > 06 during fuzzing.
		costIdx := -1
		if data[i+2] == '$' && i+5 < len(data) && data[i+5] == '$' {
			costIdx = i + 3
		} else if i+6 < len(data) && data[i+3] == '$' && data[i+6] == '$' {
			costIdx = i + 4
		}
		if costIdx >= 0 {
			c0, c1 := data[costIdx], data[costIdx+1]
			if c0 < '0' || c0 > '9' || c1 < '0' || c1 > '9' {
				continue
			}
			if (int(c0-'0')*10 + int(c1-'0')) > 6 {
				return true
			}
		}
	}
	return false
}
