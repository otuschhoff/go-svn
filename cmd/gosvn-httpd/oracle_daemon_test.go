package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	_ "github.com/otuschhoff/go-svn/radav"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svnsync"
)

func seedDaemonBasicRepo(t testing.TB, parentDir, name string) string {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(parentDir, name)
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	raw, err := os.ReadFile("../../testdata/repos/basic.dump")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Load(ctx, bytes.NewReader(raw), repos.LoadOptions{}); err != nil {
		t.Fatalf("repos.Load basic.dump: %v", err)
	}
	return repoDir
}

// TestDaemonWireFramingTLSHTTP2AndLimits exercises real net/http.Server TCP and
// TLS 1.2+/HTTP/2 wire behavior constructed via prepareCLI + newHTTPServer:
//   - HTTP/2 ALPN negotiation over TLS alongside HTTP/1.1 keep-alive
//   - Chunked request bodies and Expect: 100-continue on PUT/MERGE commits
//   - MaxHeaderBytes (431 Request Header Fields Too Large)
//   - --max-request-size (413 Request Entity Too Large)
//   - --max-concurrent-requests (503 Service Unavailable load shedding)
func TestDaemonWireFramingTLSHTTP2AndLimits(t *testing.T) {
	parentDir := t.TempDir()
	seedDaemonBasicRepo(t, parentDir, "basic")

	binPath := servers.BuildGosvnHTTPDBinary(t)
	perf := testutil.NewParityPerfTracker("daemon-wire-framing", "baseline", "gosvn-httpd")
	perf.AttachCleanup(t)

	workDir := t.TempDir()
	opts := servers.DaemonSuiteOptions{
		MountPrefix:   "/svn",
		MaxRequestMiB: 1,
		Users:         map[string]string{"alice": "secret"},
		AuthzContent:  "[/]\n$anonymous = r\nalice = rw\n",
	}
	artifacts, err := servers.CompileDualDaemonConfigs(
		t, t.TempDir(), parentDir, workDir, parentDir,
		"127.0.0.1:18090", "", "", nil, opts,
	)
	if err != nil {
		t.Fatal(err)
	}

	srv := servers.StartGosvnHTTPD(t, binPath, true, "/svn/basic", 10*time.Second, perf, artifacts.GoArgs...)
	t.Cleanup(srv.Close)

	// Force HTTP/2 ALPN via ForceAttemptHTTP2 on TLS 1.2+.
	h2Transport := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test certificate
	}
	h2Client := &http.Client{Transport: h2Transport}

	// 1. Verify HTTP/2 ALPN is negotiated for both bodyless OPTIONS (Allow/DAV
	// only) and <D:options><D:activity-collection-set/></D:options> (which
	// triggers version.c:get_option HTTPv2 header advertisement).
	t0 := time.Now()
	bareOptReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.URL+"/svn/basic", nil)
	if err != nil {
		t.Fatal(err)
	}
	bareOptResp, err := h2Client.Do(bareOptReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, bareOptResp.Body)
	_ = bareOptResp.Body.Close()
	if bareOptResp.StatusCode != http.StatusOK || bareOptResp.ProtoMajor != 2 || bareOptResp.Header.Get("SVN-Youngest-Rev") != "" {
		t.Fatalf("bare TLS OPTIONS = (status=%d, proto=%s, youngest=%q), want (200, HTTP/2.0, empty)",
			bareOptResp.StatusCode, bareOptResp.Proto, bareOptResp.Header.Get("SVN-Youngest-Rev"))
	}

	optBody := `<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`
	optReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.URL+"/svn/basic", strings.NewReader(optBody))
	if err != nil {
		t.Fatal(err)
	}
	optReq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	optResp, err := h2Client.Do(optReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, optResp.Body)
	_ = optResp.Body.Close()
	perf.RecordTarget("HTTPS/H2:OPTIONS", time.Since(t0), int64(len(optBody)))
	if optResp.StatusCode != http.StatusOK || optResp.ProtoMajor != 2 {
		t.Fatalf("TLS OPTIONS = (status=%d, proto=%s), want (200, HTTP/2.0)", optResp.StatusCode, optResp.Proto)
	}
	if optResp.Header.Get("SVN-Youngest-Rev") != "4" {
		t.Fatalf("SVN-Youngest-Rev = %q, want 4", optResp.Header.Get("SVN-Youngest-Rev"))
	}

	// 2. HTTP/1.1 chunked POST /!svn/me + Expect: 100-continue PUT + MERGE commit.
	h1Transport := &http.Transport{
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test certificate
		ExpectContinueTimeout: 2 * time.Second,
	}
	h1Client := &http.Client{Transport: h1Transport}

	skelStream := io.NopCloser(strings.NewReader("( create-txn-with-props ( 7 svn:log 14 chunked-commit ) )"))
	postReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/svn/basic/!svn/me", skelStream)
	if err != nil {
		t.Fatal(err)
	}
	postReq.ContentLength = -1 // Force Transfer-Encoding: chunked.
	postReq.Header.Set("Content-Type", "application/vnd.svn-skel")
	postReq.SetBasicAuth("alice", "secret")
	t0 = time.Now()
	postResp, err := h1Client.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, postResp.Body)
	_ = postResp.Body.Close()
	perf.RecordTarget("HTTPS/H1:POST-chunked", time.Since(t0), 0)
	if postResp.StatusCode != http.StatusCreated || postResp.ProtoMajor != 1 {
		t.Fatalf("chunked POST /!svn/me = (%d, %s), want (201, HTTP/1.1)", postResp.StatusCode, postResp.Proto)
	}
	txnName := postResp.Header.Get("SVN-Txn-Name")
	if txnName == "" {
		t.Fatal("missing SVN-Txn-Name header")
	}

	payload := []byte("committed via Expect: 100-continue\n")
	var got100Continue atomic.Bool
	putTraceCtx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got100Continue: func() { got100Continue.Store(true) },
	})
	putReq, err := http.NewRequestWithContext(putTraceCtx, http.MethodPut, srv.URL+"/svn/basic/!svn/txr/"+txnName+"/trunk/expect100.txt", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	putReq.Header.Set("Expect", "100-continue")
	putReq.SetBasicAuth("alice", "secret")
	t0 = time.Now()
	putResp, err := h1Client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, putResp.Body)
	_ = putResp.Body.Close()
	perf.RecordTarget("HTTPS/H1:PUT-100-continue", time.Since(t0), int64(len(payload)))
	if putResp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT with Expect: 100-continue = %d, want 201", putResp.StatusCode)
	}
	if !got100Continue.Load() {
		t.Fatal("PUT with Expect: 100-continue did not receive 100 Continue interim response")
	}

	mergeBody := `<D:merge xmlns:D="DAV:"><D:source><D:href>/svn/basic/!svn/txn/` + txnName + `</D:href></D:source></D:merge>`
	mergeReq, err := http.NewRequestWithContext(t.Context(), "MERGE", srv.URL+"/svn/basic", io.NopCloser(strings.NewReader(mergeBody)))
	if err != nil {
		t.Fatal(err)
	}
	mergeReq.ContentLength = -1
	mergeReq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	mergeReq.SetBasicAuth("alice", "secret")
	t0 = time.Now()
	mergeResp, err := h1Client.Do(mergeReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, mergeResp.Body)
	_ = mergeResp.Body.Close()
	perf.RecordTarget("HTTPS/H1:MERGE-chunked", time.Since(t0), int64(len(mergeBody)))
	if mergeResp.StatusCode != http.StatusOK {
		t.Fatalf("MERGE = %d, want 200", mergeResp.StatusCode)
	}

	// 3. Oversized request body (> 1 MiB of XML whitespace so xml.Decoder reads
	// past MaxRequestSize rather than failing at byte 0) must return 413.
	bigBody := strings.NewReader(strings.Repeat(" ", (1<<20)+1024))
	bigReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.URL+"/svn/basic", bigBody)
	if err != nil {
		t.Fatal(err)
	}
	bigResp, err := h1Client.Do(bigReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, bigResp.Body)
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", bigResp.StatusCode)
	}

	// 4. Oversized HTTP header (> defaultMaxHeaderBytes + Go's 4 KiB request-line
	// slop in net/http.Server) must be rejected with 431.
	hugeHdrReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.URL+"/svn/basic", nil)
	if err != nil {
		t.Fatal(err)
	}
	hugeHdrReq.Header.Set("X-Oversized", strings.Repeat("a", defaultMaxHeaderBytes+(16<<10)))
	hugeHdrResp, err := h1Client.Do(hugeHdrReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, hugeHdrResp.Body)
	_ = hugeHdrResp.Body.Close()
	if hugeHdrResp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header status = %d, want 431", hugeHdrResp.StatusCode)
	}
}

