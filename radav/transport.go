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
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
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
		// Never wrap *url.Error with %w: url.Error.URL holds the unredacted rawURL.
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid session origin %q", sanitizeTransportURL(rawURL)))
	}
	origin := canonicalOrigin(parsed)
	if origin == "" {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid session origin %q", sanitizeTransportURL(rawURL)))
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

const (
	defaultMaxIdleConnsPerHost = max(8, skeltaPrefetchWorkers*2)
	maxDiscoveryRedirects      = 3
	maxCertAuthorityBytes      = 16 << 20
)

type parsedTransportConfig struct {
	proxyURL       *url.URL
	timeout        time.Duration
	maxConnections int
	trustDefault   bool
	authorityFiles []string
}

func parseProxyURL(servers *config.Config, host string) *url.URL {
	proxyHost := servers.ServerOption(host, "http-proxy-host", "")
	if proxyHost == "" {
		proxyHost = servers.ServerOption(host, "proxy-host", "")
	}
	if proxyHost == "" || proxyExcluded(host, servers.ServerOption(host, "http-proxy-exceptions", "")) {
		return nil
	}
	proxyPort := servers.ServerOption(host, "http-proxy-port", servers.ServerOption(host, "proxy-port", ""))
	proxyURL := &url.URL{Scheme: "http", Host: proxyHost}
	if proxyPort != "" {
		proxyURL.Host = net.JoinHostPort(strings.Trim(proxyHost, "[]"), proxyPort)
	}
	username := servers.ServerOption(host, "http-proxy-username", servers.ServerOption(host, "proxy-username", ""))
	password := servers.ServerOption(host, "http-proxy-password", servers.ServerOption(host, "proxy-password", ""))
	if username != "" {
		proxyURL.User = url.UserPassword(username, password)
	}
	return proxyURL
}

func parseTransportConfig(servers *config.Config, host string) (parsedTransportConfig, error) {
	if servers == nil {
		servers = &config.Config{}
	}
	parsed := parsedTransportConfig{proxyURL: parseProxyURL(servers, host)}
	if raw := servers.ServerOption(host, "http-timeout", ""); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 || int64(seconds) > int64(math.MaxInt64/time.Second) {
			return parsed, svn.NewError(svn.ErrRADAVInvalidConfigValue, fmt.Sprintf("invalid http-timeout %q", raw))
		}
		parsed.timeout = time.Duration(seconds) * time.Second
	}
	if raw := servers.ServerOption(host, "http-max-connections", ""); raw != "" {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 1 {
			return parsed, svn.NewError(svn.ErrRADAVInvalidConfigValue, fmt.Sprintf("invalid http-max-connections %q", raw))
		}
		parsed.maxConnections = count
	}
	var err error
	rawTrustDefault := servers.ServerOption(host, "ssl-trust-default-ca", "yes")
	if strings.TrimSpace(rawTrustDefault) == "" {
		return parsed, svn.Wrap(svn.ErrRADAVInvalidConfigValue, "", errors.New(`invalid boolean ""`))
	}
	parsed.trustDefault, err = config.ParseBool(rawTrustDefault, true)
	if err != nil {
		return parsed, svn.Wrap(svn.ErrRADAVInvalidConfigValue, "", err)
	}
	parsed.authorityFiles = splitAuthorityFiles(servers.ServerOption(host, "ssl-authority-files", ""))
	return parsed, nil
}

func (p parsedTransportConfig) requiresHTTPTransport(callbacks *ra.Callbacks) bool {
	return p.proxyURL != nil || p.maxConnections > 0 || !p.trustDefault || len(p.authorityFiles) > 0 || hasSSLTrustProvider(callbacks)
}

func readBoundedCertFile(filename string) ([]byte, error) {
	file, err := os.Open(filename) //nolint:gosec // operator-configured ssl-authority-files path
	if err != nil {
		return nil, fmt.Errorf("read ssl authority file %s: %w", filename, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat ssl authority file %s: %w", filename, err)
	}
	if !info.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrRADAVInvalidConfigValue, fmt.Sprintf("ssl authority path %s is not a regular file", filename))
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCertAuthorityBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read ssl authority file %s: %w", filename, err)
	}
	if len(data) > maxCertAuthorityBytes {
		return nil, svn.NewError(svn.ErrRADAVInvalidConfigValue, fmt.Sprintf("ssl authority file %s exceeds %d bytes", filename, maxCertAuthorityBytes))
	}
	return data, nil
}

