package ra

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	svnScheme               = "svn"
	svnTunnelSchemePrefix   = "svn+"
	svnTunnelWildcardScheme = "svn+*"
	fileScheme              = "file"
	httpScheme              = "http"
	httpsScheme             = "https"
	urlSchemeSep            = "://"
	urlAuthorityPrefix      = "//"
	urlAuthorityDelims      = "/?#"
	urlQueryFragmentDelims  = "?#"
	urlInvalidAuthorityByte = "\"<>[]\\^`{|}"
	asciiDEL                = 0x7f
	redactedPasswordMask    = ":xxxxx@"
)

// Factory opens a session for a parsed URL and may return a corrected URL.
type Factory func(context.Context, *url.URL, *Callbacks) (Session, string, error)

var registry = struct { //nolint:gochecknoglobals // RA drivers register schemes at init for process-wide lookup by Open.
	sync.RWMutex
	factories map[string]Factory
}{factories: make(map[string]Factory)}

// Register associates a URL scheme with a session factory. It panics on an
// empty scheme, a nil factory, or a duplicate registration.
func Register(scheme string, factory Factory) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme == "" {
		panic("ra: empty scheme")
	}
	if factory == nil {
		panic("ra: nil factory for " + scheme)
	}
	registry.Lock()
	defer registry.Unlock()
	if _, exists := registry.factories[scheme]; exists {
		panic("ra: duplicate scheme " + scheme)
	}
	registry.factories[scheme] = factory
}

// isSimpleASCIIAuthority reports whether s contains only unescaped printable
// ASCII bytes that net/url always accepts in a host or userinfo token, with
// zero allocations. Anything else (percent-escapes, non-ASCII UTF-8 hostnames,
// whitespace, or control bytes) defers to url.Parse as the source of truth.
func isSimpleASCIIAuthority(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b <= ' ' || b >= asciiDEL || b == '%' || strings.IndexByte(urlInvalidAuthorityByte, b) >= 0 {
			return false
		}
	}
	return true
}

func isOptionalDecimalPort(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSimpleASCIIHostPort(hostPort string) bool {
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return false
		}
		literal := hostPort[1:closeIdx]
		if strings.IndexByte(literal, '%') >= 0 {
			return false
		}
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() {
			return false
		}
		portPart := hostPort[closeIdx+1:]
		return portPart == "" || (portPart[0] == ':' && isOptionalDecimalPort(portPart[1:]))
	}
	host, port, hasColon := strings.Cut(hostPort, ":")
	if !hasColon {
		return isSimpleASCIIAuthority(host)
	}
	return isSimpleASCIIAuthority(host) && isOptionalDecimalPort(port)
}

