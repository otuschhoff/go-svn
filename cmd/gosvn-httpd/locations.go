package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/internal/flightlru"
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
	hasAuth := verify != nil || passwords != ""
	if verify == nil {
		verify = userdb.HTPasswdFile(passwords)
	}
	groupLoaders := make(map[string]*groupReloader)
	for _, loc := range cfg.Locations {
		if err := mountLocation(loc, base, hasAuth, verify, groupLoaders, mount); err != nil {
			return nil, err
		}
	}
	for _, rule := range cfg.Redirects {
		if err := validateRedirectRule(rule); err != nil {
			return nil, err
		}
	}
	return redirects(cfg.Redirects, next), nil
}

func mountLocation(loc location, base dav.Handler, hasAuth bool, verify func(string, string) bool, groupLoaders map[string]*groupReloader, mount func(string, http.Handler) error) error {
	if loc.Prefix == "" {
		return errors.New("missing location prefix")
	}
	if _, err := validateMountPrefix(loc.Prefix); err != nil {
		return err
	}
	if loc.Mode == "plain" {
		return mount(loc.Prefix, http.HandlerFunc(plain))
	}
	if strings.TrimSpace(loc.Parent) == "" || loc.Mode != "anonymous" && !hasAuth {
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
	if err := validateAuthzPath(h.AuthzFile); err != nil {
		return err
	}
	if name, ok := strings.CutPrefix(h.AuthzFile, repoAuthzPrefix); ok && path.Clean("/"+name) != "/"+name {
		return errors.New("invalid repository authz path")
	}
	if h.AuthzFile == "" {
		return errors.New("DAV locations require authz rules")
	}
	policy, err := buildLocationPolicy(loc, verify, groupLoaders)
	if err != nil {
		return err
	}
	h.Access = &policy
	return mount(loc.Prefix, &h)
}

func buildLocationPolicy(loc location, verify func(string, string) bool, groupLoaders map[string]*groupReloader) (dav.AccessPolicy, error) {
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
		// Key shared reloaders by exact GroupFile string so differing paths
		// (symlinked "..", UNC vs rooted, or invalid trailing "/" / "/.") never
		// collide or inherit memberships from another path.
		loader := groupLoaders[loc.GroupFile]
		if loader == nil {
			loader = &groupReloader{filePath: loc.GroupFile}
			if groupLoaders != nil {
				groupLoaders[loc.GroupFile] = loader
			}
		}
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

const (
	maxGroupCacheBudget = 8 << 20
	groupEntryBaseCost  = 256
	groupMapEntryCost   = 64
	groupMemberCost     = 16
)

type groupReloader struct {
	filePath    string
	refreshMu   sync.Mutex
	mu          sync.RWMutex
	digest      [sha256.Size]byte
	hasDigest   bool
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
	g.refreshMu.Lock()
	defer g.refreshMu.Unlock()

	g.mu.RLock()
	curGroups, curDigest, hasDigest := g.groups, g.digest, g.hasDigest
	fresh := now.Sub(g.lastChecked) < passwordReloadInterval
	g.mu.RUnlock()
	if fresh {
		return curGroups
	}

	bufPtr, sum, err := readBoundedFileDigest(g.filePath)
	if err != nil {
		log.Printf("group file not reloaded, the previous groups stay valid: %v", err)
		g.mu.Lock()
		g.lastChecked = now
		g.mu.Unlock()
		return curGroups
	}
	defer releaseHTTPDBuf(bufPtr)

	if hasDigest && sum == curDigest {
		g.mu.Lock()
		g.lastChecked = now
		g.mu.Unlock()
		return curGroups
	}
	loaded, err := parseCachedGroupFile(*bufPtr, sum)
	if err != nil {
		log.Printf("group file not reloaded, the previous groups stay valid: %v", err)
		g.mu.Lock()
		g.lastChecked = now
		g.mu.Unlock()
		return curGroups
	}
	g.mu.Lock()
	g.digest = sum
	g.hasDigest = true
	g.groups = loaded
	g.lastChecked = now
	g.mu.Unlock()
	return loaded
}

//nolint:gochecknoglobals // process-wide bounded SHA-256-keyed LRU cache for Apache group files
var parsedGroupFiles flightlru.Shard[[sha256.Size]byte, map[string]map[string]struct{}]

func loadParsedGroupFile(file string) (map[string]map[string]struct{}, error) {
	bufPtr, digest, err := readBoundedFileDigest(file)
	if err != nil {
		return nil, fmt.Errorf("group file: %w", err)
	}
	defer releaseHTTPDBuf(bufPtr)
	return parseCachedGroupFile(*bufPtr, digest)
}

func parseCachedGroupFile(data []byte, digest [sha256.Size]byte) (map[string]map[string]struct{}, error) {
	return parsedGroupFiles.Do(digest, maxGroupCacheBudget, func() (map[string]map[string]struct{}, int, error) {
		parsed := make(map[string]map[string]struct{})
		cost := groupEntryBaseCost + len(data)
		for line := range bytes.Lines(data) {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 || trimmed[0] == '#' {
				continue
			}
			name, users, ok := bytes.Cut(trimmed, []byte(":"))
			if !ok {
				continue
			}
			key := string(bytes.TrimSpace(name))
			set := parsed[key]
			if set == nil {
				set = make(map[string]struct{})
				parsed[key] = set
				cost += groupMapEntryCost + len(key)
			}
			for u := range bytes.FieldsSeq(users) {
				set[string(u)] = struct{}{}
				cost += groupMemberCost
			}
		}
		return parsed, min(cost, maxGroupCacheBudget), nil
	})
}

func plain(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.Method == http.MethodOptions {
		w.Header().Set("Allow", plainAllowHeader)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	if r == nil {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		return
	}
	http.NotFound(w, r)
}

func serveRedirectMatch(w http.ResponseWriter, r *http.Request, rule redirect, suffix string) {
	if hasEncodedSlash(r.URL.EscapedPath()) {
		http.NotFound(w, r)
		return
	}
	targetPath := rule.To + suffix
	if !validRedirectHost(r.Host) || !isSafeRedirectTargetPath(targetPath) {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	u := url.URL{Scheme: "http", Host: r.Host, Path: targetPath, RawQuery: r.URL.RawQuery}
	if r.TLS != nil {
		u.Scheme = "https"
	}
	http.Redirect(w, r, u.String(), rule.Status)
}

func redirects(rules []redirect, next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	if len(rules) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		for _, rule := range rules {
			if suffix, ok := strings.CutPrefix(r.URL.Path, rule.From); ok {
				serveRedirectMatch(w, r, rule, suffix)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// validRedirectHost validates an HTTP Host header (RFC 9110 Section 7.2 /
// RFC 3986 Section 3.2.2-3.2.3) with zero heap allocations, rejecting empty,
// oversized, userinfo-bearing, slash-bearing, or non-decimal-port hosts before
// constructing an absolute Location header for Subversion clients.
func validRedirectHost(host string) bool {
	return isValidHTTPAuthorityHost(host)
}