func loadCertRoots(parsed parsedTransportConfig) (*x509.CertPool, error) {
	var roots *x509.CertPool
	if parsed.trustDefault {
		roots, _ = x509.SystemCertPool()
	}
	if roots == nil {
		roots = x509.NewCertPool()
	}
	for _, filename := range parsed.authorityFiles {
		data, err := readBoundedCertFile(filename)
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, svn.NewError(svn.ErrRADAVInvalidConfigValue, "no certificates in "+filename)
		}
	}
	return roots, nil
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
	httpTransport.MaxIdleConnsPerHost = max(httpTransport.MaxIdleConnsPerHost, defaultMaxIdleConnsPerHost)
	client := &http.Client{Transport: httpTransport}
	t := &transport{client: client, owned: httpTransport}
	t.installRedirectPolicy(client)
	if callbacks == nil {
		return t, nil
	}
	parsed, err := parseTransportConfig(callbacks.Config, host)
	if err != nil {
		return nil, err
	}
	if parsed.proxyURL != nil {
		httpTransport.Proxy = http.ProxyURL(parsed.proxyURL)
	}
	client.Timeout = parsed.timeout
	if parsed.maxConnections > 0 {
		httpTransport.MaxConnsPerHost = parsed.maxConnections
		httpTransport.MaxIdleConnsPerHost = parsed.maxConnections
	}
	roots, err := loadCertRoots(parsed)
	if err != nil {
		return nil, err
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
		return nil, svn.NewError(svn.ErrRADAVInvalidConfigValue, "http.DefaultTransport is nil; supply an HTTP client via ra.Callbacks.HTTP")
	}
	client := &http.Client{Transport: http.DefaultTransport}
	t := &transport{client: client}
	t.installRedirectPolicy(client)
	if callbacks == nil {
		return t, nil
	}
	parsed, err := parseTransportConfig(callbacks.Config, host)
	if err != nil {
		return nil, err
	}
	client.Timeout = parsed.timeout
	if parsed.requiresHTTPTransport(callbacks) {
		return nil, svn.NewError(svn.ErrRADAVInvalidConfigValue, fmt.Sprintf("custom http.DefaultTransport (%T) does not support per-host HTTP/TLS settings; supply an HTTP client via ra.Callbacks.HTTP", http.DefaultTransport))
	}
	if hasHTTPAuthProvider(callbacks) {
		client.Transport = newAuthRoundTripper(client.Transport, &callbacks.Auth)
	}
	return t, nil
}

func hasHTTPAuthProvider(callbacks *ra.Callbacks) bool {
	return callbacks != nil && (len(callbacks.Auth.Providers) > 0 || callbacks.Auth.Prompt.Simple != nil || callbacks.Auth.DefaultPassword != nil)
}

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
		return &certificateTrustError{cause: errors.New("TLS peer sent no certificate"), failures: auth.SSLTrustOther, host: state.ServerName}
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
		failures |= auth.SSLTrustNotYetValid
		opts.CurrentTime = leaf.NotBefore
	}
	if now.After(leaf.NotAfter) {
		failures |= auth.SSLTrustExpired
		opts.CurrentTime = leaf.NotAfter
	}
	_, err := leaf.Verify(opts)
	if err != nil {
		failures |= certificateFailures(err)
	}
	if mismatch := leaf.VerifyHostname(state.ServerName); mismatch != nil {
		failures |= auth.SSLTrustCNMismatch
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
	transport := roundTripper.transport
	// TLS omits SNI for IP literals. A redirected IP cannot use the original
	// host's fallback name or trust exceptions.
	if host := request.URL.Hostname(); request.URL.Scheme == "https" && host != roundTripper.verifier.host && net.ParseIP(host) != nil {
		transport = transport.Clone()
		transport.TLSClientConfig.InsecureSkipVerify = false
		transport.TLSClientConfig.VerifyConnection = nil
		transport.DisableKeepAlives = true
	}
	response, err := transport.RoundTrip(request)
	var trustErr *certificateTrustError
	if transport != roundTripper.transport || err == nil || !errors.As(err, &trustErr) || trustErr.certificate == nil {
		return response, err //nolint:wrapcheck // net/http checks for a concrete tls.RecordHeaderError to report scheme mismatches.
	}
	certificate := base64.StdEncoding.EncodeToString(trustErr.certificate.Raw)
	realm := serverRealm(request.URL)
	credentials, credentialErr := roundTripper.credentials(request.Context(), realm, certificate, trustErr.failures)
	if credentialErr != nil || credentials == nil || credentials.Failures&trustErr.failures != trustErr.failures {
		return nil, svn.Wrap(svn.ErrRASerfSSLCertUntrusted, "", err)
	}
	key := certificateKey(trustErr.host, trustErr.certificate)
	roundTripper.verifier.mutex.Lock()
	roundTripper.verifier.accepted[key] = trustErr.failures
	roundTripper.verifier.mutex.Unlock()
	if credentials.MaySave && trustErr.failures&auth.SSLTrustOther == 0 {
		credentials.Kind = auth.SSLServerTrust
		credentials.Realm = realm
		credentials.Certificate = certificate
		_ = roundTripper.verifier.auth.SaveCredentials(request.Context(), credentials)
	}
	if request.Body != nil && request.GetBody == nil {
		return nil, svn.NewError(svn.ErrRADAVCreatingRequest, "TLS retry request body is not replayable")
	}
	retry := request.Clone(request.Context())
	if err := replayRequestBody(retry, request.GetBody); err != nil {
		return nil, err
	}
	return roundTripper.transport.RoundTrip(retry) //nolint:wrapcheck // Preserve net/http's tls.RecordHeaderError check on retry.
}