func isValidSimpleScheme(scheme string) bool {
	if scheme == "" {
		return false
	}
	for i := range len(scheme) {
		b := scheme[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && (b < '0' || b > '9') && b != '+' && b != '-' && b != '.' {
			return false
		}
	}
	return true
}

func isValidSimplePrefix(prefix string) bool {
	if prefix == urlAuthorityPrefix {
		return true
	}
	scheme, ok := strings.CutSuffix(prefix, urlSchemeSep)
	return ok && isValidSimpleScheme(scheme)
}

func isNonFileAuthorityScheme(scheme string) bool {
	if strings.EqualFold(scheme, httpScheme) || strings.EqualFold(scheme, httpsScheme) || strings.EqualFold(scheme, svnScheme) {
		return true
	}
	return len(scheme) > len(svnTunnelSchemePrefix) &&
		strings.EqualFold(scheme[:len(svnTunnelSchemePrefix)], svnTunnelSchemePrefix)
}

func isAuthorityScheme(scheme string) bool {
	return isNonFileAuthorityScheme(scheme) || strings.EqualFold(scheme, fileScheme)
}

func isSimpleTail(tail string) bool {
	for i := range len(tail) {
		b := tail[i]
		if b <= ' ' || b >= asciiDEL || b == '%' {
			return false
		}
	}
	return true
}

func splitValidSchemePrefix(raw string, colon int) (string, string, bool, bool) {
	scheme := raw[:colon]
	afterColon := raw[colon+1:]
	if strings.HasPrefix(afterColon, urlAuthorityPrefix) {
		rest := afterColon[len(urlAuthorityPrefix):]
		if strings.HasPrefix(rest, "/") && isNonFileAuthorityScheme(scheme) {
			slashes := len(rest) - len(strings.TrimLeft(rest, "/"))
			return raw[:colon+1+len(urlAuthorityPrefix)+slashes], rest[slashes:], false, true
		}
		return raw[:colon+1+len(urlAuthorityPrefix)], rest, true, false
	}
	if strings.HasPrefix(afterColon, "/") {
		return raw[:colon+2], afterColon[1:], false, true
	}
	if isAuthorityScheme(scheme) {
		return raw[:colon+1], afterColon, false, true
	}
	return "", "", false, false
}

// splitURLPrefix recognizes authority syntax only at a leading "//" or at the
// first ':' in raw so later "://" or ":/" substrings inside passwords or path
// segments (such as "alice:secret@example.com/repo/next=https://other" or
// "user_name:pw://tail@example.test/repo") are never mistaken for a scheme.
func splitURLPrefix(raw string) (string, string, bool, bool) {
	if strings.HasPrefix(raw, urlAuthorityPrefix) {
		return raw[:len(urlAuthorityPrefix)], raw[len(urlAuthorityPrefix):], true, false
	}
	colon := strings.IndexByte(raw, ':')
	if colon < 0 {
		return "", "", false, false
	}
	if colon > 0 && isValidSimpleScheme(raw[:colon]) {
		return splitValidSchemePrefix(raw, colon)
	}
	if colon+1 < len(raw) && raw[colon+1] == '/' {
		slashes := len(raw[colon+1:]) - len(strings.TrimLeft(raw[colon+1:], "/"))
		return raw[:colon+1+slashes], raw[colon+1+slashes:], false, true
	}
	return "", "", false, false
}

// RedactURL masks any ":password@" userinfo in a raw URL string so credentials
// are never leaked in diagnostics even when url.Parse fails or rejects the URL.
//
// Per RFC 3986 Section 3.2, the authority component after "://" (or leading
// "//" for scheme-relative URLs) ends at the first "/", "?", or "#" delimiter,
// so query or fragment parameters containing ":" and "@" (such as
// "http://example.com?x=a:b@c" or "http://[::1]?x=a:b@c") are preserved
// unmodified with zero heap allocations when no password is present in
// authority. Malformed URLs rejected by url.Parse that contain "@" (for example
// unencoded "/", "?", "#", or whitespace inside userinfo before "@")
// conservatively mask from the first ":" through the last "@", while
// untruncated URLs without "@" (such as invalid ports like
// "http://127.0.0.1:abc/x") are preserved for Apache Subversion E170000 parity.
func RedactURL(raw string) string {
	prefix, rest, hasAuthority, malformedScheme := splitURLPrefix(raw)
	if malformedScheme {
		return redactMalformedRest(prefix, rest, raw)
	}
	if !hasAuthority {
		return raw
	}
	authority := rest
	tail := ""
	if delim := strings.IndexAny(rest, urlAuthorityDelims); delim >= 0 {
		authority = rest[:delim]
		tail = rest[delim:]
	}
	at := strings.LastIndexByte(authority, '@')
	var user string
	hasPass := false
	if at >= 0 {
		user, _, hasPass = strings.Cut(authority[:at], ":")
	}
	// Fast path: provably valid password-free URL (0 heap allocations).
	if !hasPass && isValidSimplePrefix(prefix) && isSimpleTail(tail) {
		if at < 0 && isSimpleASCIIHostPort(authority) {
			return raw
		}
		if at >= 0 && isSimpleASCIIAuthority(authority[:at]) && isSimpleASCIIHostPort(authority[at+1:]) {
			return raw
		}
	}
	if _, err := url.Parse(raw); err != nil || hasInvalidPercentEscape(raw) || hasWhitespace(raw) {
		return redactMalformedRest(prefix, rest, raw)
	}
	if !hasPass {
		return raw
	}
	return prefix + user + redactedPasswordMask + authority[at+1:] + tail
}

func redactMalformedRest(prefix, rest, raw string) string {
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return raw
	}
	user, _, hasPass := strings.Cut(rest[:at], ":")
	if !hasPass {
		return raw
	}
	return prefix + user + redactedPasswordMask + rest[at+1:]
}

func redactSchemelessFirstColon(s string, suffixHasAt bool) (string, bool) {
	colon := strings.IndexByte(s, ':')
	if colon < 0 {
		return "", false
	}
	if suffixHasAt {
		return s[:colon] + ":xxxxx", true
	}
	if at := strings.LastIndexByte(s, '@'); at > colon {
		return s[:colon] + redactedPasswordMask + s[at+1:], true
	}
	return "", false
}

func redactMalformedAt(prefix, rest, full string, hasAuth bool) (string, bool) {
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return "", false
	}
	if strings.IndexByte(rest[:at], ':') >= 0 {
		return redactMalformedRest(prefix, rest, full), true
	}
	if !hasAuth {
		return redactSchemelessFirstColon(full, false)
	}
	return "", false
}

