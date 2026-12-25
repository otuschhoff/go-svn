package ra

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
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

// Open selects a registered factory for rawURL and returns its session and
// any corrected URL. The caller must close the session when finished.
func Open(ctx context.Context, rawURL string, callbacks *Callbacks) (Session, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", rawURL))
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	registry.RLock()
	factory := registry.factories[parsed.Scheme]
	if factory == nil && strings.HasPrefix(parsed.Scheme, "svn+") {
		factory = registry.factories["svn+*"]
	}
	registry.RUnlock()
	if factory == nil {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Unrecognized URL scheme for '%s'", rawURL))
	}
	// A bare file session is also used for replay: no authentication baton
	// means the caller supplies svn:author, not the local account or cache.
	if callbacks != nil || parsed.Scheme != "file" {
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
		return nil, corrected, svn.Wrap(svn.ErrRACannotCreateSession, fmt.Sprintf("Unable to connect to a repository at URL '%s'", rawURL), err)
	}
	if session == nil {
		return nil, corrected, svn.NewError(svn.ErrRACannotCreateSession, fmt.Sprintf("%s factory returned a nil session", parsed.Scheme))
	}
	return session, corrected, nil
}