func (roundTripper *trustRoundTripper) credentials(ctx context.Context, realm, certificate string, failures uint32) (*auth.Credentials, error) {
	for _, provider := range roundTripper.verifier.auth.Providers {
		credentials, err := provider.Get(ctx, auth.SSLServerTrust, realm, "")
		if err == nil && failures&auth.SSLTrustOther == 0 && credentials != nil && credentials.Certificate == certificate && credentials.Failures&failures == failures {
			return credentials, nil
		}
		if err != nil && !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
			return nil, err
		}
	}
	if prompt := roundTripper.verifier.auth.Prompt.SSLServerTrust; prompt != nil {
		return prompt(ctx, realm, failures, certificate, !roundTripper.verifier.auth.NoAuthCache && failures&auth.SSLTrustOther == 0)
	}
	return nil, svn.ErrAuthnCredsUnavailable
}

func certificateKey(host string, certificate *x509.Certificate) string {
	digest := sha256.Sum256(certificate.Raw)
	return strings.ToLower(host) + ":" + base64.RawStdEncoding.EncodeToString(digest[:])
}

func certificateFailures(err error) uint32 {
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return auth.SSLTrustCNMismatch
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return auth.SSLTrustUnknownCA
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired {
		if time.Now().Before(invalid.Cert.NotBefore) {
			return auth.SSLTrustNotYetValid
		}
		return auth.SSLTrustExpired
	}
	return auth.SSLTrustOther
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

func hasSafeDiscoveryRedirectTarget(rawLocation string, resolved *url.URL) bool {
	if rawLocation == "" || strings.ContainsAny(rawLocation, "?#") || resolved.ForceQuery || resolved.RawQuery != "" || resolved.Fragment != "" {
		return false
	}
	if _, ok := normalizeURLPath(resolved.EscapedPath()); !ok {
		return false
	}
	// Inspect the raw Location header too because net/http's ResolveReference
	// collapses unescaped '..' segments before invoking CheckRedirect.
	locURL, err := url.Parse(rawLocation)
	if err != nil || containsEncodedSlash(locURL.EscapedPath()) {
		return false
	}
	decodedLoc, err := url.PathUnescape(locURL.EscapedPath())
	if err != nil || strings.Contains(decodedLoc, "//") {
		return false
	}
	return isSafeCanonicalRelpath(strings.Trim(decodedLoc, "/"))
}

func canFollowDiscoveryRedirect(request, previous *http.Request, viaCount int) bool {
	if previous.Method != http.MethodOptions || request.Response.StatusCode != http.StatusMovedPermanently || viaCount >= maxDiscoveryRedirects || request.URL.User != nil {
		return false
	}
	if !hasSafeDiscoveryRedirectTarget(request.Response.Header.Get("Location"), request.URL) {
		return false
	}
	return !strings.EqualFold(previous.URL.Scheme, "https") || strings.EqualFold(request.URL.Scheme, "https")
}

func (transport *transport) installRedirectPolicy(client *http.Client) {
	policy := client.CheckRedirect
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) == 0 || request == nil || request.Response == nil {
			return http.ErrUseLastResponse
		}
		// Once session discovery finishes, C ra_serf pins all traffic to the
		// session's serf_connection_t and treats any 30x as SVN_ERR_RA_DAV_RELOCATED.
		previous := via[len(via)-1]
		if transport.origin() != "" || !canFollowDiscoveryRedirect(request, previous, len(via)) {
			return http.ErrUseLastResponse
		}
		for _, prior := range via {
			if prior.URL.String() == request.URL.String() {
				return svn.NewError(svn.ErrClientCycleDetected, fmt.Sprintf("Redirect cycle detected for URL '%s'", sanitizeTransportURL(request.URL.String())))
			}
		}
		request.Method = previous.Method
		request.ContentLength = previous.ContentLength
		if err := replayRequestBody(request, previous.GetBody); err != nil {
			return err
		}
		if policy != nil {
			return policy(request, via)
		}
		return nil
	}
}

