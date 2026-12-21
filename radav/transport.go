package radav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

type transport struct {
	client       *http.Client
	owned        *http.Transport
	pinnedOrigin atomic.Pointer[string]
}

func (transport *transport) pinOrigin(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse session origin %q: %w", rawURL, err)
	}
	origin := canonicalOrigin(parsed)
	if origin == "" {
		return fmt.Errorf("%w: invalid session origin %q", svn.ErrRAIllegalURL, rawURL)
	}
	transport.pinnedOrigin.Store(&origin)
	return nil
}

func (transport *transport) origin() string {
	if p := transport.pinnedOrigin.Load(); p != nil {
		return *p
	}
	return ""
}

func newTransport(callbacks *ra.Callbacks, host string) (*transport, error) {
	if callbacks != nil && callbacks.HTTP != nil {
		copyClient := *callbacks.HTTP
		t := &transport{client: &copyClient}
		t.installRedirectPolicy(&copyClient)
		if hasHTTPAuthProvider(callbacks) {
			copyClient.Transport = newAuthRoundTripper(copyClient.Transport, &callbacks.Auth)
		}
		return t, nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return newCustomDefaultTransport(callbacks, host)
	}
	httpTransport := base.Clone()
	client := &http.Client{Transport: httpTransport}
	t := &transport{client: client, owned: httpTransport}
	t.installRedirectPolicy(client)
	if callbacks == nil {
		return t, nil
	}
	servers := callbacks.Config
	if servers == nil {
		servers = &config.Config{}
	}
	proxyHost := servers.ServerOption(host, "http-proxy-host", "")
	if proxyHost == "" {
		proxyHost = servers.ServerOption(host, "proxy-host", "")
	}
	if proxyHost != "" {
		proxyPort := servers.ServerOption(host, "http-proxy-port", servers.ServerOption(host, "proxy-port", ""))
		proxyURL := &url.URL{Scheme: "http", Host: proxyHost}
		if proxyPort != "" {
			proxyURL.Host = proxyHost + ":" + proxyPort
		}
		username := servers.ServerOption(host, "http-proxy-username", servers.ServerOption(host, "proxy-username", ""))
		password := servers.ServerOption(host, "http-proxy-password", servers.ServerOption(host, "proxy-password", ""))
		if username != "" {
			proxyURL.User = url.UserPassword(username, password)
		}
		if !proxyExcluded(host, servers.ServerOption(host, "http-proxy-exceptions", "")) {
			httpTransport.Proxy = http.ProxyURL(proxyURL)
		}
	}
	if raw := servers.ServerOption(host, "http-timeout", ""); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 {
			return nil, fmt.Errorf("%w: invalid http-timeout %q", svn.ErrRADAVInvalidConfigValue, raw)
		}
		client.Timeout = time.Duration(seconds) * time.Second
	}
	if raw := servers.ServerOption(host, "http-max-connections", ""); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 1 {
			return nil, fmt.Errorf("%w: invalid http-max-connections %q", svn.ErrRADAVInvalidConfigValue, raw)
		}
		httpTransport.MaxConnsPerHost = count
		httpTransport.MaxIdleConnsPerHost = count
	}
	trustDefault, err := parseConfigBool(servers.ServerOption(host, "ssl-trust-default-ca", "yes"))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", svn.ErrRADAVInvalidConfigValue, err)
	}
	var roots *x509.CertPool
	if trustDefault {
		roots, _ = x509.SystemCertPool()
	}
	if roots == nil {
		roots = x509.NewCertPool()
	}
	for _, filename := range splitAuthorityFiles(servers.ServerOption(host, "ssl-authority-files", "")) {
		data, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("%w: no certificates in %s", svn.ErrRADAVInvalidConfigValue, filename)
		}
	}
	httpTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if hasSSLTrustProvider(callbacks) {
		verifier := &certificateVerifier{host: host, roots: roots, auth: &callbacks.Auth, accepted: make(map[string]uint32)}
		httpTransport.TLSClientConfig.InsecureSkipVerify = true
		httpTransport.TLSClientConfig.VerifyConnection = verifier.verifyConnection
		client.Transport = &trustRoundTripper{transport: httpTransport, verifier: verifier}
	}
	if hasHTTPAuthProvider(callbacks) {
		client.Transport = newAuthRoundTripper(client.Transport, &callbacks.Auth)
	}
	return t, nil
}

