package radav

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTrustRoundTripperPreservesSchemeMismatch(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	target := mustURL(t, server.URL)
	target.Scheme = "https"
	client := &http.Client{Transport: &trustRoundTripper{
		transport: &http.Transport{},
		verifier:  &certificateVerifier{host: target.Hostname()},
	}}
	response, err := client.Get(target.String())
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("HTTPS request to plain HTTP succeeded")
	}
	if !errors.Is(err, http.ErrSchemeMismatch) {
		t.Fatalf("expected net/http scheme mismatch, got %v", err)
	}
}

func TestDiscoveryRedirectPreservesGetBodySentinel(t *testing.T) {
	server := httptest.NewServer(http.RedirectHandler("/repo/", http.StatusMovedPermanently))
	defer server.Close()
	client := server.Client()
	tr := &transport{client: client}
	tr.installRedirectPolicy(client)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, server.URL, strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	request.GetBody = func() (io.ReadCloser, error) { return nil, http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(response)
	if response.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("status = %d, want original redirect", response.StatusCode)
	}
}

func TestTrustRequiresEveryFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	v := certificateVerifier{host: "192.0.2.1", roots: x509.NewCertPool()}
	err := v.verifyConnection(tls.ConnectionState{PeerCertificates: []*x509.Certificate{server.Certificate()}})
	var trust *certificateTrustError
	if !errors.As(err, &trust) || trust.failures != auth.SSLTrustCNMismatch|auth.SSLTrustUnknownCA {
		t.Fatal(err)
	}
}

func TestTLSTrustPromptIsCachedForSession(t *testing.T) {
	var prompts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Connection", "close")
		if request.Method == "OPTIONS" {
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Repository-UUID", "uuid")
			writer.Header().Set("SVN-Youngest-Rev", "1")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		_, _ = writer.Write([]byte("trusted"))
	}))
	defer server.Close()
	callbacks := &ra.Callbacks{}
	callbacks.Auth.Prompt.SSLServerTrust = func(_ context.Context, _ string, failures uint32, certificate string, _ bool) (*auth.Credentials, error) {
		prompts.Add(1)
		if failures&auth.SSLTrustUnknownCA == 0 || certificate == "" {
			t.Fatalf("failures=%d certificate=%q", failures, certificate)
		}
		return &auth.Credentials{Failures: failures}, nil
	}
	value, _, err := openSession(context.Background(), mustURL(t, server.URL+"/repo"), callbacks)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, _, err := value.GetFile(context.Background(), "file", 1, &output, false); err != nil {
		t.Fatal(err)
	}
	if output.String() != "trusted" || prompts.Load() != 1 {
		t.Fatalf("output=%q prompts=%d", output.String(), prompts.Load())
	}
}

func TestTransportUsesHostServerGroupAndProxyException(t *testing.T) {
	settings := config.New()
	for _, override := range []string{
		"servers:groups:local=*.example.test",
		"servers:local:http-timeout=17",
		"servers:local:http-max-connections=3",
		"servers:local:http-proxy-host=proxy.example.test",
		"servers:local:http-proxy-port=8080",
		"servers:local:http-proxy-exceptions=api.example.test",
		"servers:local:ssl-trust-default-ca=no",
	} {
		if err := settings.ApplyOverride(override); err != nil {
			t.Fatal(err)
		}
	}
	transport, err := newTransport(&ra.Callbacks{Config: settings}, "api.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if transport.client.Timeout != 17*time.Second {
		t.Fatalf("timeout=%v", transport.client.Timeout)
	}
	httpTransport := transport.client.Transport.(*http.Transport)
	if httpTransport.MaxConnsPerHost != 3 {
		t.Fatalf("max connections=%d", httpTransport.MaxConnsPerHost)
	}
	request := &http.Request{URL: &url.URL{Scheme: "http", Host: "api.example.test"}}
	proxy, err := httpTransport.Proxy(request)
	if err != nil || proxy != nil {
		t.Fatalf("proxy=%v error=%v", proxy, err)
	}
}