// Retain the body factory for subsequent authentication retries or redirects.
func replayRequestBody(request *http.Request, getBody func() (io.ReadCloser, error)) error {
	if getBody == nil {
		return nil
	}
	body, err := getBody()
	if err != nil {
		return err
	}
	request.Body = body
	request.GetBody = getBody
	return nil
}

// splitAuthorityFiles splits Subversion's ssl-authority-files option.
// Subversion documents ';' as the cross-platform separator; ':' is also
// accepted on non-Windows systems without breaking Windows drive letters
// such as C:\certs\ca.pem.
func splitAuthorityFiles(value string) []string {
	return splitAuthorityFilesForOS(value, runtime.GOOS)
}

func splitAuthorityFilesForOS(value, goos string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ';' || (goos != "windows" && r == ':')
	})
}

const davClientCapabilitiesHeader = davxml.DAVSVN + "svn/depth, " + davxml.DAVSVN + "svn/mergeinfo"

func noBodyGetter() (io.ReadCloser, error) { return http.NoBody, nil }

func (transport *transport) request(ctx context.Context, method, rawURL string, body []byte, headers http.Header) (*http.Response, error) {
	if len(body) == 0 {
		return transport.requestBody(ctx, method, rawURL, noBodyGetter, 0, headers)
	}
	getBody := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return transport.requestBody(ctx, method, rawURL, getBody, int64(len(body)), headers)
}

func (transport *transport) requestSpill(ctx context.Context, method, rawURL string, buf *spillbuf.Buffer, headers http.Header) (*http.Response, error) {
	return transport.requestBody(ctx, method, rawURL, buf.OpenReader, buf.Size(), headers)
}

func (transport *transport) requestBody(ctx context.Context, method, rawURL string, getBody func() (io.ReadCloser, error), length int64, headers http.Header) (*http.Response, error) {
	if transport == nil || transport.client == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	body := io.ReadCloser(http.NoBody)
	var err error
	if length != 0 {
		body, err = getBody()
		if err != nil {
			return nil, err
		}
	} else {
		getBody = noBodyGetter
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		_ = body.Close()
		return nil, svn.NewError(svn.ErrRADAVCreatingRequest, fmt.Sprintf("invalid DAV request URL %q", sanitizeTransportURL(rawURL)))
	}
	if pinned := transport.origin(); pinned != "" && canonicalOrigin(request.URL) != pinned {
		_ = body.Close()
		return nil, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("cross-origin DAV request %q (session pinned to %s)", sanitizeTransportURL(rawURL), pinned))
	}
	request.ContentLength = length
	request.GetBody = getBody
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set(davxml.DAVHeader, davClientCapabilitiesHeader)
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response, err := transport.client.Do(request)
	if err != nil {
		return nil, wrapClientDoError(ctx, err)
	}
	return response, nil
}

const (
	maxSanitizedErrorDepth     = 8
	maxSanitizedErrorNodes     = 64
	maxSanitizedErrorTextBytes = 16 << 10
	maxCleanOperationBytes     = 256
	locationParseErrPrefix     = "failed to parse Location header "
	invalidProxyAddrPrefix     = "invalid proxy address "
	invalidPortErrSubstring    = "invalid port \""
	urlErrorParseOp            = "parse"
)