func newCustomDefaultTransport(callbacks *ra.Callbacks, host string) (*transport, error) {
	if http.DefaultTransport == nil {
		return nil, fmt.Errorf("%w: http.DefaultTransport is nil; supply an HTTP client via ra.Callbacks.HTTP", svn.ErrRADAVInvalidConfigValue)
	}
	client := &http.Client{Transport: http.DefaultTransport}
	t := &transport{client: client}
	t.installRedirectPolicy(client)
	if callbacks == nil {
		return t, nil
	}
	servers := callbacks.Config
	if servers == nil {
		servers = &config.Config{}
	}
	if raw := servers.ServerOption(host, "http-timeout", ""); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 {
			return nil, fmt.Errorf("%w: invalid http-timeout %q", svn.ErrRADAVInvalidConfigValue, raw)
		}
		client.Timeout = time.Duration(seconds) * time.Second
	}
	needsTransport, err := customDefaultNeedsTransport(callbacks, servers, host)
	if err != nil {
		return nil, err
	}
	if needsTransport {
		return nil, fmt.Errorf("%w: custom http.DefaultTransport (%T) does not support per-host HTTP/TLS settings; supply an HTTP client via ra.Callbacks.HTTP", svn.ErrRADAVInvalidConfigValue, http.DefaultTransport)
	}
	if hasHTTPAuthProvider(callbacks) {
		client.Transport = newAuthRoundTripper(client.Transport, &callbacks.Auth)
	}
	return t, nil
}

func customDefaultNeedsTransport(callbacks *ra.Callbacks, servers *config.Config, host string) (bool, error) {
	proxyHost := servers.ServerOption(host, "http-proxy-host", "")
	if proxyHost == "" {
		proxyHost = servers.ServerOption(host, "proxy-host", "")
	}
	needsTransport := proxyHost != "" && !proxyExcluded(host, servers.ServerOption(host, "http-proxy-exceptions", ""))
	if raw := servers.ServerOption(host, "http-max-connections", ""); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 1 {
			return false, fmt.Errorf("%w: invalid http-max-connections %q", svn.ErrRADAVInvalidConfigValue, raw)
		}
		needsTransport = true
	}
	trustDefault, err := parseConfigBool(servers.ServerOption(host, "ssl-trust-default-ca", "yes"))
	if err != nil {
		return false, fmt.Errorf("%w: %w", svn.ErrRADAVInvalidConfigValue, err)
	}
	if !trustDefault || len(splitAuthorityFiles(servers.ServerOption(host, "ssl-authority-files", ""))) > 0 || hasSSLTrustProvider(callbacks) {
		needsTransport = true
	}
	return needsTransport, nil
}

func hasHTTPAuthProvider(callbacks *ra.Callbacks) bool {
	return callbacks != nil && (len(callbacks.Auth.Providers) > 0 || callbacks.Auth.Prompt.Simple != nil || callbacks.Auth.DefaultPassword != nil)
}

const (
	sslNotYetValid = 1 << iota
	sslExpired
	sslCNMismatch
	sslUnknownCA
	sslOther = 0x40000000
)

type certificateTrustError struct {
	cause       error
	certificate *x509.Certificate
	failures    uint32
	host        string
}

func (err *certificateTrustError) Error() string { return err.cause.Error() }
func (err *certificateTrustError) Unwrap() error { return err.cause }

type certificateVerifier struct {
	host     string
	roots    *x509.CertPool
	auth     *auth.Baton
	mutex    sync.RWMutex
	accepted map[string]uint32
}

type trustRoundTripper struct {
	transport *http.Transport
	verifier  *certificateVerifier
}

func hasSSLTrustProvider(callbacks *ra.Callbacks) bool {
	return callbacks != nil && (len(callbacks.Auth.Providers) > 0 || callbacks.Auth.Prompt.SSLServerTrust != nil)
}

