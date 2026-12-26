package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/server/userdb"
)

type location struct {
	Prefix, Parent, Mode, AuthzFile              string
	GroupFile, Group                             string
	Header, Value                                string
	Lowercase, ListParentPath, DenyRecursiveRoot bool
}

type redirect struct {
	From, To string
	Status   int
}

func configure(file string, base dav.Handler, passwords string, mount func(string, http.Handler) error, next http.Handler) (http.Handler, error) {
	return configureWithVerifier(file, base, passwords, nil, mount, next)
}

func configureWithVerifier(file string, base dav.Handler, passwords string, verify func(string, string) bool, mount func(string, http.Handler) error, next http.Handler) (http.Handler, error) {
	var cfg struct {
		Locations []location
		Redirects []redirect
	}
	data, err := readBoundedConfigFile(file, "locations config")
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode locations config: %w", err)
	}
	if !errors.Is(dec.Decode(new(any)), io.EOF) {
		return nil, errors.New("trailing location configuration")
	}
	if verify == nil {
		verify = userdb.HTPasswdFile(passwords)
	}
	for _, loc := range cfg.Locations {
		if err := mountLocation(loc, base, passwords, verify, mount); err != nil {
			return nil, err
		}
	}
	for _, rule := range cfg.Redirects {
		if rule.Status != http.StatusMovedPermanently && rule.Status != http.StatusFound ||
			!strings.HasPrefix(rule.From, "/") || !strings.HasPrefix(rule.To, "/") || strings.HasPrefix(rule.To, "//") {
			return nil, errors.New("invalid redirect")
		}
	}
	return redirects(cfg.Redirects, next), nil
}

func mountLocation(loc location, base dav.Handler, passwords string, verify func(string, string) bool, mount func(string, http.Handler) error) error {
	if loc.Prefix == "" {
		return errors.New("missing location prefix")
	}
	if loc.Mode == "plain" {
		return mount(loc.Prefix, http.HandlerFunc(plain))
	}
	if loc.Parent == "" || loc.Mode != "anonymous" && passwords == "" {
		return fmt.Errorf("missing parent or password file for %s", loc.Prefix)
	}
	// Inherit base operational settings (Cache, RepCacheDriver, MaxRequestSize,
	// Logger, DisableV2, AuthzFile) so JSON locations keep FSFS read caching and
	// HTTP request-size DoS caps.
	h := base
	h.RootPath = ""
	h.ParentPath = loc.Parent
	h.MountPath = loc.Prefix
	h.ListParentPath = loc.ListParentPath
	h.HideSignature = true
	h.DenyRecursiveRoot = loc.DenyRecursiveRoot
	if loc.AuthzFile != "" {
		h.AuthzFile = loc.AuthzFile
	}
	if name, ok := strings.CutPrefix(h.AuthzFile, "^/"); ok && (name == "" || path.Clean("/"+name) != "/"+name) {
		return errors.New("invalid repository authz path")
	}
	if h.AuthzFile == "" {
		return errors.New("DAV locations require authz rules")
	}
	policy, err := buildLocationPolicy(loc, verify)
	if err != nil {
		return err
	}
	h.Access = &policy
	return mount(loc.Prefix, &h)
}

func buildLocationPolicy(loc location, verify func(string, string) bool) (dav.AccessPolicy, error) {
	a := dav.AccessPolicy{Verify: verify, Lowercase: loc.Lowercase}
	switch loc.Mode {
	case "anonymous":
		a.Verify = nil
	case "mixed":
		a.SatisfyAny = true
	case "no-auth-when-anonymous":
		a.NoAuthWhenAnonymousAllowed = true
	case "user", "anonymous-off": // Require valid-user with Satisfy All in either case.
	case "group":
		if loc.Group == "" || loc.GroupFile == "" {
			return dav.AccessPolicy{}, errors.New("missing group or group file")
		}
		loader := &groupReloader{filePath: loc.GroupFile}
		a.GroupFallback = func(user string) bool { return loader.member(loc.Group, user) }
	case "any", "all":
		a.Header, a.Value, a.RequireAll = loc.Header, loc.Value, loc.Mode == "all"
		if loc.Header == "" || loc.Value == "" {
			return dav.AccessPolicy{}, errors.New("missing required header or value")
		}
	default:
		return dav.AccessPolicy{}, fmt.Errorf("invalid location mode %q", loc.Mode)
	}
	return a, nil
}

type groupReloader struct {
	filePath    string
	mu          sync.RWMutex
	modTime     time.Time
	size        int64
	lastChecked time.Time
	groups      map[string]map[string]struct{}
}

func (g *groupReloader) member(group, user string) bool {
	now := time.Now()
	g.mu.RLock()
	current := g.groups
	stale := now.Sub(g.lastChecked) >= passwordReloadInterval
	g.mu.RUnlock()
	if stale {
		current = g.refresh(now)
	}
	_, ok := current[group][user]
	return ok
}

func (g *groupReloader) refresh(now time.Time) map[string]map[string]struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.lastChecked) < passwordReloadInterval {
		return g.groups
	}
	g.lastChecked = now
	st, err := os.Stat(g.filePath)
	if err == nil && g.groups != nil && st.ModTime().Equal(g.modTime) && st.Size() == g.size {
		return g.groups
	}
	var data []byte
	if err == nil {
		data, err = readBoundedConfigFile(g.filePath, "group file")
	}
	if err != nil {
		log.Printf("group file not reloaded, the previous groups stay valid: %v", err)
		return g.groups
	}
	g.groups = parseGroups(data)
	g.modTime, g.size = st.ModTime(), st.Size()
	return g.groups
}

func parseGroups(data []byte) map[string]map[string]struct{} {
	groups := make(map[string]map[string]struct{})
	for line := range bytes.Lines(data) { // Only the names are copied, so the file is not kept in memory.
		line = bytes.TrimSpace(line)
		group, users, ok := bytes.Cut(line, []byte(":"))
		if !ok || line[0] == '#' {
			continue
		}
		name := string(bytes.TrimSpace(group))
		if groups[name] == nil {
			groups[name] = make(map[string]struct{})
		}
		for user := range bytes.FieldsSeq(users) {
			groups[name][string(user)] = struct{}{}
		}
	}
	return groups
}

func plain(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		w.Header().Set("Allow", "GET,POST,OPTIONS,HEAD,TRACE")
		return
	}
	http.NotFound(w, r)
}

func redirects(rules []redirect, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, rule := range rules {
			if suffix, ok := strings.CutPrefix(r.URL.Path, rule.From); ok {
				if !validRedirectHost(r.Host) {
					http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
					return
				}
				u := url.URL{Scheme: "http", Host: r.Host, Path: rule.To + suffix, RawQuery: r.URL.RawQuery}
				if r.TLS != nil {
					u.Scheme = "https"
				}
				http.Redirect(w, r, u.String(), rule.Status)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// validRedirectHost rejects empty or malformed Host headers (e.g., userinfo,
// path separators, whitespace, or control bytes) before constructing an
// absolute Location header for Subversion clients.
func validRedirectHost(host string) bool {
	if host == "" || strings.ContainsAny(host, "/\\@? \t\r\n") {
		return false
	}
	parsed, err := url.Parse("http://" + host)
	return err == nil && parsed.Host == host && parsed.User == nil && parsed.Path == "" && parsed.RawQuery == ""
}