var (
	errTruncatedURLErrorChain  = errors.New("nested URL error chain truncated")
	errSanitizedTransportCause = errors.New("HTTP transport error")
)

type multiUnwrapper interface {
	Unwrap() []error
}

func topSVNError(err error) (*svn.Error, bool) {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if _, isMulti := cur.(multiUnwrapper); isMulti {
			return nil, false
		}
		if svnErr, ok := cur.(*svn.Error); ok { //nolint:errorlint // walk single-parent chain before any multi-error fork
			return svnErr, true
		}
	}
	return nil, false
}

// wrapClientDoError sanitizes every reachable error node along immediate
// single- and multi-unwrap edges before extracting *svn.Error or APR dial
// codes, ensuring URL/proxy credentials, query tokens, and fragments never leak
// while preserving joined sentinels, *svn.Error codes, and typed causes.
func wrapClientDoError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	budget := maxSanitizedErrorNodes
	_, err = sanitizeErrorNode(err, 0, &budget)
	if svnErr, ok := topSVNError(err); ok {
		return svnErr
	}
	if dialErr := ra.DialError(err, "Error running context", "nodename nor servname provided, or not known"); dialErr != nil {
		return dialErr
	}
	return svn.Wrap(svn.ErrRADAVRequestFailed, "", err)
}

// sanitizeMultiError visits at most *budget child nodes and never calls
// Error() on the original multi-error wrapper, preventing exponential formatting
// on diamond DAGs such as repeated errors.Join(e, e) while discarding any outer
// wrapper text by rebuilding from sanitized children.
func sanitizeMultiError(children []error, depth int, budget *int) (bool, error) {
	capHint := min(len(children), max(1, *budget))
	rebuilt := make([]error, 0, capHint)
	for _, child := range children {
		if child == nil {
			continue
		}
		if *budget <= 0 {
			rebuilt = append(rebuilt, errTruncatedURLErrorChain)
			break
		}
		_, sanChild := sanitizeErrorNode(child, depth+1, budget)
		if sanChild != nil {
			rebuilt = append(rebuilt, sanChild)
		}
	}
	if len(rebuilt) == 0 {
		return true, errTruncatedURLErrorChain
	}
	return true, errors.Join(rebuilt...)
}

func isCleanSanitizedURL(u string) bool {
	if u == "" || len(u) > maxSanitizedErrorTextBytes || strings.IndexByte(u, ' ') >= 0 || hasControlOrKnownParseLeak(u) {
		return false
	}
	if strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") {
		return !strings.ContainsAny(u, ":@?#")
	}
	return isAlreadySanitizedURLToken(u)
}

func sanitizeTransportURL(raw string) string {
	if raw == "" {
		return ""
	}
	if len(raw) > maxSanitizedErrorTextBytes {
		return "<truncated>"
	}
	san := ra.SanitizeURL(raw)
	if !isCleanSanitizedURL(san) {
		return "<redacted>"
	}
	return san
}

func sanitizeURLNode(urlErr *url.Error, depth int, budget *int) (bool, error) {
	if urlErr.Op == urlErrorParseOp {
		return true, svn.NewError(svn.ErrRADAVRequestFailed, "invalid HTTP transport URL")
	}
	if urlErr.Err == nil {
		return true, errTruncatedURLErrorChain
	}
	childChanged, sanChild := sanitizeErrorNode(urlErr.Err, depth+1, budget)
	if depth >= maxSanitizedErrorDepth {
		return true, sanChild
	}
	sanOp := urlErr.Op
	if !isCleanOperationName(sanOp) {
		sanOp = "HTTP"
	}
	sanURL := sanitizeTransportURL(urlErr.URL)
	if !childChanged && sanOp == urlErr.Op && sanURL == urlErr.URL {
		return false, urlErr
	}
	cloned := *urlErr
	cloned.Op = sanOp
	cloned.URL = sanURL
	cloned.Err = sanChild
	return true, &cloned
}