// TestDaemonGracefulDrainConcurrencySheddingAndNativeRA verifies two daemon-only
// operational invariants plus pure-Go radav + svnsync client interop:
//  1. Active requests are NOT canceled mid-flight when runServer's shutdown
//     context closes (BaseContext is intentionally unbound).
//  2. --max-concurrent-requests sheds excess load with 503 and recovers once
//     in-flight work completes.
//  3. Native go-svn radav + svnsync.Mirror mirror a repository end-to-end
//     through a live gosvn-httpd listener with hot-reloaded credentials.
func TestDaemonGracefulDrainConcurrencySheddingAndNativeRA(t *testing.T) {
	// Part 1: In-flight request drain & 503 concurrency shedding via prepareCLI + runServer.
	parentDir := t.TempDir()
	srcRepoDir := seedDaemonBasicRepo(t, parentDir, "basic")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	var stdout, stderr bytes.Buffer
	cliOpts, baseHandler, code, ok := prepareCLI([]string{
		"--listen", addr,
		"--parent-path", parentDir,
		"--mount-path", "/svn",
		"--max-concurrent-requests", "1",
	}, &stdout, &stderr)
	if !ok || code != 0 {
		t.Fatalf("prepareCLI failed: code=%d stderr=%s", code, stderr.String())
	}

	// Serve baseHandler directly (no extra test limiter) so the CLI-installed
	// --max-concurrent-requests=1 middleware is exercised under real contention.
	httpSrv, err := cliOpts.newHTTPServer(baseHandler, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	srvCtx, cancelSrv := context.WithCancel(t.Context())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- runServer(srvCtx, httpSrv, httpSrv.ListenAndServe)
	}()

	baseURL := "http://" + addr + "/svn/basic"
	streamClient := &http.Client{
		Transport: &http.Transport{
			ExpectContinueTimeout: 2 * time.Second,
		},
	}
	defer streamClient.CloseIdleConnections()

	waitReadyCtx, cancelReady := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelReady()
	for {
		req, reqErr := http.NewRequestWithContext(waitReadyCtx, http.MethodOptions, baseURL, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, doErr := streamClient.Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
			break
		}
		if waitReadyCtx.Err() != nil {
			t.Fatalf("server did not start: %v", doErr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// startHeldOptions opens an OPTIONS request whose XML body streams via an
	// io.Pipe with Expect: 100-continue. Go's http.Server sends 100 Continue
	// only once dav.Handler (inside prepareCLI's limitConcurrency(1)) starts
	// reading r.Body, giving a deterministic barrier that the single slot is held.
	type holdResult struct {
		status   int
		youngest string
		err      error
	}
	const optBody = `<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`
	startHeldOptions := func() (func(), <-chan holdResult) {
		pr, pw := io.Pipe()
		entered := make(chan struct{})
		var enteredOnce sync.Once
		resCh := make(chan holdResult, 1)
		go func() {
			traceCtx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got100Continue: func() { enteredOnce.Do(func() { close(entered) }) },
			})
			req, reqErr := http.NewRequestWithContext(traceCtx, http.MethodOptions, baseURL, pr)
			if reqErr != nil {
				resCh <- holdResult{err: reqErr}
				return
			}
			req.ContentLength = int64(len(optBody))
			req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
			req.Header.Set("Expect", "100-continue")
			resp, doErr := streamClient.Do(req)
			if doErr != nil {
				resCh <- holdResult{err: doErr}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			resCh <- holdResult{status: resp.StatusCode, youngest: resp.Header.Get("SVN-Youngest-Rev")}
		}()
		select {
		case <-entered:
		case res := <-resCh:
			t.Fatalf("held OPTIONS completed before 100 Continue: status=%d err=%v", res.status, res.err)
		case <-time.After(5 * time.Second):
			_ = pw.CloseWithError(context.DeadlineExceeded)
			t.Fatal("timed out waiting for 100 Continue from prepared handler")
		}
		return func() {
			_, _ = io.WriteString(pw, optBody)
			_ = pw.Close()
		}, resCh
	}

	// 1a. Occupy the CLI-created concurrency slot and verify excess load sheds with 503.
	releaseFirst, firstDone := startHeldOptions()

	shedReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, baseURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	shedResp, err := streamClient.Do(shedReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, shedResp.Body)
	_ = shedResp.Body.Close()
	if shedResp.StatusCode != http.StatusServiceUnavailable {
		releaseFirst()
		t.Fatalf("excess concurrent request status = %d, want 503", shedResp.StatusCode)
	}

	releaseFirst()
	firstRes := <-firstDone
	if firstRes.err != nil || firstRes.status != http.StatusOK || firstRes.youngest != "4" {
		t.Fatalf("held request = (%d, youngest=%q, %v), want (200, \"4\", nil)", firstRes.status, firstRes.youngest, firstRes.err)
	}

	// 1b. After the held request completes, the slot recovers and serves 200 OK.
	recovReq, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, baseURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	recovResp, err := streamClient.Do(recovReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, recovResp.Body)
	_ = recovResp.Body.Close()
	if recovResp.StatusCode != http.StatusOK {
		t.Fatalf("post-shed recovery status = %d, want 200", recovResp.StatusCode)
	}

	// 1c. Trigger graceful shutdown while another request is in flight inside
	// baseHandler: active requests must finish cleanly (200 + SVN-Youngest-Rev: 4)
	// because BaseContext is intentionally unbound from srvCtx.
	releaseDrain, drainDone := startHeldOptions()
	cancelSrv()
	time.Sleep(50 * time.Millisecond)
	releaseDrain()

	res := <-drainDone
	if res.err != nil || res.status != http.StatusOK || res.youngest != "4" {
		t.Fatalf("in-flight request during graceful drain = (%d, youngest=%q, %v), want (200, \"4\", nil)", res.status, res.youngest, res.err)
	}
	if shutdownErr := <-srvDone; shutdownErr != nil {
		t.Fatalf("runServer graceful shutdown = %v, want nil", shutdownErr)
	}

	// Part 2: Pure-Go radav + svnsync.Mirror over live gosvn-httpd subprocess.
	// Using ralocal.NewSession(dstRepo.WithRevpropHooks(false, false), ...) keeps
	// this pure-Go E2E test 100% portable across Linux, macOS, and Windows.
	_ = srcRepoDir
	perf := testutil.NewParityPerfTracker("daemon-radav-svnsync", "ralocal", "gosvn-httpd")
	perf.AttachCleanup(t)

	binPath := servers.BuildGosvnHTTPDBinary(t)
	suiteOpts := servers.DaemonSuiteOptions{
		MountPrefix:  "/svn",
		RequireUser:  true,
		Users:        map[string]string{"syncer": "initial-pass"},
		AuthzContent: "[/]\nsyncer = rw\n",
	}
	artifacts, err := servers.CompileDualDaemonConfigs(
		t, t.TempDir(), parentDir, t.TempDir(), parentDir,
		"127.0.0.1:18091", "", "", nil, suiteOpts,
	)
	if err != nil {
		t.Fatal(err)
	}
	subSrv := servers.StartGosvnHTTPD(t, binPath, true, "/svn/basic", 10*time.Second, perf, artifacts.GoArgs...)
	t.Cleanup(subSrv.Close)

	cb := &ra.Callbacks{Config: config.New()}
	cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
		return &auth.Credentials{Username: "syncer", Password: "initial-pass"}, nil
	}
	cb.Auth.Prompt.SSLServerTrust = func(_ context.Context, _ string, failures uint32, _ string, _ bool) (*auth.Credentials, error) {
		return &auth.Credentials{Failures: failures}, nil
	}

	ctx := t.Context()
	t0 := time.Now()
	remoteSess, _, err := ra.Open(ctx, subSrv.URL+"/svn/basic", cb)
	if err != nil {
		t.Fatalf("radav ra.Open over TLS gosvn-httpd: %v", err)
	}
	defer func() { _ = remoteSess.Close() }()
	latest, err := remoteSess.LatestRevision(ctx)
	if err != nil || latest != 4 {
		t.Fatalf("LatestRevision = (%d, %v), want (4, nil)", latest, err)
	}
	perf.RecordTarget("RADAV:Open+LatestRev", time.Since(t0), 0)

	// Mirror remote HTTPv2 repository into a local FSFS mirror using svnsync.Mirror.
	dstDir := filepath.Join(t.TempDir(), "mirror")
	dstRepo, err := repos.Create(ctx, dstDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRepo.Close() }()

	dstURL, err := svnpath.DirentToFileURL(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	dstSess, err := ralocal.NewSession(dstRepo.WithRevpropHooks(false, false), dstURL, dstURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstSess.Close() }()

	t0 = time.Now()
	mirror := &svnsync.Mirror{Source: remoteSess, Destination: dstSess}
	if err = mirror.Init(ctx, false); err != nil {
		t.Fatalf("svnsync.Mirror.Init: %v", err)
	}
	if err = mirror.Sync(ctx); err != nil {
		t.Fatalf("svnsync.Mirror.Sync: %v", err)
	}
	perf.RecordTarget("SVNSYNC:Init+Sync", time.Since(t0), 0)

	syncedLatest, err := dstSess.LatestRevision(ctx)
	if err != nil || syncedLatest != svn.Revnum(4) {
		t.Fatalf("synced LatestRevision = (%d, %v), want (4, nil)", syncedLatest, err)
	}
}
