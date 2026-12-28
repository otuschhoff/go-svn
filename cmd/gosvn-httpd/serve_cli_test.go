package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/repos"
)

func generateTestTLSPair(t *testing.T, dir string) (string, string, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err = os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath, certPEM
}

func TestRunCLIFlagsUsageExitCodesAndSanitizedStderr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repoPath := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), repoPath, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args []string, stdout, stderr *bytes.Buffer) int {
		o, h, code, ok := prepareCLI(args, stdout, stderr)
		if !ok {
			return code
		}
		return servePrepared(t.Context(), o, h, stderr)
	}

	// --help and -h print usage to stdout and exit 0.
	for _, helpFlag := range []string{"--help", "-h"} {
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{helpFlag}, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%s) = %d, want %d; stderr=%q", helpFlag, code, exitOK, stderr.String())
		}
		if !strings.Contains(stdout.String(), "usage: gosvn-httpd") || stderr.Len() != 0 {
			t.Fatalf("run(%s) stdout=%q stderr=%q", helpFlag, stdout.String(), stderr.String())
		}
	}

	// --version prints version to stdout and exits 0.
	{
		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"--version"}, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(--version) = %d, want %d", code, exitOK)
		}
		if !strings.HasPrefix(stdout.String(), "gosvn-httpd, version ") || stderr.Len() != 0 {
			t.Fatalf("run(--version) stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	}

	// Usage / validation failures return exitUsage (2) and sanitize control bytes.
	usageCases := []struct {
		name string
		args []string
		want string
	}{
		{"no mounts", nil, "specify exactly one of --parent-path and --root-path"},
		{"both root and parent", []string{"--root-path", repoPath, "--parent-path", dir}, "specify exactly one of --parent-path and --root-path"},
		{"unexpected positional arg", []string{"--root-path", repoPath, "extra-arg"}, "unexpected argument"},
		{"unknown flag", []string{"--unknown-flag"}, "flag provided but not defined"},
		{"require-user without password-file", []string{"--root-path", repoPath, "--require-user"}, "--require-user needs --password-file"},
		{"tls-cert without tls-key", []string{"--root-path", repoPath, "--tls-cert", "c.pem"}, "specify both --tls-cert and --tls-key"},
		{"tls-key without tls-cert", []string{"--root-path", repoPath, "--tls-key", "k.pem"}, "specify both --tls-cert and --tls-key"},
		{"empty listen", []string{"--root-path", repoPath, "--listen", "   "}, "--listen must not be empty"},
		{"empty password-file", []string{"--root-path", repoPath, "--password-file", ""}, "--password-file must not be empty"},
		{"empty root-path", []string{"--root-path", "  "}, "--root-path must not be empty"},
		{"negative concurrency", []string{"--root-path", repoPath, "--max-concurrent-requests", "-1"}, "must not be negative"},
		{"negative read-timeout", []string{"--root-path", repoPath, "--read-timeout", "-1s"}, "must not be negative"},
		{"negative write-timeout", []string{"--root-path", repoPath, "--write-timeout", "-1s"}, "must not be negative"},
		{"max-request-size overflow", []string{"--root-path", repoPath, "--max-request-size", "8796093022208"}, "--max-request-size out of range"},
		{"control char injection in flag name", []string{"--bad\x1b[31m\nforged"}, "bad?[31m?forged"},
	}
	for _, tc := range usageCases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCLI(tc.args, &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("code = %d, want %d; stderr=%q", code, exitUsage, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) || !strings.Contains(stderr.String(), usageHint) {
				t.Fatalf("stderr = %q, want substring %q and usageHint", stderr.String(), tc.want)
			}
			if strings.ContainsAny(stderr.String(), "\x1b\r") {
				t.Fatalf("stderr leaked raw control byte: %q", stderr.String())
			}
		})
	}

	// Runtime errors (missing password file, directory as TLS cert, invalid location) return exitError (1).
	for _, rtArgs := range [][]string{
		{"--root-path", repoPath, "--password-file", filepath.Join(dir, "missing-htpasswd")},
		{"--root-path", repoPath, "--tls-cert", dir, "--tls-key", dir},
	} {
		var stdout, stderr bytes.Buffer
		if code := runCLI(rtArgs, &stdout, &stderr); code != exitError {
			t.Fatalf("run(%v) = %d, want %d; stderr=%q", rtArgs, code, exitError, stderr.String())
		}
	}

	// Nil writers and nil servePrepared guards never panic.
	if _, _, code, ok := prepareCLI([]string{"--version"}, nil, nil); ok || code != exitOK {
		t.Fatalf("prepareCLI(--version, nil, nil) = (%v, %d), want (false, 0)", ok, code)
	}
	if code := servePrepared(nil, nil, nil, nil); code != exitError { //nolint:staticcheck // intentionally testing nil context and options guards
		t.Fatalf("servePrepared(nil, nil, nil, nil) = %d, want %d", code, exitError)
	}
}

