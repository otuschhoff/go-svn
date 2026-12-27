package radav

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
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

func TestParseProxyURLIPv6(t *testing.T) {
	for _, host := range []string{"::1", "[::1]"} {
		settings := config.New()
		for _, override := range []string{
			"servers:global:http-proxy-host=" + host,
			"servers:global:http-proxy-port=8080",
		} {
			if err := settings.ApplyOverride(override); err != nil {
				t.Fatal(err)
			}
		}
		got := parseProxyURL(settings, "svn.example.com")
		if got == nil || got.Host != "[::1]:8080" {
			t.Fatalf("parseProxyURL(%q) = %v, want host [::1]:8080", host, got)
		}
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
	value, _, err := openSession(t.Context(), mustURL(t, server.URL+"/repo"), callbacks)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, _, err := value.GetFile(t.Context(), "file", 1, &output, false); err != nil {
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

type stringNetAddr struct {
	network string
	address string
}

func (a stringNetAddr) Network() string { return a.network }
func (a stringNetAddr) String() string  { return a.address }

type lazyWrapError struct {
	prefix string
	err    error
}

func (e lazyWrapError) Error() string { return e.prefix + ": " + e.err.Error() }
func (e lazyWrapError) Unwrap() error { return e.err }

//nolint:gosec // G101: synthetic URL tokens verifying dial error URL sanitization
func TestRequestSanitizesURLBeforeDialErrors(t *testing.T) {
	t.Parallel()
	const (
		passSecret  = "dial-pass-s3cr3t"
		proxySecret = "proxy-pass-s3cr3t"
		querySecret = "dial-query-s3cr3t"
		fragSecret  = "dial-frag-s3cr3t"
		tailSecret  = "deep-tail-layer11-s3cr3t"
	)
	var assertNoSecretInChain func(t *testing.T, label string, err error)
	assertNoSecretInChain = func(t *testing.T, label string, err error) {
		t.Helper()
		for cur := err; cur != nil; cur = errors.Unwrap(cur) {
			msg := cur.Error()
			if strings.Contains(msg, passSecret) || strings.Contains(msg, proxySecret) || strings.Contains(msg, querySecret) || strings.Contains(msg, fragSecret) || strings.Contains(msg, tailSecret) {
				t.Fatalf("%s leaked secret in error chain %T: %v", label, cur, cur)
			}
			if multi, ok := cur.(interface{ Unwrap() []error }); ok {
				for _, child := range multi.Unwrap() {
					assertNoSecretInChain(t, label, child)
				}
			}
		}
	}

	rawHref := "https://alice:" + passSecret + "@missing.example.test/svn/!svn/bc/1/trunk?token=" + querySecret + "#" + fragSecret

	// 1) DNS IsNotFound error must return APR host-not-found code via ra.DialError,
	//    preserve *net.DNSError, and sanitize *url.Error.URL in the wrapped chain.
	dnsCause := &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "missing.example.test", IsNotFound: true},
	}
	dnsTransport := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, dnsCause
	})}}
	resp, err := dnsTransport.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if err == nil || errors.Is(err, svn.ErrRADAVRequestFailed) {
		t.Fatalf("DNS not-found error = %v, want APR dial error code", err)
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); !ok || !dnsErr.IsNotFound {
		t.Fatalf("DNS typed cause lost: %v", err)
	}
	assertNoSecretInChain(t, "DNS not-found", err)

	// 2) syscall.Errno (ECONNREFUSED), including nested proxy *url.Error chains,
	//    must return APR errno via ra.DialError, preserve syscall.ECONNREFUSED,
	//    and sanitize every *url.Error in the chain.
	connCause := &url.Error{
		Op:  "proxyconnect",
		URL: "http://proxyuser:" + proxySecret + "@proxy.example.test:8080?sig=" + querySecret,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}
	connTransport := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, connCause
	})}}
	resp, err = connTransport.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if err == nil || errors.Is(err, svn.ErrRADAVRequestFailed) {
		t.Fatalf("ECONNREFUSED error = %v, want APR dial error code", err)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("syscall.ECONNREFUSED cause lost: %v", err)
	}
	assertNoSecretInChain(t, "ECONNREFUSED", err)

	// 3) Caller-supplied RoundTripper returning *svn.Error whose Child wraps a
	//    *url.Error (including via svn.Trace) must clone the *svn.Error, retain
	//    its svn.Code and typed network cause, and sanitize all nested URLs
	//    without mutating the caller's original error structs.
	origChildURL := "http://proxyuser:" + proxySecret + "@proxy.example.test:8080?sig=" + querySecret + "#" + fragSecret
	origInnerURLErr := &url.Error{
		Op:  "proxyconnect",
		URL: origChildURL,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}
	origSVNErr := svn.Trace(svn.Wrap(svn.ErrAuthnNoProvider, "", origInnerURLErr))
	svnWrapTransport := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, origSVNErr
	})}}
	resp, err = svnWrapTransport.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if !errors.Is(err, svn.ErrAuthnNoProvider) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("wrapped *svn.Error lost code or ECONNREFUSED: %v", err)
	}
	assertNoSecretInChain(t, "svn.Wrap(*url.Error)", err)
	if origInnerURLErr.URL != origChildURL {
		t.Fatal("sanitizeSVNError mutated caller-owned *url.Error in place")
	}

	// Uncomparable error inside *svn.Error (e.g. errors.Join) must never panic.
	joinSVNErr := svn.Wrap(svn.ErrAuthnNoProvider, "joined", errors.Join(errors.New("e1"), errors.New("e2")))
	joinTransport := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, joinSVNErr
	})}}
	resp, err = joinTransport.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if !errors.Is(err, svn.ErrAuthnNoProvider) {
		t.Fatalf("joined *svn.Error = %v, want ErrAuthnNoProvider", err)
	}
	assertNoSecretInChain(t, "svn.Wrap(errors.Join)", err)

	// Custom transport returning errors.Join(sentinel, *url.Error / *svn.Error / parseErr)
	// Custom transport returning direct or single-wrapped errors.Join(sentinel,
	// *url.Error / *svn.Error / parseErr / plain "invalid proxy address ..." /
	// "failed to parse Location header ...") — including inside svn.Wrap/Trace and
	// beyond maxSanitizedErrorDepth — must sanitize every branch while preserving
	// all joined causes and SVN error codes for errors.Is.
	joinedSentinel := errors.New("custom-joined-sentinel")
	secondSentinel := errors.New("custom-second-sentinel")
	badJoinedProxy := "https://alice:" + proxySecret + "#rest@proxy.example.test/"
	_, joinedParseErr := url.Parse(badJoinedProxy) //nolint:staticcheck // SA1007: intentionally constructing a malformed-URL parse error fixture
	plainInvalidProxyErr := errors.New("invalid proxy address \"" + origChildURL + "\": invalid port")
	plainLocationParseErr := errors.New("failed to parse Location header \"" + origChildURL + "\": invalid URL escape")
	buildDeepURLChain := func(layers int, leaf error) error {
		cur := leaf
		for i := layers - 1; i >= 0; i-- {
			cur = &url.Error{
				Op:  "Get",
				URL: "https://user:" + tailSecret + "@hop.example.test/p?tok=" + querySecret + "#" + fragSecret,
				Err: cur,
			}
		}
		return cur
	}

	for _, joinedCase := range []struct {
		name      string
		transport error
		wantExtra []error
	}{
		{
			name: "join(sentinel, *url.Error)",
			transport: errors.Join(joinedSentinel, &url.Error{
				Op:  "proxyconnect",
				URL: origChildURL,
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			}),
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name: "wrapped join(sentinel, *url.Error)",
			transport: fmt.Errorf("custom wrapper: %w", errors.Join(joinedSentinel, &url.Error{
				Op:  "proxyconnect",
				URL: origChildURL,
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			})),
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name:      "join(sentinel, svn.Wrap(*url.Error))",
			transport: errors.Join(joinedSentinel, svn.Wrap(svn.ErrAuthnNoProvider, "proxy", &url.Error{Op: "Get", URL: origChildURL, Err: syscall.ECONNREFUSED})),
			wantExtra: []error{svn.ErrAuthnNoProvider, syscall.ECONNREFUSED},
		},
		{
			name:      "wrapped join(sentinel, svn.Wrap(*url.Error))",
			transport: fmt.Errorf("custom wrapper: %w", errors.Join(joinedSentinel, svn.Wrap(svn.ErrAuthnNoProvider, "proxy", &url.Error{Op: "Get", URL: origChildURL, Err: syscall.ECONNREFUSED}))),
			wantExtra: []error{svn.ErrAuthnNoProvider, syscall.ECONNREFUSED},
		},
		{
			name:      "join(sentinel, url.Parse)",
			transport: errors.Join(joinedSentinel, joinedParseErr),
			wantExtra: []error{svn.ErrRADAVRequestFailed},
		},
		{
			name:      "wrapped join(sentinel, plain invalid proxy address)",
			transport: fmt.Errorf("custom wrapper: %w", errors.Join(joinedSentinel, plainInvalidProxyErr)),
			wantExtra: []error{svn.ErrRADAVRequestFailed},
		},
		{
			name:      "wrapped join(sentinel, Location header parse)",
			transport: fmt.Errorf("custom wrapper: %w", errors.Join(joinedSentinel, plainLocationParseErr)),
			wantExtra: []error{svn.ErrRADAVRelocated},
		},
		{
			name:      "svn.Wrap(join(sentinel, plain invalid proxy address))",
			transport: svn.Trace(svn.Wrap(svn.ErrAuthnNoProvider, "proxy auth", fmt.Errorf("custom wrapper: %w", errors.Join(joinedSentinel, plainInvalidProxyErr)))),
			wantExtra: []error{svn.ErrAuthnNoProvider, svn.ErrRADAVRequestFailed},
		},
		{
			name:      "multi-wrap invalid proxy address with two sentinels",
			transport: fmt.Errorf("invalid proxy address %q: %w and %w", origChildURL, joinedSentinel, secondSentinel),
			wantExtra: []error{secondSentinel, svn.ErrRADAVRequestFailed},
		},
		{
			name:      "multi-wrap arbitrary proxy URL text with two unchanged sentinels",
			transport: fmt.Errorf("dial proxy %s: %w and %w", origChildURL, joinedSentinel, syscall.ECONNREFUSED),
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name: "single-wrap arbitrary proxy URL text with unchanged sentinel",
			transport: errors.Join(joinedSentinel, fmt.Errorf("dial proxy %s: %w", origChildURL, &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
			})),
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name: "12-layer tail wrapping wrapped join(sentinel, *url.Error)",
			transport: buildDeepURLChain(12, fmt.Errorf("tail wrapper: %w", errors.Join(joinedSentinel, &url.Error{
				Op:  "proxyconnect",
				URL: origChildURL,
				Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
			}))),
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name: "*net.OpError wrapping join(sentinel, *url.Error)",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: errors.Join(joinedSentinel, &url.Error{Op: "proxyconnect", URL: origChildURL, Err: syscall.ECONNREFUSED}),
			},
			wantExtra: []error{syscall.ECONNREFUSED},
		},
		{
			name:      "12-layer tail wrapping wrapped join(sentinel, plain invalid proxy address)",
			transport: buildDeepURLChain(12, fmt.Errorf("tail wrapper: %w", errors.Join(joinedSentinel, plainInvalidProxyErr))),
			wantExtra: []error{svn.ErrRADAVRequestFailed},
		},
	} {
		joinedTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, joinedCase.transport
		})}}
		resp, err = joinedTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
		drainAndClose(resp)
		if !errors.Is(err, joinedSentinel) {
			t.Fatalf("%s lost joined sentinel: err=%v", joinedCase.name, err)
		}
		for _, want := range joinedCase.wantExtra {
			if !errors.Is(err, want) {
				t.Fatalf("%s lost expected cause %v: err=%v", joinedCase.name, want, err)
			}
		}
		if strings.Contains(err.Error(), passSecret) || strings.Contains(err.Error(), proxySecret) || strings.Contains(err.Error(), querySecret) || strings.Contains(err.Error(), fragSecret) || strings.Contains(err.Error(), tailSecret) {
			t.Fatalf("%s leaked secret in Error(): %v", joinedCase.name, err)
		}
		assertNoSecretInChain(t, joinedCase.name, err)
	}

	// Custom Callbacks.HTTP transport returning fmt.Errorf("dial proxy %s: %w",
	// proxyURL, syscall.ECONNREFUSED) (or wrapping *net.OpError / *net.DNSError /
	// *svn.Error with an unchanged child) must discard the unknown wrapper's raw
	// URL-bearing text while retaining APR dial codes, *net.OpError, *net.DNSError,
	// *os.SyscallError, and *svn.Error codes.
	for _, customWrap := range []struct {
		name      string
		transport error
		wantCode  svn.Code
		wantCause error
		wantDNS   bool
		wantOpErr bool
	}{
		{
			name:      "fmt.Errorf around unchanged syscall.ECONNREFUSED",
			transport: fmt.Errorf("dial proxy %s: %w", origChildURL, syscall.ECONNREFUSED),
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "fmt.Errorf around unchanged *net.OpError + *os.SyscallError",
			transport: fmt.Errorf("dial proxy %s: %w", origChildURL, &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
			}),
			wantCause: syscall.ECONNREFUSED,
			wantOpErr: true,
		},
		{
			name: "*net.DNSError caching inner fmt.Errorf message in Err alongside UnwrapErr",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        fmt.Sprintf("resolver %s: %v", origChildURL, syscall.ECONNREFUSED),
					Name:       "missing.example.test",
					Server:     origChildURL,
					IsNotFound: true,
					UnwrapErr:  fmt.Errorf("resolver %s: %w", origChildURL, syscall.ECONNREFUSED),
				},
			},
			wantCause: syscall.ECONNREFUSED,
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name: "*net.DNSError caching inner *url.Error message in Err alongside UnwrapErr",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        (&url.Error{Op: "Post", URL: origChildURL, Err: syscall.ECONNREFUSED}).Error(),
					Name:       "missing.example.test",
					Server:     origChildURL,
					IsNotFound: true,
					UnwrapErr:  &url.Error{Op: "Post", URL: origChildURL, Err: syscall.ECONNREFUSED},
				},
			},
			wantCause: syscall.ECONNREFUSED,
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name: "*net.DNSError caching secret URL in Err with unchanged UnwrapErr",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        fmt.Sprintf("resolver %s: %v", origChildURL, syscall.ECONNREFUSED),
					Name:       "missing.example.test",
					IsNotFound: true,
					UnwrapErr:  syscall.ECONNREFUSED,
				},
			},
			wantCause: syscall.ECONNREFUSED,
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name: "*net.DNSError caching secret URL in Err and Server with nil UnwrapErr",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        fmt.Sprintf("dial proxy %s: connection refused", origChildURL),
					Name:       "missing.example.test",
					Server:     origChildURL,
					IsNotFound: true,
				},
			},
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name:      "fmt.Errorf with secret URL around unchanged *svn.Error",
			transport: fmt.Errorf("dial proxy %s: %w", origChildURL, svn.NewError(svn.ErrAuthnNoProvider, "no credentials")),
			wantCode:  svn.ErrAuthnNoProvider,
			wantCause: svn.ErrAuthnNoProvider,
		},
		{
			name: "*net.DNSError with raw URL-bearing leaf UnwrapErr",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        "doh " + origChildURL,
					Name:       "missing.example.test",
					Server:     origChildURL,
					IsNotFound: true,
					UnwrapErr:  errors.New("doh " + origChildURL),
				},
			},
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name:      "*os.SyscallError wrapping fmt.Errorf with secret URL",
			transport: &os.SyscallError{Syscall: "connect", Err: fmt.Errorf("proxy %s: %w", origChildURL, syscall.ECONNREFUSED)},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name:      "*tls.CertificateVerificationError wrapping fmt.Errorf with secret URL",
			transport: &tls.CertificateVerificationError{Err: fmt.Errorf("proxy %s: %w", origChildURL, joinedSentinel)},
			wantCode:  svn.ErrRADAVRequestFailed,
			wantCause: joinedSentinel,
		},
		{
			name:      "x509.SystemRootsError wrapping fmt.Errorf with secret URL",
			transport: x509.SystemRootsError{Err: fmt.Errorf("proxy %s: %w", origChildURL, joinedSentinel)},
			wantCode:  svn.ErrRADAVRequestFailed,
			wantCause: joinedSentinel,
		},
		{
			name: "*net.DNSError with multi-token URL diagnostic text in Name, Server, and Err",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        "dial proxy https://user:" + proxySecret + "@proxy.test/?token=" + querySecret + " failed",
					Name:       "lookup https://user:1234 " + proxySecret + "@dns.test",
					Server:     "dns:53 via https://user:" + proxySecret + "@dns.test/?token=" + querySecret,
					IsNotFound: true,
				},
			},
			wantDNS:   true,
			wantOpErr: true,
		},
		{
			name:      "arbitrary leaf error message with URL password and query token",
			transport: errors.New("dial proxy https://user:" + proxySecret + "@proxy.test/?token=" + querySecret + " failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "arbitrary leaf error message with query token only",
			transport: errors.New("dial proxy https://proxy.test/?token=" + querySecret + " failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "arbitrary leaf error message with fragment token only",
			transport: errors.New("dial proxy https://proxy.test/#" + fragSecret + " failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "arbitrary leaf error message with schemeless credentials",
			transport: errors.New("dial proxy user:" + proxySecret + "@proxy.test failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "arbitrary leaf error message with space-split password",
			transport: errors.New("dial proxy https://user:1234 " + proxySecret + "@proxy.test/ failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "arbitrary leaf error message with flattened invalid port leak",
			transport: errors.New("parse \"https://alice\": invalid port \":" + proxySecret + "\" after host"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name:      "join(sentinel, arbitrary leaf error with URL credentials)",
			transport: errors.Join(joinedSentinel, errors.New("dial proxy "+origChildURL+" failed")),
			wantCode:  svn.ErrRADAVRequestFailed,
			wantCause: joinedSentinel,
		},
		{
			name:      "*svn.Error with invalid proxy address Message",
			transport: svn.NewError(svn.ErrAuthnNoProvider, "invalid proxy address \""+origChildURL+"\""),
			wantCode:  svn.ErrAuthnNoProvider,
			wantCause: svn.ErrAuthnNoProvider,
		},
		{
			name:      "*svn.Error with Location parse Message",
			transport: svn.NewError(svn.ErrAuthnNoProvider, "failed to parse Location header \""+origChildURL+"\": bad"),
			wantCode:  svn.ErrAuthnNoProvider,
			wantCause: svn.ErrAuthnNoProvider,
		},
		{
			name:      "*svn.Error with arbitrary URL-bearing Message",
			transport: svn.NewError(svn.ErrAuthnNoProvider, "dial proxy https://user:"+proxySecret+"@proxy.test/?token="+querySecret+" failed"),
			wantCode:  svn.ErrAuthnNoProvider,
			wantCause: svn.ErrAuthnNoProvider,
		},
		{
			name:      "svn.Wrap with secret-bearing Message and ECONNREFUSED child",
			transport: svn.Wrap(svn.ErrAuthnNoProvider, "proxy user:"+proxySecret+"@proxy.test", syscall.ECONNREFUSED),
			wantCode:  svn.ErrAuthnNoProvider,
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name:      "*certificateTrustError wrapping fmt.Errorf with secret URL",
			transport: &certificateTrustError{cause: fmt.Errorf("proxy %s: %w", origChildURL, joinedSentinel), host: "missing.example.test"},
			wantCode:  svn.ErrRADAVRequestFailed,
			wantCause: joinedSentinel,
		},
		{
			name: "nested *url.Error with URL/password-bearing Op, clean URL, and ECONNREFUSED",
			transport: &url.Error{
				Op:  "connect " + origChildURL,
				URL: "https://clean.example.test/repo",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "nested *url.Error with colon-secret Op, clean URL, and ECONNREFUSED",
			transport: &url.Error{
				Op:  "proxy auth alice:" + proxySecret,
				URL: "https://clean.example.test/repo",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "*net.OpError with URL/password-bearing Op and unchanged ECONNREFUSED",
			transport: &net.OpError{
				Op:  "connect " + origChildURL,
				Net: "tcp",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "*net.OpError with URL/password-bearing Net and unchanged ECONNREFUSED",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp " + origChildURL,
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "*net.OpError with URL/password-bearing Addr and unchanged ECONNREFUSED",
			transport: &net.OpError{
				Op:   "dial",
				Net:  "tcp",
				Addr: stringNetAddr{network: "tcp", address: origChildURL},
				Err:  syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "*net.OpError with clean TCPAddr and sanitized child preserves *net.OpError",
			transport: &net.OpError{
				Op:   "dial",
				Net:  "tcp",
				Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080},
				Err:  fmt.Errorf("proxy %s: %w", origChildURL, syscall.ECONNREFUSED),
			},
			wantCause: syscall.ECONNREFUSED,
			wantOpErr: true,
		},
		{
			name: "*os.SyscallError with URL/password-bearing Syscall and unchanged ECONNREFUSED",
			transport: &os.SyscallError{
				Syscall: "connect " + origChildURL,
				Err:     syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "*certificateTrustError with URL/password-bearing host falls back to sanitized cause",
			transport: &certificateTrustError{
				cause: joinedSentinel,
				host:  origChildURL,
			},
			wantCode:  svn.ErrRADAVRequestFailed,
			wantCause: joinedSentinel,
		},
		{
			name:      "arbitrary leaf error message with bearer-style single-token userinfo",
			transport: errors.New("dial proxy https://" + proxySecret + "@proxy.test/ failed"),
			wantCode:  svn.ErrRADAVRequestFailed,
		},
		{
			name: "nested *url.Error with username-only bearer token in URL",
			transport: &url.Error{
				Op:  "proxyconnect",
				URL: "https://" + proxySecret + "@proxy.test/",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "nested *url.Error with scheme-relative username-only bearer token in URL",
			transport: &url.Error{
				Op:  "proxyconnect",
				URL: "//" + proxySecret + "@proxy.test/",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "nested *url.Error with non-numeric port secret in URL",
			transport: &url.Error{
				Op:  "proxyconnect",
				URL: "https://proxy.test:" + proxySecret + "/repo",
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name: "nested *url.Error with free-form colon secret in URL",
			transport: &url.Error{
				Op:  "proxyconnect",
				URL: "proxy auth alice:" + proxySecret,
				Err: syscall.ECONNREFUSED,
			},
			wantCause: syscall.ECONNREFUSED,
		},
		{
			name:      "Location parse error with username-only bearer token",
			transport: errors.New("failed to parse Location header \"https://" + proxySecret + "@other.test/%zz\": invalid URL escape"),
			wantCode:  svn.ErrRADAVRelocated,
			wantCause: svn.ErrRADAVRelocated,
		},
	} {
		customClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, customWrap.transport
		})}
		customTr, trErr := newTransport(&ra.Callbacks{HTTP: customClient}, "missing.example.test")
		if trErr != nil {
			t.Fatalf("%s newTransport: %v", customWrap.name, trErr)
		}
		// Ensure even a clean outer request URL does not mask a leak in the inner wrapper.
		resp, err = customTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
		drainAndClose(resp)
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded", customWrap.name)
		}
		if customWrap.wantCode != 0 {
			if !errors.Is(err, customWrap.wantCode) {
				t.Fatalf("%s err = %v, want code %v", customWrap.name, err, customWrap.wantCode)
			}
		} else if errors.Is(err, svn.ErrRADAVRequestFailed) {
			t.Fatalf("%s err = %v, want APR dial error code", customWrap.name, err)
		}
		if customWrap.wantCause != nil && !errors.Is(err, customWrap.wantCause) {
			t.Fatalf("%s lost cause %v: %v", customWrap.name, customWrap.wantCause, err)
		}
		if customWrap.wantDNS {
			dnsErr, ok := errors.AsType[*net.DNSError](err)
			if !ok || !dnsErr.IsNotFound {
				t.Fatalf("%s lost *net.DNSError: %v", customWrap.name, err)
			}
			if strings.Contains(dnsErr.Error(), proxySecret) || strings.Contains(dnsErr.Error(), querySecret) || strings.Contains(dnsErr.Error(), fragSecret) {
				t.Fatalf("%s leaked secret in *net.DNSError.Error(): %q", customWrap.name, dnsErr.Error())
			}
		}
		if customWrap.wantOpErr {
			if _, ok := errors.AsType[*net.OpError](err); !ok {
				t.Fatalf("%s lost *net.OpError: %v", customWrap.name, err)
			}
		}
		if strings.Contains(err.Error(), proxySecret) || strings.Contains(err.Error(), querySecret) || strings.Contains(err.Error(), fragSecret) {
			t.Fatalf("%s leaked secret in Error(): %v", customWrap.name, err)
		}
		assertNoSecretInChain(t, customWrap.name, err)
	}

	// Already-sanitized *svn.Error relocation/cycle messages must be preserved verbatim.
	cleanRelocMsg := "Repository moved to 'https://alice:xxxxx@other.example:8443/moved'"
	cleanRelocTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, svn.NewError(svn.ErrRADAVRelocated, cleanRelocMsg)
	})}}
	resp, err = cleanRelocTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
	drainAndClose(resp)
	if !errors.Is(err, svn.ErrRADAVRelocated) || err.Error() != cleanRelocMsg {
		t.Fatalf("clean *svn.Error message = %q (%v), want %q", err.Error(), err, cleanRelocMsg)
	}

	// Clean url.Error.Op names ("proxyconnect") are retained, while unsafe Op
	// text is replaced with "HTTP" without losing the inner *url.Error or cause.
	cleanOpTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "proxyconnect", URL: "https://clean.example.test/repo", Err: joinedSentinel}
	})}}
	resp, err = cleanOpTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
	drainAndClose(resp)
	outerURLErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		t.Fatalf("missing outer *url.Error: %v", err)
	}
	innerURLErr, ok := errors.AsType[*url.Error](outerURLErr.Err)
	if !ok || innerURLErr.Op != "proxyconnect" || !errors.Is(err, joinedSentinel) {
		t.Fatalf("clean inner *url.Error = %#v, want Op=\"proxyconnect\"", innerURLErr)
	}
	unsafeOpTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "connect " + origChildURL, URL: "https://clean.example.test/repo", Err: joinedSentinel}
	})}}
	resp, err = unsafeOpTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
	drainAndClose(resp)
	outerURLErr, ok = errors.AsType[*url.Error](err)
	if !ok {
		t.Fatalf("missing outer *url.Error: %v", err)
	}
	innerURLErr, ok = errors.AsType[*url.Error](outerURLErr.Err)
	if !ok || innerURLErr.Op != "HTTP" || innerURLErr.URL != "https://clean.example.test/repo" || !errors.Is(err, joinedSentinel) {
		t.Fatalf("unsafe inner *url.Error = %#v, want Op=\"HTTP\" and clean URL", innerURLErr)
	}
	assertNoSecretInChain(t, "unsafe inner *url.Error.Op", err)

	// Nested *url.Error with username-only userinfo replaces URL with "<redacted>"
	// while retaining clean Op and the underlying sentinel cause.
	bearerURLTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "proxyconnect", URL: "https://" + proxySecret + "@proxy.test/", Err: joinedSentinel}
	})}}
	resp, err = bearerURLTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
	drainAndClose(resp)
	outerURLErr, ok = errors.AsType[*url.Error](err)
	if !ok {
		t.Fatalf("missing outer *url.Error: %v", err)
	}
	innerURLErr, ok = errors.AsType[*url.Error](outerURLErr.Err)
	if !ok || innerURLErr.Op != "proxyconnect" || innerURLErr.URL != "<redacted>" || !errors.Is(err, joinedSentinel) {
		t.Fatalf("bearer inner *url.Error = %#v, want Op=\"proxyconnect\" URL=\"<redacted>\"", innerURLErr)
	}
	assertNoSecretInChain(t, "bearer inner *url.Error.URL", err)

	// 32-level diamond DAGs built via repeated errors.Join(e, e) (~4 billion
	// virtual leaves if Error() were formatted on original wrapper nodes) must
	// complete in O(maxSanitizedErrorNodes) without exponential memory growth,
	// both at top-level/single-wrapped nodes and inside *net.DNSError.UnwrapErr.
	diamondLeaf := errors.New("dial proxy " + origChildURL + " failed")
	for range 32 {
		diamondLeaf = errors.Join(diamondLeaf, diamondLeaf)
	}
	for _, diamondCase := range []struct {
		name      string
		transport error
		wantDNS   bool
	}{
		{
			name:      "single-wrapped 32-level errors.Join(e, e) diamond",
			transport: lazyWrapError{prefix: "outer proxy " + origChildURL, err: errors.Join(joinedSentinel, diamondLeaf)},
		},
		{
			name:      "direct 32-level errors.Join(e, e) diamond",
			transport: errors.Join(joinedSentinel, diamondLeaf),
		},
		{
			name: "*net.DNSError wrapping 32-level errors.Join(e, e) diamond",
			transport: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{
					Err:        "doh " + origChildURL,
					Name:       "missing.example.test",
					IsNotFound: true,
					UnwrapErr:  errors.Join(joinedSentinel, diamondLeaf),
				},
			},
			wantDNS: true,
		},
	} {
		diamondTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, diamondCase.transport
		})}}
		resp, err = diamondTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
		drainAndClose(resp)
		if !errors.Is(err, joinedSentinel) || !errors.Is(err, errTruncatedURLErrorChain) {
			t.Fatalf("%s = %v, want joinedSentinel and errTruncatedURLErrorChain", diamondCase.name, err)
		}
		if diamondCase.wantDNS {
			if dnsErr, ok := errors.AsType[*net.DNSError](err); !ok || !dnsErr.IsNotFound {
				t.Fatalf("%s lost *net.DNSError: %v", diamondCase.name, err)
			}
		}
		if len(err.Error()) > maxSanitizedErrorTextBytes {
			t.Fatalf("%s Error() length = %d, exceeds %d", diamondCase.name, len(err.Error()), maxSanitizedErrorTextBytes)
		}
		assertNoSecretInChain(t, diamondCase.name, err)
	}

	// Oversized leaf error strings (> maxSanitizedErrorTextBytes) with trailing
	// secrets are replaced in O(1) without retaining or leaking the payload.
	oversizedLeaf := errors.New(strings.Repeat("a", maxSanitizedErrorTextBytes+64) + " " + origChildURL)
	oversizedTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, oversizedLeaf
	})}}
	resp, err = oversizedTr.request(t.Context(), http.MethodGet, "https://missing.example.test/svn/repo", nil, nil)
	drainAndClose(resp)
	if !errors.Is(err, svn.ErrRADAVRequestFailed) || len(err.Error()) > maxSanitizedErrorTextBytes {
		t.Fatalf("oversized leaf error = %v (len=%d)", err, len(err.Error()))
	}
	assertNoSecretInChain(t, "oversized leaf error", err)

	// Wide multi-error exceeding maxSanitizedErrorNodes must still sanitize
	// trailing branches rather than leaving unvisited branches unsanitized.
	wideChildren := make([]error, 0, maxSanitizedErrorNodes+8)
	wideChildren = append(wideChildren, joinedSentinel)
	for range maxSanitizedErrorNodes + 4 {
		wideChildren = append(wideChildren, errors.New("benign-branch"))
	}
	wideChildren = append(wideChildren, plainInvalidProxyErr, &url.Error{Op: "Get", URL: origChildURL, Err: syscall.ECONNREFUSED})
	wideTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.Join(wideChildren...)
	})}}
	resp, err = wideTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if !errors.Is(err, joinedSentinel) || !errors.Is(err, errTruncatedURLErrorChain) {
		t.Fatalf("wide multi-error = %v, want sentinel and truncation error", err)
	}
	assertNoSecretInChain(t, "wide multi-error", err)

	// 4) Deep *url.Error chains beyond maxSanitizedErrorDepth (e.g. 12 layers and
	//    80 layers, as well as nil-leaf chains) must never expose trailing
	//    URL-bearing causes in Error() or errors.Unwrap while retaining typed
	//    network errors within maxSanitizedErrorNodes.

	deep12 := buildDeepURLChain(12, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	deep12Transport := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, deep12
	})}}
	resp, err = deep12Transport.request(t.Context(), http.MethodGet, rawHref, nil, nil)
	drainAndClose(resp)
	if err == nil || errors.Is(err, svn.ErrRADAVRequestFailed) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("12-layer *url.Error chain lost APR dial error or ECONNREFUSED: %v", err)
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if strings.Contains(cur.Error(), tailSecret) {
			t.Fatalf("12-layer *url.Error chain leaked tail secret in %T: %v", cur, cur)
		}
	}
	assertNoSecretInChain(t, "12-layer *url.Error", err)

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"80-layer", buildDeepURLChain(80, syscall.ECONNREFUSED)},
		{"12-layer-nil-leaf", buildDeepURLChain(12, nil)},
	} {
		deepTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, tc.err
		})}}
		resp, err = deepTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
		drainAndClose(resp)
		if !errors.Is(err, svn.ErrRADAVRequestFailed) || strings.Contains(err.Error(), "%!s(<nil>)") {
			t.Fatalf("%s error = %v, want clean ErrRADAVRequestFailed", tc.name, err)
		}
		for cur := err; cur != nil; cur = errors.Unwrap(cur) {
			if strings.Contains(cur.Error(), tailSecret) {
				t.Fatalf("%s leaked tail secret in %T: %v", tc.name, cur, cur)
			}
		}
		assertNoSecretInChain(t, tc.name, err)
	}

	// 5) Proxy callback and httpproxy url.Parse failures (where net/url embeds
	//    invalid port ":proxy-password" inside url.Error.Err or truncates '#'
	//    before '@host') must convert to sanitized domain errors without
	//    retaining the parse failure cause, including in svn.Wrap and deep tails.
	for _, badProxyURL := range []string{
		"https://alice:" + proxySecret + "?rest@proxy.example.test/",
		"https://alice:" + proxySecret + "#rest@proxy.example.test/",
		"https://alice:" + proxySecret + "@proxy.example.test/%zz?tok=" + querySecret,
	} {
		proxyHTTPTransport := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				return url.Parse(badProxyURL)
			},
		}
		proxyTr := &transport{client: &http.Client{Transport: proxyHTTPTransport}}
		resp, err = proxyTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
		drainAndClose(resp)
		if !errors.Is(err, svn.ErrRADAVRequestFailed) {
			t.Fatalf("proxy url.Parse(%q) err = %v, want ErrRADAVRequestFailed", badProxyURL, err)
		}
		assertNoSecretInChain(t, "proxy url.Parse", err)

		// Also verify inside caller svn.Wrap and beyond maxSanitizedErrorDepth (12 layers).
		_, rawParseErr := url.Parse(badProxyURL)
		for _, wrappedCase := range []error{
			svn.Wrap(svn.ErrAuthnNoProvider, "proxy setup", rawParseErr),
			buildDeepURLChain(12, rawParseErr),
			errors.New("invalid proxy address \"" + badProxyURL + "\": " + rawParseErr.Error()),
		} {
			wrappedTr := &transport{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, wrappedCase
			})}}
			resp, err = wrappedTr.request(t.Context(), http.MethodGet, rawHref, nil, nil)
			drainAndClose(resp)
			if err == nil {
				t.Fatal("expected error from wrapped proxy parse failure")
			}
			for cur := err; cur != nil; cur = errors.Unwrap(cur) {
				if strings.Contains(cur.Error(), tailSecret) {
					t.Fatalf("wrapped proxy parse leaked tailSecret in %T: %v", cur, cur)
				}
			}
			assertNoSecretInChain(t, "wrapped proxy parse", err)
		}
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

