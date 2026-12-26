package ra

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	svnTunnelSchemePrefix   = "svn+"
	svnTunnelWildcardScheme = "svn+*"
	fileScheme              = "file"
	urlSchemeSep            = "://"
	urlAuthorityPrefix      = "//"
	urlAuthorityDelims      = "/?#"
	urlSchemeForbidden      = "/?#:"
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

func isValidSimplePrefix(prefix string) bool {
	if prefix == urlAuthorityPrefix {
		return true
	}
	scheme, ok := strings.CutSuffix(prefix, urlSchemeSep)
	if !ok || scheme == "" {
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

func isSimpleTail(tail string) bool {
	for i := range len(tail) {
		b := tail[i]
		if b < ' ' || b == asciiDEL || b == '%' {
			return false
		}
	}
	return true
}

// RedactURL masks any ":password@" userinfo in a raw URL string so credentials
// are never leaked in diagnostics even when url.Parse fails or rejects the URL.
//
// Per RFC 3986 Section 3.2, the authority component after "://" (or leading
// "//" for scheme-relative URLs) ends at the first "/", "?", or "#" delimiter,
// so query or fragment parameters containing ":" and "@" (such as
// "http://example.com?x=a:b@c" or "http://[::1]?x=a:b@c") are preserved
// unmodified with zero heap allocations when no password is present in
// authority. Malformed URLs with unencoded "?", "#", or whitespace inside
// userinfo before "@" are conservatively masked through the last "@" before "/".
func RedactURL(raw string) string {
	var prefix, rest string
	if strings.HasPrefix(raw, urlAuthorityPrefix) {
		prefix, rest = raw[:len(urlAuthorityPrefix)], raw[len(urlAuthorityPrefix):]
	} else if sep := strings.Index(raw, urlSchemeSep); sep >= 0 && !strings.ContainsAny(raw[:sep], urlSchemeForbidden) {
		end := sep + len(urlSchemeSep)
		prefix, rest = raw[:end], raw[end:]
	} else {
		return raw
	}
	authority := rest
	tail := ""
	if delim := strings.IndexAny(rest, urlAuthorityDelims); delim >= 0 {
		authority = rest[:delim]
		tail = rest[delim:]
	}
	hasQueryOrFrag := tail != "" && tail[0] != '/'
	simpleQueryOrFrag := hasQueryOrFrag && isValidSimplePrefix(prefix) && isSimpleTail(tail)
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		if !hasQueryOrFrag || (simpleQueryOrFrag && isSimpleASCIIHostPort(authority)) {
			return raw
		}
		return redactIfInvalidURL(prefix, rest, raw)
	}
	user, _, hasPass := strings.Cut(authority[:at], ":")
	if !hasPass {
		if !hasQueryOrFrag || (simpleQueryOrFrag && isSimpleASCIIAuthority(authority[:at]) && isSimpleASCIIHostPort(authority[at+1:])) {
			return raw
		}
		return redactIfInvalidURL(prefix, rest, raw)
	}
	if hasQueryOrFrag {
		if _, err := url.Parse(raw); err != nil {
			return redactAuthorityBeforeSlash(prefix, rest, raw)
		}
	}
	return prefix + user + redactedPasswordMask + authority[at+1:] + tail
}

func redactIfInvalidURL(prefix, rest, raw string) string {
	if _, err := url.Parse(raw); err == nil {
		return raw
	}
	return redactAuthorityBeforeSlash(prefix, rest, raw)
}

func redactAuthorityBeforeSlash(prefix, rest, raw string) string {
	beforeSlash, slashTail := rest, ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		beforeSlash, slashTail = rest[:slash], rest[slash:]
	}
	at := strings.LastIndexByte(beforeSlash, '@')
	if at < 0 {
		return raw
	}
	user, _, hasPass := strings.Cut(beforeSlash[:at], ":")
	if !hasPass {
		return raw
	}
	return prefix + user + redactedPasswordMask + beforeSlash[at+1:] + slashTail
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
	displayURL := RedactURL(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", displayURL))
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	// url.Parse drops an empty trailing '#' (unlike '?' which sets ForceQuery),
	// so reject raw '?'/'#' delimiters on file:// URLs before dispatching.
	if parsed.Scheme == fileScheme && strings.ContainsAny(rawURL, urlQueryFragmentDelims) {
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