func TestTLS12EnforcementAndEndToEndServe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repoPath := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), repoPath, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath, certPEM := generateTestTLSPair(t, dir)
	otherCertPath, otherKeyPath, _ := generateTestTLSPair(t, t.TempDir())

	// Mismatched cert and key fail upfront before binding a listener.
	if _, err := loadTLSConfig(certPath, otherKeyPath); err == nil {
		t.Fatal("expected mismatched TLS cert/key to fail")
	}
	if _, err := loadTLSConfig(otherCertPath, dir); err == nil {
		t.Fatal("expected directory TLS key to fail")
	}

	tlsCfg, err := loadTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if tlsCfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS MinVersion = %#x, want TLS 1.2 (%#x)", tlsCfg.MinVersion, tls.VersionTLS12)
	}

	// Verify live TLS 1.2 succeeds and TLS 1.1 is rejected at handshake.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opts := options{
		listen:  ln.Addr().String(),
		tlsCert: certPath,
		tlsKey:  keyPath,
	}
	opts.base.RootPath = repoPath
	h, err := opts.handler()
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	var errLog bytes.Buffer
	srv, err := opts.newHTTPServer(recoverMiddleware(newSanitizedLogger(&errLog), h), &errLog)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runServer(ctx, srv, func() error {
			return srv.ServeTLS(ln, "", "")
		})
	}()

	stopServer := func() {
		cancel()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("TLS server shutdown: %v", serveErr)
		}
	}

	// TLS 1.1 client must fail handshake.
	tls11Conn, dialErr := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // self-signed test certificate on loopback
		MinVersion:         tls.VersionTLS10,
		MaxVersion:         tls.VersionTLS11,
	})
	if dialErr == nil {
		_ = tls11Conn.Close()
		stopServer()
		t.Fatal("TLS 1.1 handshake unexpectedly succeeded")
	}

	// TLS 1.2+ client succeeds on OPTIONS against the mounted repository.
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, "https://"+ln.Addr().String()+"/", strings.NewReader(`<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`))
	if err != nil {
		stopServer()
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := client.Do(req)
	if err != nil {
		stopServer()
		t.Fatalf("TLS 1.2 OPTIONS failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("SVN-Youngest-Rev") != "0" {
		stopServer()
		t.Fatalf("TLS 1.2 OPTIONS status=%d headers=%v", resp.StatusCode, resp.Header)
	}

	stopServer()
}

func TestRunServerDoesNotLeakGoroutineOnListenError(t *testing.T) {
	// Do not run in parallel: measures process goroutine delta around failed listen.
	var nilOpts *options
	if err := nilOpts.checkServer(); err == nil {
		t.Fatal("expected nil options error")
	}
	if err := runServer(nil, nil, nil); err == nil { //nolint:staticcheck // intentionally testing nil guards
		t.Fatal("expected nil server/listen error")
	}

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	before := runtime.NumGoroutine()

	// Uncanceled background context: previously each failed listen leaked 1 goroutine forever.
	longLivedCtx := t.Context()
	srv := &http.Server{ReadHeaderTimeout: readHeaderTimeout}
	listenErr := errors.New("bind: address already in use")
	for range 32 {
		err := runServer(longLivedCtx, srv, func() error { return listenErr })
		if !errors.Is(err, listenErr) {
			t.Fatalf("runServer error = %v, want %v", err, listenErr)
		}
	}

	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutine leak after 32 failed runServer calls: before=%d after=%d", before, after)
	}
}