func TestTransportAuthorityFilesTimeoutAndNilGuards(t *testing.T) {
	t.Parallel()

	// Windows drive letters must not be split on ':'.
	winGot := splitAuthorityFilesForOS(`C:\certs\ca1.pem;D:\certs\ca2.pem`, "windows")
	winWant := []string{`C:\certs\ca1.pem`, `D:\certs\ca2.pem`}
	if !slices.Equal(winGot, winWant) {
		t.Fatalf("windows splitAuthorityFiles = %#v, want %#v", winGot, winWant)
	}
	unixGot := splitAuthorityFilesForOS("/etc/ca1.pem:/etc/ca2.pem;/etc/ca3.pem", "linux")
	unixWant := []string{"/etc/ca1.pem", "/etc/ca2.pem", "/etc/ca3.pem"}
	if !slices.Equal(unixGot, unixWant) {
		t.Fatalf("unix splitAuthorityFiles = %#v, want %#v", unixGot, unixWant)
	}

	// Non-regular ssl-authority-files path (directory) is rejected cleanly.
	if _, err := readBoundedCertFile(t.TempDir()); !errors.Is(err, svn.ErrRADAVInvalidConfigValue) {
		t.Fatalf("directory cert file err = %v, want ErrRADAVInvalidConfigValue", err)
	}

	// Overflowing http-timeout is rejected rather than wrapping negative.
	settings := config.New()
	if err := settings.ApplyOverride("servers:global:http-timeout=9999999999999"); err != nil {
		t.Fatal(err)
	}
	if _, err := parseTransportConfig(settings, "example.test"); !errors.Is(err, svn.ErrRADAVInvalidConfigValue) {
		t.Fatalf("overflow http-timeout err = %v, want ErrRADAVInvalidConfigValue", err)
	}

	// drainAndClose(nil) and CheckRedirect with empty via / nil Response never panic.
	drainAndClose(nil)
	client := &http.Client{}
	(&transport{}).installRedirectPolicy(client)
	if err := client.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect(empty via) = %v, want ErrUseLastResponse", err)
	}

	// authRoundTripper nil request and nil credentials guards.
	rt := newAuthRoundTripper(http.DefaultTransport, nil).(*authRoundTripper)
	resp, err := rt.RoundTrip(nil)
	drainAndClose(resp)
	if !errors.Is(err, svn.ErrRADAVCreatingRequest) {
		t.Fatalf("RoundTrip(nil) = %v, want ErrRADAVCreatingRequest", err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.test/", nil)
	if err := rt.authorize(req, &authState{challenge: authChallenge{scheme: "basic"}}, false); !errors.Is(err, svn.ErrRANotAuthorized) {
		t.Fatalf("authorize(nil creds) = %v, want ErrRANotAuthorized", err)
	}

	// RFC 7230 §3.2.6 single-pass quoted-pair unescaping: `\\"` -> `\"`, `\\\\` -> `\\`.
	params := parseAuthParameters(`realm="a\\\"b", opaque="c\\\\d"`)
	if params["realm"] != `a\"b` || params["opaque"] != `c\\d` {
		t.Fatalf("parseAuthParameters = %#v, want realm=`a\\\"b` opaque=`c\\\\d`", params)
	}
}