// isCleanOperationName reports whether op contains only benign operation/method
// characters ([A-Za-z0-9_. -]), rejecting ':', '/', '@', '?', '#', quotes, and
// control characters so URLs or credentials placed in url.Error.Op,
// net.OpError.Op/Net, or os.SyscallError.Syscall never survive in diagnostics.
func isCleanOperationName(op string) bool {
	if len(op) > maxCleanOperationBytes {
		return false
	}
	for i := range len(op) {
		b := op[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != ' ' && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

func isCleanEndpointString(s string) bool {
	if len(s) > maxCleanOperationBytes {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if b <= ' ' || b >= 0x7f || b == '/' || b == '@' || b == '?' || b == '#' || b == '\'' || b == '"' {
			return false
		}
	}
	return isCleanHostPort(s)
}

func isCleanNetAddr(addr net.Addr) bool {
	if addr == nil {
		return true
	}
	return isCleanOperationName(addr.Network()) && isCleanEndpointString(addr.String())
}

func isDecimalDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isCleanHostPort(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return false
		}
		rest := hostPort[closeIdx+1:]
		return rest == "" || (rest[0] == ':' && isDecimalDigits(rest[1:]))
	}
	host, port, hasColon := strings.Cut(hostPort, ":")
	if host == "" {
		return false
	}
	return !hasColon || isDecimalDigits(port)
}

func isValidSchemeToken(scheme string) bool {
	if scheme == "" {
		return false
	}
	for i := range len(scheme) {
		b := scheme[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && (b < '0' || b > '9') && b != '+' && b != '-' && b != '.' {
			return false
		}
	}
	return true
}

func isAlreadySanitizedURLToken(tok string) bool {
	trimmed := strings.TrimRight(tok, ",;)")
	if len(trimmed) >= 2 && (trimmed[0] == '\'' || trimmed[0] == '"') {
		trimmed = strings.TrimSuffix(trimmed, ":")
	}
	u := strings.Trim(trimmed, "'\"")
	if u == "" || strings.ContainsAny(u, "?#") || ra.SanitizeURL(u) != u {
		return false
	}
	scheme, rest, hasSep := strings.Cut(u, "://")
	if !hasSep || !isValidSchemeToken(scheme) || strings.HasPrefix(rest, "/") {
		return false
	}
	authPart, _, _ := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(authPart, '@'); at >= 0 {
		_, pass, hasColon := strings.Cut(authPart[:at], ":")
		if !hasColon || pass != "xxxxx" {
			return false
		}
		authPart = authPart[at+1:]
	}
	return isCleanHostPort(authPart)
}

func hasControlOrKnownParseLeak(s string) bool {
	if strings.Contains(s, invalidProxyAddrPrefix) ||
		strings.Contains(s, locationParseErrPrefix) ||
		strings.Contains(s, invalidPortErrSubstring) {
		return true
	}
	for i := range len(s) {
		if s[i] < ' ' || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// isCleanDiagnosticMessage reports whether msg is within
// maxSanitizedErrorTextBytes and contains no URL query/fragment tokens, control
// bytes, known proxy/redirect/port parse leaks, schemeless userinfo, or
// unmasked URL credentials. Already-sanitized URL tokens (such as "Repository
// moved to 'https://alice:xxxxx@other.example/moved'") are kept.
func isCleanDiagnosticMessage(msg string) bool {
	if len(msg) > maxSanitizedErrorTextBytes || hasControlOrKnownParseLeak(msg) {
		return false
	}
	if !strings.Contains(msg, ":/") && !strings.ContainsAny(msg, "@?#") {
		return true
	}
	if strings.ContainsAny(msg, "?#") {
		return false
	}
	for tok := range strings.SplitSeq(msg, " ") {
		if tok == "" || (!strings.Contains(tok, ":/") && strings.IndexByte(tok, '@') < 0) {
			continue
		}
		if !isAlreadySanitizedURLToken(tok) {
			return false
		}
	}
	return true
}

func defaultSanitizedDNSErrText(isNotFound bool) string {
	if isNotFound {
		return "no such host"
	}
	return "DNS lookup failed"
}

func sanitizeDNSField(raw, fallback string) string {
	if raw == "" {
		return ""
	}
	if len(raw) > maxSanitizedErrorTextBytes {
		return fallback
	}
	san := ra.SanitizeURL(raw)
	if !isCleanDiagnosticMessage(san) {
		return fallback
	}
	return san
}

func sanitizeDNSErrText(errText string, isNotFound bool) string {
	if directErr := matchDirectMessageText(errText); directErr != nil {
		return directErr.Message
	}
	if !isCleanDiagnosticMessage(errText) {
		return defaultSanitizedDNSErrText(isNotFound)
	}
	return errText
}

// sanitizeDNSNode sanitizes net.DNSError's cached Err string alongside
// UnwrapErr, Name, and Server (since net.DNSError.Error() formats Err rather
// than UnwrapErr.Error(), and custom/DoH resolvers may cache URL-bearing error
// strings or endpoint URLs there).
func sanitizeDNSNode(dnsErr *net.DNSError, depth int, budget *int) (bool, error) {
	sanName := sanitizeDNSField(dnsErr.Name, "<redacted>")
	sanServer := sanitizeDNSField(dnsErr.Server, "")
	if dnsErr.UnwrapErr == nil {
		sanErr := sanitizeDNSErrText(dnsErr.Err, dnsErr.IsNotFound)
		if sanErr == dnsErr.Err && sanName == dnsErr.Name && sanServer == dnsErr.Server {
			return false, dnsErr
		}
		cloned := *dnsErr
		cloned.Name = sanName
		cloned.Server = sanServer
		cloned.Err = sanErr
		return true, &cloned
	}
	childChanged, sanChild := sanitizeErrorNode(dnsErr.UnwrapErr, depth+1, budget)
	sanErr := errTruncatedURLErrorChain.Error()
	if sanChild != nil {
		sanErr = sanitizeDNSErrText(sanChild.Error(), dnsErr.IsNotFound)
	}
	if !childChanged && sanErr == dnsErr.Err && sanName == dnsErr.Name && sanServer == dnsErr.Server {
		return false, dnsErr
	}
	cloned := *dnsErr
	cloned.Name = sanName
	cloned.Server = sanServer
	cloned.UnwrapErr = sanChild
	cloned.Err = sanErr
	return true, &cloned
}

func sanitizeSVNMessage(msg string) (bool, string) {
	if msg == "" {
		return false, ""
	}
	if directErr := matchDirectMessageText(msg); directErr != nil {
		return true, directErr.Message
	}
	if isCleanDiagnosticMessage(msg) {
		return false, msg
	}
	return true, ""
}

func sanitizeSVNNode(svnErr *svn.Error, depth int, budget *int) (bool, error) {
	msgChanged, sanMsg := sanitizeSVNMessage(svnErr.Message)
	var (
		childChanged bool
		sanChild     error
	)
	if svnErr.Child != nil {
		childChanged, sanChild = sanitizeErrorNode(svnErr.Child, depth+1, budget)
	}
	if !msgChanged && !childChanged {
		return false, svnErr
	}
	cloned := *svnErr
	cloned.Message = sanMsg
	cloned.Child = sanChild
	return true, &cloned
}

func hasCleanWrapperFields(err error) bool {
	switch typed := err.(type) { //nolint:errorlint // inspecting concrete wrapper node on immediate unwrap walk
	case *net.OpError:
		return isCleanOperationName(typed.Op) &&
			isCleanOperationName(typed.Net) &&
			isCleanNetAddr(typed.Source) &&
			isCleanNetAddr(typed.Addr)
	case *os.SyscallError:
		return isCleanOperationName(typed.Syscall)
	case *tls.CertificateVerificationError, x509.SystemRootsError:
		return true
	case *certificateTrustError:
		return typed.host == "" || isCleanEndpointString(typed.host)
	default:
		return false
	}
}

func cloneKnownSingleWrapper(err, sanNext error) error {
	switch typed := err.(type) { //nolint:errorlint // cloning concrete wrapper node on immediate unwrap walk
	case *net.OpError:
		cloned := *typed
		cloned.Err = sanNext
		return &cloned
	case *os.SyscallError:
		cloned := *typed
		cloned.Err = sanNext
		return &cloned
	case *tls.CertificateVerificationError:
		cloned := *typed
		cloned.Err = sanNext
		return &cloned
	case x509.SystemRootsError:
		typed.Err = sanNext
		return typed
	case *certificateTrustError:
		cloned := *typed
		cloned.cause = sanNext
		return &cloned
	default:
		return sanNext
	}
}

func sanitizeSingleWrapper(err, next error, depth int, budget *int) (bool, error) {
	nextChanged, sanNext := sanitizeErrorNode(next, depth+1, budget)
	// Never call err.Error() on a wrapper node (which would format arbitrary
	// original subtrees outside *budget). Unknown wrapper types — or known
	// stdlib/TLS wrappers whose own fields (Op, Net, Source, Addr, Syscall, host)
	// carry unsafe text — are discarded in favor of the sanitized child sanNext.
	if !hasCleanWrapperFields(err) {
		return true, sanNext
	}
	if !nextChanged {
		return false, err
	}
	return true, cloneKnownSingleWrapper(err, sanNext)
}

func sanitizeErrorNode(err error, depth int, budget *int) (bool, error) {
	if err == nil {
		return false, nil
	}
	if *budget <= 0 {
		return true, errTruncatedURLErrorChain
	}
	*budget--
	if multi, ok := err.(multiUnwrapper); ok {
		return sanitizeMultiError(multi.Unwrap(), depth, budget)
	}
	if svnErr, ok := err.(*svn.Error); ok { //nolint:errorlint // inspecting current node on immediate unwrap walk
		return sanitizeSVNNode(svnErr, depth, budget)
	}
	if urlErr, ok := err.(*url.Error); ok { //nolint:errorlint // inspecting current node on immediate unwrap walk
		return sanitizeURLNode(urlErr, depth, budget)
	}
	if dnsErr, ok := err.(*net.DNSError); ok { //nolint:errorlint // inspecting concrete *net.DNSError node on immediate unwrap walk
		return sanitizeDNSNode(dnsErr, depth, budget)
	}
	if next := errors.Unwrap(err); next != nil {
		return sanitizeSingleWrapper(err, next, depth, budget)
	}
	msg := err.Error()
	if directErr := matchDirectMessageText(msg); directErr != nil {
		return true, directErr
	}
	if !isCleanDiagnosticMessage(msg) {
		return true, errSanitizedTransportCause
	}
	return false, err
}

func relocatedFromLocationSuffix(after string) *svn.Error {
	if len(after) > maxSanitizedErrorTextBytes {
		return svn.NewError(svn.ErrRADAVRelocated, "invalid HTTP redirect Location header")
	}
	quotedPrefix, quoteErr := strconv.QuotedPrefix(after)
	if quoteErr != nil {
		return svn.NewError(svn.ErrRADAVRelocated, "invalid HTTP redirect Location header")
	}
	rawLoc, unqErr := strconv.Unquote(quotedPrefix)
	if unqErr != nil {
		return svn.NewError(svn.ErrRADAVRelocated, "invalid HTTP redirect Location header")
	}
	sanLoc := ra.SanitizeURL(rawLoc)
	if !isCleanSanitizedURL(sanLoc) {
		return svn.NewError(svn.ErrRADAVRelocated, "invalid HTTP redirect Location header")
	}
	return svn.NewError(svn.ErrRADAVRelocated, fmt.Sprintf("Repository moved to '%s'", sanLoc))
}

// matchDirectMessageText converts leaf/field transport parse messages from
// httpproxy ("invalid proxy address ..."), pre-CheckRedirect Location header
// failures ("failed to parse Location header ..."), or flattened url.Parse port
// errors ("invalid port \"...") into sanitized domain errors without retaining
// raw ":password" port errors or pre-fragment-truncated URLs.
func matchDirectMessageText(msg string) *svn.Error {
	if strings.HasPrefix(msg, invalidProxyAddrPrefix) {
		return svn.NewError(svn.ErrRADAVRequestFailed, "invalid HTTP proxy URL")
	}
	if after, ok := strings.CutPrefix(msg, locationParseErrPrefix); ok {
		return relocatedFromLocationSuffix(after)
	}
	if len(msg) > maxSanitizedErrorTextBytes {
		return nil
	}
	if strings.Contains(msg, invalidProxyAddrPrefix) {
		return svn.NewError(svn.ErrRADAVRequestFailed, "invalid HTTP proxy URL")
	}
	if strings.Contains(msg, locationParseErrPrefix) {
		return svn.NewError(svn.ErrRADAVRelocated, "invalid HTTP redirect Location header")
	}
	if strings.Contains(msg, invalidPortErrSubstring) {
		return svn.NewError(svn.ErrRADAVRequestFailed, "invalid HTTP transport URL")
	}
	return nil
}

const maxDrainBytes = 64 << 10

func drainAndClose(response *http.Response) {
	if response == nil || response.Body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, response.Body, maxDrainBytes)
	_ = response.Body.Close()
}