func TestLimitConcurrencyAndRecoverMiddleware(t *testing.T) {
	t.Parallel()

	// Nil and non-positive limit guards.
	if got := limitConcurrency(0, nil); got == nil {
		t.Fatal("limitConcurrency(0, nil) returned nil")
	}
	noop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, lim := range []int{0, -3} {
		rec := httptest.NewRecorder()
		limitConcurrency(lim, noop).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("limitConcurrency(%d) status = %d, want 204", lim, rec.Code)
		}
	}

	// Active concurrency cap sheds excess requests with 503 and rejects already-canceled contexts.
	entered := make(chan struct{})
	release := make(chan struct{})
	limited := limitConcurrency(1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	wg.Go(func() {
		w1 := httptest.NewRecorder()
		limited.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/", nil))
		if w1.Code != http.StatusOK {
			t.Errorf("in-flight slot status = %d, want 200", w1.Code)
		}
	})
	<-entered

	w2 := httptest.NewRecorder()
	limited.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/", nil))
	if w2.Code != http.StatusServiceUnavailable {
		t.Fatalf("overflow request status = %d, want 503", w2.Code)
	}
	close(release)
	wg.Wait()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	wCanceled := httptest.NewRecorder()
	limited.ServeHTTP(wCanceled, httptest.NewRequestWithContext(canceledCtx, http.MethodGet, "/", nil))
	if wCanceled.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled request status = %d, want 503", wCanceled.Code)
	}

	// Outer recoverMiddleware converts uncommitted panics into 500 without leaking
	// panic secrets, re-panics http.ErrAbortHandler, and aborts committed panics.
	const panicSecret = "super-s3cr3t-panic-payload"
	var logBuf bytes.Buffer
	logger := newSanitizedLogger(&logBuf)

	uncommitted := recoverMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"stale"`)
		panic(panicSecret)
	}))
	wPanic := httptest.NewRecorder()
	uncommitted.ServeHTTP(wPanic, httptest.NewRequest(http.MethodGet, "/", nil))
	if wPanic.Code != http.StatusInternalServerError || wPanic.Header().Get("ETag") != "" {
		t.Fatalf("uncommitted panic = (%d, %v), want 500 without ETag", wPanic.Code, wPanic.Header())
	}
	if strings.Contains(wPanic.Body.String(), panicSecret) || strings.Contains(logBuf.String(), panicSecret) {
		t.Fatalf("panic secret leaked in response or log: body=%q log=%q", wPanic.Body.String(), logBuf.String())
	}

	// Committed response panic and explicit http.ErrAbortHandler both re-raise ErrAbortHandler.
	for _, fn := range []http.HandlerFunc{
		func(_ http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) },
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			panic(panicSecret)
		},
	} {
		func() {
			defer func() {
				rec := recover()
				err, ok := rec.(error)
				if !ok || !errors.Is(err, http.ErrAbortHandler) {
					t.Fatalf("recovered = %v, want http.ErrAbortHandler", rec)
				}
			}()
			recoverMiddleware(logger, fn).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		}()
	}
}

type failingResponseWriter struct {
	http.ResponseWriter
	n   int
	err error
}

func (f failingResponseWriter) Write([]byte) (int, error) { return f.n, f.err }

func TestPanicCommitTrackerWritePassesErrorDirectly(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("broken pipe")
	var gotN int
	var gotErr error
	handler := recoverMiddleware(newSanitizedLogger(nil), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gotN, gotErr = w.Write([]byte("hello"))
	}))
	handler.ServeHTTP(failingResponseWriter{ResponseWriter: httptest.NewRecorder(), n: 2, err: sentinel}, httptest.NewRequest(http.MethodGet, "/", nil))
	if gotN != 2 || gotErr != sentinel { //nolint:errorlint // intentionally assert exact unwrapped error identity
		t.Fatalf("Write() = (%d, %v), want (2, exact sentinel %v)", gotN, gotErr, sentinel)
	}
}