func (verifier *certificateVerifier) verifyConnection(state tls.ConnectionState) error {
	if len(state.PeerCertificates) == 0 {
		return &certificateTrustError{cause: errors.New("TLS peer sent no certificate"), failures: sslOther, host: state.ServerName}
	}
	leaf := state.PeerCertificates[0]
	if state.ServerName == "" {
		state.ServerName = verifier.host
	}
	key := certificateKey(state.ServerName, leaf)
	verifier.mutex.RLock()
	accepted := verifier.accepted[key]
	verifier.mutex.RUnlock()
	intermediates := x509.NewCertPool()
	for _, certificate := range state.PeerCertificates[1:] {
		intermediates.AddCert(certificate)
	}
	// Accepting an unknown CA must not also authorize a different hostname.
	opts := x509.VerifyOptions{Roots: verifier.roots, Intermediates: intermediates}
	var failures uint32
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		failures |= sslNotYetValid
		opts.CurrentTime = leaf.NotBefore
	}
	if now.After(leaf.NotAfter) {
		failures |= sslExpired
		opts.CurrentTime = leaf.NotAfter
	}
	_, err := leaf.Verify(opts)
	if err != nil {
		failures |= certificateFailures(err)
	}
	if mismatch := leaf.VerifyHostname(state.ServerName); mismatch != nil {
		failures |= sslCNMismatch
		if err == nil {
			err = mismatch
		}
	}
	if failures&^accepted == 0 {
		return nil
	}
	if err == nil {
		err = x509.CertificateInvalidError{Cert: leaf, Reason: x509.Expired}
	}
	return &certificateTrustError{cause: err, certificate: leaf, failures: failures, host: state.ServerName}
}

func (roundTripper *trustRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	// TLS omits SNI for IP literals. A redirected IP cannot use the original
	// host's fallback name or trust exceptions.
	if host := request.URL.Hostname(); request.URL.Scheme == "https" && host != roundTripper.verifier.host && net.ParseIP(host) != nil {
		transport := roundTripper.transport.Clone()
		transport.TLSClientConfig.InsecureSkipVerify = false
		transport.TLSClientConfig.VerifyConnection = nil
		transport.DisableKeepAlives = true
		return transport.RoundTrip(request)
	}
	response, err := roundTripper.transport.RoundTrip(request)
	var trustErr *certificateTrustError
	if err == nil || !errors.As(err, &trustErr) || trustErr.certificate == nil {
		return response, err
	}
	certificate := base64.StdEncoding.EncodeToString(trustErr.certificate.Raw)
	realm := serverRealm(request.URL)
	credentials, credentialErr := roundTripper.credentials(request.Context(), realm, certificate, trustErr.failures)
	if credentialErr != nil || credentials == nil || credentials.Failures&trustErr.failures != trustErr.failures {
		return nil, fmt.Errorf("%w: %v", svn.ErrRASerfSSLCertUntrusted, err)
	}
	key := certificateKey(trustErr.host, trustErr.certificate)
	roundTripper.verifier.mutex.Lock()
	roundTripper.verifier.accepted[key] = trustErr.failures
	roundTripper.verifier.mutex.Unlock()
	if credentials.MaySave && trustErr.failures&sslOther == 0 {
		credentials.Kind = auth.SSLServerTrust
		credentials.Realm = realm
		credentials.Certificate = certificate
		_ = roundTripper.verifier.auth.SaveCredentials(request.Context(), credentials)
	}
	retry := request.Clone(request.Context())
	if request.GetBody != nil {
		retry.Body, err = request.GetBody()
		if err != nil {
			return nil, err
		}
	}
	return roundTripper.transport.RoundTrip(retry)
}

func (roundTripper *trustRoundTripper) credentials(ctx context.Context, realm, certificate string, failures uint32) (*auth.Credentials, error) {
	for _, provider := range roundTripper.verifier.auth.Providers {
		credentials, err := provider.Get(ctx, auth.SSLServerTrust, realm, "")
		if err == nil && failures&sslOther == 0 && credentials != nil && credentials.Certificate == certificate && credentials.Failures&failures == failures {
			return credentials, nil
		}
		if err != nil && !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
			return nil, err
		}
	}
	if prompt := roundTripper.verifier.auth.Prompt.SSLServerTrust; prompt != nil {
		return prompt(ctx, realm, failures, certificate, !roundTripper.verifier.auth.NoAuthCache && failures&sslOther == 0)
	}
	return nil, svn.ErrAuthnCredsUnavailable
}

func certificateKey(host string, certificate *x509.Certificate) string {
	digest := sha256.Sum256(certificate.Raw)
	return strings.ToLower(host) + ":" + base64.RawStdEncoding.EncodeToString(digest[:])
}