type stubRoundTripper struct{}

func (stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestRequestPreservesTransportError(t *testing.T) {
	cause := errors.New("transport failed")
	tr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, cause
	})}}
	resp, err := tr.request(t.Context(), http.MethodGet, "https://example.test/", nil, nil)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("request unexpectedly succeeded")
	}
	if !errors.Is(err, svn.ErrRADAVRequestFailed) || !errors.Is(err, cause) {
		t.Fatalf("expected DAV request failure wrapping transport error, got %v", err)
	}
}

func TestCustomDefaultTransport(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	custom := stubRoundTripper{}
	http.DefaultTransport = custom

	tr, err := newTransport(nil, "example.test")
	if err != nil {
		t.Fatalf("nil callbacks failed: %v", err)
	}
	if tr.client.Transport != custom {
		t.Fatalf("transport = %T, want custom DefaultTransport", tr.client.Transport)
	}

	settings := config.New()
	if overrideErr := settings.ApplyOverride("servers:global:http-max-connections=4"); overrideErr != nil {
		t.Fatal(overrideErr)
	}
	_, err = newTransport(&ra.Callbacks{Config: settings}, "example.test")
	if !errors.Is(err, svn.ErrRADAVInvalidConfigValue) || !strings.Contains(err.Error(), "ra.Callbacks.HTTP") {
		t.Fatalf("err = %v, want ErrRADAVInvalidConfigValue mentioning ra.Callbacks.HTTP", err)
	}
}

type countingReadCloser struct {
	r      io.Reader
	reads  int
	closed bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func (c *countingReadCloser) Close() error {
	c.closed = true
	return nil
}

func TestDrainAndCloseBoundsResponseReads(t *testing.T) {
	r := strings.NewReader(strings.Repeat("x", maxDrainBytes+1))
	body := &countingReadCloser{r: r}
	drainAndClose(&http.Response{Body: body})
	if !body.closed || r.Len() != 1 {
		t.Fatalf("closed=%v remaining=%d, want true and 1", body.closed, r.Len())
	}
}

func TestReadDAVMetadataBodyOversized(t *testing.T) {
	body := &countingReadCloser{r: strings.NewReader("0123456789EXTRA")}
	if _, err := readDAVMetadataBody(body, 10); err == nil {
		t.Fatal("expected oversized metadata error")
	}

	// Verify checkProppatchResponse rejects an oversized 207 response without draining.
	oversized := &countingReadCloser{r: io.MultiReader(
		strings.NewReader(`<D:multistatus xmlns:D="DAV:"><D:response><D:status>HTTP/1.1 200 OK</D:status></D:response></D:multistatus>`),
		strings.NewReader(strings.Repeat("x", maxDAVMetadataBytes+1024)),
	)}
	resp := &http.Response{StatusCode: http.StatusMultiStatus, Body: oversized}
	if err := checkProppatchResponse(resp); err == nil {
		t.Fatal("expected oversized PROPPATCH response to be rejected")
	}
	if !oversized.closed {
		t.Fatal("expected oversized PROPPATCH response body to be closed")
	}
}

func TestTransportRejectsInvalidServersBoolean(t *testing.T) {
	settings := config.New()
	if err := settings.ApplyOverride("servers:global:ssl-trust-default-ca=perhaps"); err != nil {
		t.Fatal(err)
	}
	if _, err := newTransport(&ra.Callbacks{Config: settings}, "example.test"); err == nil {
		t.Fatal("expected invalid boolean error")
	}
}

func TestAppendURLPathEscapesReservedCharacters(t *testing.T) {
	got := appendURLPath("https://example.test/repo", "dir/file #1?.txt")
	if got != "https://example.test/repo/dir/file%20%231%3F.txt" {
		t.Fatalf("URL=%q", got)
	}
}
