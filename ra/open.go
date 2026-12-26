package ra

import (
	"context"
	"fmt"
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

// RedactURL masks any ":password@" userinfo in a raw URL string so credentials
// are never leaked in diagnostics even when url.Parse fails or rejects the URL.
//
// Per RFC 3986 Section 3.2, the authority component ends at the first "/", "?",
// or "#" delimiter after "://", so query or fragment parameters containing ":"
// and "@" (such as "http://example.com?x=a:b@c") are preserved unmodified with
// zero heap allocations when no password is present in authority.
func RedactURL(raw string) string {
	scheme, rest, hasScheme := strings.Cut(raw, urlSchemeSep)
	if !hasScheme {
		return raw
	}
	authority := rest
	tail := ""
	if delim := strings.IndexAny(rest, "/?#"); delim >= 0 {
		authority = rest[:delim]
		tail = rest[delim:]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return raw
	}
	userinfo, host := authority[:at], authority[at+1:]
	user, _, hasPass := strings.Cut(userinfo, ":")
	if !hasPass {
		return raw
	}
	return scheme + urlSchemeSep + user + redactedPasswordMask + host + tail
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