func redactSplitAuthority(subject, beforeTrunc string, malformed bool) (string, bool) {
	suffix := subject[len(beforeTrunc):]
	suffixHasAt := strings.IndexByte(suffix, '@') >= 0
	prefix, rest, hasAuth, malformedScheme := splitURLPrefix(beforeTrunc)
	if !hasAuth && !malformedScheme {
		return redactSchemelessFirstColon(beforeTrunc, suffixHasAt)
	}
	malformed = malformed || malformedScheme
	authPart, _, hasSlash := strings.Cut(rest, "/")
	// When truncation occurs inside a valid URL's authority (!hasSlash) or
	// anywhere in a malformed URL, and the discarded suffix contains '@', any
	// ':...' or '@...' in the retained portion (including across '/' on
	// malformed input such as "https://alice:p@s3cr3t/part%zz?tail@host/repo")
	// may belong to userinfo split before the real '@host'.
	if (!hasSlash || malformed) && suffixHasAt {
		if delim := strings.IndexAny(rest, ":@"); delim >= 0 {
			return prefix + rest[:delim+1] + "xxxxx", true
		}
		if !hasAuth {
			return redactSchemelessFirstColon(beforeTrunc, true)
		}
	}
	if malformed {
		if masked, ok := redactMalformedAt(prefix, rest, beforeTrunc, hasAuth); ok {
			return masked, true
		}
	}
	user, _, hasColon := strings.Cut(authPart, ":")
	if strings.IndexByte(authPart, '@') >= 0 || !hasColon {
		return "", false
	}
	if malformedScheme || (malformed && (!hasSlash || !isSimpleASCIIHostPort(authPart))) {
		return prefix + user + ":xxxxx", true
	}
	return "", false
}

func redactMalformedBeforeTrunc(beforeTrunc string) (string, bool) {
	trimmed := trimSurroundingSpace(beforeTrunc)
	prefix, rest, hasAuth, malformedScheme := splitURLPrefix(trimmed)
	if !hasAuth && !malformedScheme {
		return redactSchemelessFirstColon(trimmed, false)
	}
	if masked, ok := redactMalformedAt(prefix, rest, trimmed, hasAuth); ok {
		return masked, true
	}
	authPart, _, hasSlash := strings.Cut(rest, "/")
	user, _, hasColon := strings.Cut(authPart, ":")
	if hasColon && (malformedScheme || !hasSlash || !isSimpleASCIIHostPort(authPart)) {
		return prefix + user + ":xxxxx", true
	}
	return "", false
}

func hasWhitespace(s string) bool {
	hasNonASCII := false
	for i := range len(s) {
		b := s[i]
		if b == ' ' || (b >= '\t' && b <= '\r') {
			return true
		}
		if b >= utf8.RuneSelf {
			hasNonASCII = true
		}
	}
	if !hasNonASCII {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func trimLeadingSpace(s string) string {
	if s == "" || (s[0] > ' ' && s[0] < utf8.RuneSelf) {
		return s
	}
	return strings.TrimLeftFunc(s, unicode.IsSpace)
}

func trimSurroundingSpace(s string) string {
	if s == "" {
		return s
	}
	last := s[len(s)-1]
	if s[0] > ' ' && s[0] < utf8.RuneSelf && last > ' ' && last < utf8.RuneSelf {
		return s
	}
	return strings.TrimSpace(s)
}

func isMalformedRawURL(raw string) bool {
	if hasWhitespace(raw) || hasInvalidPercentEscape(raw) {
		return true
	}
	_, err := url.Parse(raw)
	return err != nil
}

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'A' && b <= 'F' || b >= 'a' && b <= 'f'
}

// hasInvalidPercentEscape reports whether s contains a '%' not followed by two
// ASCII hexadecimal digits (RFC 3986 Section 2.1), catching malformed query
// escapes that net/url.Parse leaves unvalidated in RawQuery.
func hasInvalidPercentEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) || !isHexDigit(s[i+1]) || !isHexDigit(s[i+2]) {
				return true
			}
			i += 2
		}
	}
	return false
}

func indexSanitizeTrunc(s string) int {
	for i := range len(s) {
		b := s[i]
		if b < ' ' || b == asciiDEL || b == '?' || b == '#' {
			return i
		}
	}
	return -1
}