func certificateFailures(err error) uint32 {
	var hostnameError x509.HostnameError
	if errors.As(err, &hostnameError) {
		return sslCNMismatch
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return sslUnknownCA
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		switch invalid.Reason {
		case x509.Expired:
			now := time.Now()
			if now.Before(invalid.Cert.NotBefore) {
				return sslNotYetValid
			}
			return sslExpired
		}
	}
	return sslOther
}

func parseConfigBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes", "true", "on", "1":
		return true, nil
	case "no", "false", "off", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", value)
	}
}

func proxyExcluded(host, patterns string) bool {
	for _, pattern := range strings.FieldsFunc(patterns, func(value rune) bool { return value == ',' || value == ' ' || value == '\t' }) {
		matched, err := filepath.Match(strings.ToLower(pattern), strings.ToLower(host))
		if err == nil && matched {
			return true
		}
	}
	return false
}

func canFollowDiscoveryRedirect(request, previous *http.Request, viaCount int) bool {
	if previous.Method != http.MethodOptions || request.Response.StatusCode != http.StatusMovedPermanently || viaCount >= 3 || request.URL.User != nil {
		return false
	}
	return !strings.EqualFold(previous.URL.Scheme, "https") || strings.EqualFold(request.URL.Scheme, "https")
}

func (transport *transport) installRedirectPolicy(client *http.Client) {
	policy := client.CheckRedirect
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		// Once session discovery finishes, C ra_serf pins all traffic to the
		// session's serf_connection_t and treats any 30x as SVN_ERR_RA_DAV_RELOCATED.
		previous := via[len(via)-1]
		if transport.origin() != "" || !canFollowDiscoveryRedirect(request, previous, len(via)) {
			return http.ErrUseLastResponse
		}
		for _, prior := range via {
			if prior.URL.String() == request.URL.String() {
				return svn.NewError(svn.ErrClientCycleDetected, fmt.Sprintf("Redirect cycle detected for URL '%s'", request.URL))
			}
		}
		request.Method = previous.Method
		request.ContentLength = previous.ContentLength
		if previous.GetBody != nil {
			body, err := previous.GetBody()
			if err != nil {
				return err
			}
			request.Body = body
			request.GetBody = previous.GetBody
		}
		if policy != nil {
			return policy(request, via)
		}
		return nil
	}
}

func splitAuthorityFiles(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ':' || r == ';' })
}

func (transport *transport) request(ctx context.Context, method, rawURL string, body []byte, headers http.Header) (*http.Response, error) {
	getBody := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return transport.requestBody(ctx, method, rawURL, getBody, int64(len(body)), headers)
}

func (transport *transport) requestFile(ctx context.Context, method, rawURL, filename string, headers http.Header) (*http.Response, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}
	getBody := func() (io.ReadCloser, error) { return os.Open(filename) }
	return transport.requestBody(ctx, method, rawURL, getBody, info.Size(), headers)
}

func (transport *transport) requestBody(ctx context.Context, method, rawURL string, getBody func() (io.ReadCloser, error), length int64, headers http.Header) (*http.Response, error) {
	body := io.ReadCloser(http.NoBody)
	var err error
	if length != 0 {
		body, err = getBody()
		if err != nil {
			return nil, err
		}
	} else {
		getBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		_ = body.Close()
		return nil, fmt.Errorf("%w: %w", svn.ErrRADAVCreatingRequest, err)
	}
	if pinned := transport.origin(); pinned != "" && canonicalOrigin(request.URL) != pinned {
		_ = body.Close()
		return nil, fmt.Errorf("%w: cross-origin DAV request %q (session pinned to %s)", svn.ErrRAIllegalURL, rawURL, pinned)
	}
	request.ContentLength = length
	request.GetBody = getBody
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set(davxml.DAVHeader, davxml.DAVSVN+"svn/depth, "+davxml.DAVSVN+"svn/mergeinfo")
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response, err := transport.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var redirect *svn.Error
		if errors.As(err, &redirect) {
			return nil, redirect
		}
		return nil, fmt.Errorf("%w: %v", svn.ErrRADAVRequestFailed, err)
	}
	return response, nil
}

const maxDrainBytes = 64 << 10

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, body, maxDrainBytes)
	_ = body.Close()
}