// SanitizeURL masks any embedded userinfo password and strips query, fragment,
// surrounding whitespace, and ASCII control characters so rejected repository,
// redirect, or failed transport URLs never expose OAuth/presigned query tokens,
// fragments, or passwords in diagnostics.
//
// Authority syntax ("scheme://" or leading "//") is recognized strictly at the
// first colon so schemeless inputs with later "://" segments or passwords
// containing "://" / ":/" (such as
// "alice:secret@example.com/repo/next=https://other.example" or
// "user_name:pw://tail@example.test/repo") still conservatively mask
// "username:password@host". Trailing and leading whitespace/control bytes are
// preserved through malformed-URL detection before trimming the sanitized
// output so inputs such as "https://alice:p@s3cr3t/part@host/repo\n" mask
// through the final '@host' instead of appearing valid prematurely. Untruncated
// URLs containing no '@' anywhere (such as "https://host:badport" or
// "http://127.0.0.1:abc/x") have invalid ':port' syntax rather than userinfo
// per RFC 3986 Section 3.2 and are preserved verbatim for Apache Subversion CLI
// E170000 diagnostic parity (see cmd/gosvn TestConnectErrors).
func SanitizeURL(raw string) string {
	subject := trimLeadingSpace(raw)
	idx := indexSanitizeTrunc(subject)
	hasSpace := len(subject) != len(raw) || hasWhitespace(subject)
	if idx < 0 && !hasSpace {
		return sanitizeUntruncatedURL(subject)
	}
	malformed := hasSpace || isMalformedRawURL(raw)
	beforeTrunc := subject
	if idx >= 0 {
		beforeTrunc = subject[:idx]
		if masked, ok := redactSplitAuthority(subject, beforeTrunc, malformed); ok {
			return trimSurroundingSpace(masked)
		}
	} else if masked, ok := redactMalformedBeforeTrunc(beforeTrunc); ok {
		return masked
	}
	return trimSurroundingSpace(RedactURL(beforeTrunc))
}

func sanitizeUntruncatedURL(subject string) string {
	prefix, rest, hasAuth, malformedScheme := splitURLPrefix(subject)
	if !hasAuth && !malformedScheme {
		if masked, ok := redactSchemelessFirstColon(subject, false); ok {
			return masked
		}
		return trimSurroundingSpace(subject)
	}
	if malformedScheme {
		if masked, ok := redactMalformedAt(prefix, rest, subject, false); ok {
			return trimSurroundingSpace(masked)
		}
		return trimSurroundingSpace(subject)
	}
	return trimSurroundingSpace(RedactURL(subject))
}

func isValidOpenRepositoryURL(rawURL string, parsed *url.URL) bool {
	// Require "://" only for network authority schemes (http, https, svn, svn+*)
	// and reject opaque file: URLs (which lack a leading '/' path), while still
	// permitting file:/abs/repo and custom registered authority-less/opaque drivers.
	if isNonFileAuthorityScheme(parsed.Scheme) {
		if parsed.Opaque != "" || len(rawURL) <= len(parsed.Scheme) || !strings.HasPrefix(rawURL[len(parsed.Scheme)+1:], urlAuthorityPrefix) {
			return false
		}
	}
	if parsed.Scheme == fileScheme && parsed.Opaque != "" {
		return false
	}
	// url.Parse drops an empty trailing '#' (unlike '?' which sets ForceQuery),
	// so reject raw '?'/'#' delimiters on file/http/https repository URLs before dispatching.
	if parsed.Scheme == fileScheme || parsed.Scheme == httpScheme || parsed.Scheme == httpsScheme {
		if strings.ContainsAny(rawURL, urlQueryFragmentDelims) {
			return false
		}
	}
	return true
}

// Open selects a registered factory for rawURL and returns its session and
// any corrected URL. The caller must close the session when finished.
func Open(ctx context.Context, rawURL string, callbacks *Callbacks) (Session, string, error) {
	if ctx == nil {
		return nil, "", svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	displayURL := SanitizeURL(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", displayURL))
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if !isValidOpenRepositoryURL(rawURL, parsed) {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", displayURL))
	}
	registry.RLock()
	factory := registry.factories[parsed.Scheme]
	if factory == nil && strings.HasPrefix(parsed.Scheme, svnTunnelSchemePrefix) {
		factory = registry.factories[svnTunnelWildcardScheme]
	}
	registry.RUnlock()
	if factory == nil {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Unrecognized URL scheme for '%s'", displayURL))
	}
	// A bare file session is also used for replay: no authentication baton
	// means the caller supplies svn:author, not the local account or cache.
	if callbacks != nil || parsed.Scheme != fileScheme {
		var local Callbacks
		if callbacks != nil {
			local = *callbacks
		}
		local.Auth, err = local.Auth.ForSession(local.Config, parsed.Hostname())
		if err != nil {
			return nil, "", err
		}
		callbacks = &local
	}
	session, corrected, err := factory(ctx, parsed, callbacks)
	if err != nil {
		return nil, corrected, svn.Wrap(svn.ErrRACannotCreateSession, fmt.Sprintf("Unable to connect to a repository at URL '%s'", displayURL), err)
	}
	if session == nil {
		return nil, corrected, svn.NewError(svn.ErrRACannotCreateSession, parsed.Scheme+" factory returned a nil session")
	}
	return session, corrected, nil
}
