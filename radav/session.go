package radav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Session accesses a Subversion repository over HTTP or HTTPS.
type Session struct {
	transport    *transport
	url          string
	optionsURL   string // Reparent may move the editor anchor to an unreadable ancestor.
	info         ServerInfo
	redirect     string
	legacyVCCURL atomic.Pointer[string]
}

func init() {
	ra.Register("http", openSession)
	ra.Register("https", openSession)
}

func (session *Session) prepareState(ctx context.Context) (context.Context, error) {
	if session == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	return ctx, ctx.Err()
}

func (session *Session) prepareNetwork(ctx context.Context) (context.Context, error) {
	if session == nil || session.transport == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	return ctx, ctx.Err()
}

func openSession(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (ra.Session, string, error) {
	if ctx == nil || parsed == nil {
		return nil, "", svn.ErrIncorrectParams
	}
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", sanitizeTransportURL(parsed.String())))
	}
	// Validate the initial path before OPTIONS discovery so a server 301 from
	// e.g. "/repo/%2e%2e/outside" -> "/repo/" cannot launder an invalid URL.
	if _, ok := normalizeURLPath(parsed.EscapedPath()); !ok {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", sanitizeTransportURL(parsed.String())))
	}
	parsed.User = nil
	transport, err := newTransport(callbacks, parsed.Hostname())
	if err != nil {
		return nil, parsed.String(), err
	}
	info, corrected, err := discover(ctx, transport, parsed.String())
	if err != nil {
		return nil, corrected, err
	}
	if err := transport.pinOrigin(corrected); err != nil {
		return nil, corrected, err
	}
	session := &Session{transport: transport, url: corrected, optionsURL: corrected, info: info}
	if parsed.String() != corrected {
		session.redirect = corrected
	}
	if info.RevRootStub == "" {
		if err := session.completeLegacyIdentity(ctx); err != nil {
			_ = session.Close()
			return nil, corrected, err
		}
	}
	if _, err := session.repositoryRelpath(session.url); err != nil {
		_ = session.Close()
		return nil, corrected, err
	}
	return session, corrected, nil
}

// libsvn_ra_serf/util.c: discover_vcc walks up from paths missing at HEAD.
func (session *Session) legacyAncestor(ctx context.Context) (string, []propResponse, error) {
	u, err := url.Parse(session.url)
	if err != nil {
		return "", nil, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid legacy session URL %q", sanitizeTransportURL(session.url)))
	}
	for {
		responses, err := session.propfind(ctx, u.String(), "0")
		if !errors.Is(err, svn.ErrFSNotFound) || path.Clean(u.Path) == "/" || u.Path == "" {
			return u.String(), responses, err
		}
		u.Path = path.Dir(path.Clean(u.Path))
		u.RawPath = ""
	}
}

func (session *Session) completeLegacyIdentity(ctx context.Context) error {
	ancestor, responses, err := session.legacyAncestor(ctx)
	if err != nil {
		return err
	}
	if len(responses) == 0 {
		return malformed("legacy identity PROPFIND returned no responses")
	}
	properties := successfulProperties(responses[0])
	if session.info.UUID == "" {
		if value, ok := findProperty(properties, nsDAVSVN, "repository-uuid"); ok {
			session.info.UUID = strings.TrimSpace(value.Text)
		}
	}
	if value, ok := findProperty(properties, nsDAVSVN, "baseline-relative-path"); ok {
		rootURL, rootErr := deriveLegacyRepositoryRoot(ancestor, value.Text)
		if rootErr != nil {
			return rootErr
		}
		session.info.RepositoryRoot = rootURL
	}
	if vcc, hasVCC := responseDAVHref(responses, "version-controlled-configuration"); hasVCC {
		// Cache valid confined VCC URLs immediately; invalid or out-of-collection
		// hrefs remain uncached so subsequent operations report ErrRAIllegalURL lazily.
		if resolved, vccErr := session.resolveRepositoryResource(ancestor, vcc); vccErr == nil {
			session.legacyVCCURL.Store(&resolved)
		}
	}
	return nil
}

func deriveLegacyRepositoryRoot(ancestor, rawRelative string) (string, error) {
	parsed, parseErr := url.Parse(ancestor)
	if parseErr != nil {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid legacy repository ancestor %q", sanitizeTransportURL(ancestor)))
	}
	relative := strings.Trim(strings.TrimSpace(rawRelative), "/")
	cleanedPath := "/"
	if parsed.Path != "" {
		cleanedPath = path.Clean(parsed.Path)
	}
	rootPath := strings.TrimSuffix(cleanedPath, "/")
	if relative != "" {
		suffix := "/" + relative
		if !strings.HasSuffix(rootPath, suffix) {
			return "", malformed("baseline-relative-path %q does not match session URL", relative)
		}
		rootPath = strings.TrimSuffix(rootPath, suffix)
	}
	parsed.Path = rootPath
	parsed.RawPath = ""
	return parsed.String(), nil
}

// RedirectedURL is the final OPTIONS redirect destination, or empty if not redirected.
func (session *Session) RedirectedURL() string {
	if session == nil {
		return ""
	}
	return session.redirect
}

// URL returns the current session anchor.
func (session *Session) URL() string {
	if session == nil {
		return ""
	}
	return session.url
}

func containsEncodedSlash(escaped string) bool {
	return strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%2F")
}

// normalizeURLPath unescapes an HTTP URL path and verifies that the full path
// (including any repository root prefix) contains no encoded slashes ("%2f" /
// "%2F"), NUL bytes, "." or ".." segments, or empty "//" segments, returning
// the slash-trimmed "/seg1/seg2" form (or "" for "/" or "").
//
// Rejecting encoded slashes before unescaping prevents "/repo%2Ftrunk" from
// passing confinement when proxies or servers interpret "%2F" differently, and
// validating both full paths closes omitted-SVN-Repository-Root HTTPv1 bypasses.
func normalizeURLPath(escapedPath string) (string, bool) {
	if containsEncodedSlash(escapedPath) {
		return "", false
	}
	decoded, err := url.PathUnescape(escapedPath)
	if err != nil || strings.Contains(decoded, "//") {
		return "", false
	}
	if decoded != "" && decoded[0] != '/' {
		return "", false
	}
	trimmed := strings.TrimSuffix(decoded, "/")
	if !isSafeCanonicalRelpath(strings.TrimPrefix(trimmed, "/")) {
		return "", false
	}
	return trimmed, true
}

func illegalRepositoryURL(rawURL string) error {
	return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL %q is invalid or outside the repository", sanitizeTransportURL(rawURL)))
}

func confinedRelpath(rootURL, rawURL string) (string, error) {
	// Reject raw '?' or '#' on both unparsed URLs because url.Parse drops a
	// trailing empty '#' and leaves RawQuery empty on a trailing bare '?'.
	if strings.ContainsAny(rawURL, "?#") || strings.ContainsAny(rootURL, "?#") {
		return "", illegalRepositoryURL(rawURL)
	}
	parsed, err := url.Parse(rawURL)
	root, rootErr := url.Parse(rootURL)
	if err != nil || rootErr != nil ||
		canonicalOrigin(parsed) == "" || canonicalOrigin(parsed) != canonicalOrigin(root) ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" ||
		root.User != nil || root.ForceQuery || root.RawQuery != "" || root.Fragment != "" {
		return "", illegalRepositoryURL(rawURL)
	}
	trimmedRoot, rootOK := normalizeURLPath(root.EscapedPath())
	trimmedPath, pathOK := normalizeURLPath(parsed.EscapedPath())
	if !rootOK || !pathOK {
		return "", illegalRepositoryURL(rawURL)
	}
	switch {
	case trimmedPath == trimmedRoot:
		return "", nil
	case strings.HasPrefix(trimmedPath, trimmedRoot+"/"):
		return trimmedPath[len(trimmedRoot)+1:], nil
	default:
		return "", illegalRepositoryURL(rawURL)
	}
}

func (session *Session) repositoryRelpath(rawURL string) (string, error) {
	return confinedRelpath(session.info.RepositoryRoot, rawURL)
}

// davCollectionRoot returns the advertised or discovered DAV repository root
// collection URL, falling back to optionsURL or url on synthetic test sessions.
func (session *Session) davCollectionRoot() string {
	if session.info.RepositoryRoot != "" {
		return session.info.RepositoryRoot
	}
	if session.optionsURL != "" {
		return session.optionsURL
	}
	return session.url
}

// resolveRepositoryResource validates an untrusted DAV href or resource
// reference before RFC 3986 resolution (rejecting raw "..", ".", "//", "%2F",
// NUL, userinfo, query, and fragment components) and confines the resolved
// resource to the session's advertised or discovered DAV collection.
func (session *Session) resolveRepositoryResource(base, reference string) (string, error) {
	resolved, err := resolveAdvertisedURL(base, reference)
	if err != nil {
		return "", err
	}
	if _, err := confinedRelpath(session.davCollectionRoot(), resolved); err != nil {
		return "", illegalRepositoryURL(reference)
	}
	return resolved, nil
}

// stubBase returns the immutable discovery URL against which advertised DAV
// stubs were received, falling back to RepositoryRoot or url on synthetic
// struct-literal sessions in tests.
func (session *Session) stubBase() string {
	if session.optionsURL != "" {
		return session.optionsURL
	}
	if session.info.RepositoryRoot != "" {
		return session.info.RepositoryRoot
	}
	return session.url
}

// Reparent moves the session anchor within the same repository, preserving any
// single trailing slash on rawURL while keeping advertised DAV stubs anchored
// to the original discovery URL.
func (session *Session) Reparent(ctx context.Context, rawURL string) error {
	if _, err := session.prepareState(ctx); err != nil {
		return err
	}
	if _, err := session.repositoryRelpath(rawURL); err != nil {
		return err
	}
	session.url = rawURL
	return nil
}

// RepositoryRoot returns the repository root URL discovered at open time.
func (session *Session) RepositoryRoot(ctx context.Context) (string, error) {
	if _, err := session.prepareState(ctx); err != nil {
		return "", err
	}
	return session.info.RepositoryRoot, nil
}

// UUID returns the repository identifier advertised by the server.
func (session *Session) UUID(ctx context.Context) (string, error) {
	if _, err := session.prepareState(ctx); err != nil {
		return "", err
	}
	return session.info.UUID, nil
}

// HasCapability reports whether the server supports the requested operation.
func (session *Session) HasCapability(ctx context.Context, capability ra.Capability) (bool, error) {
	if _, err := session.prepareState(ctx); err != nil {
		return false, err
	}
	// libsvn_ra_serf/options.c:701: both commit protocols accept revprops.
	return capability == ra.CapabilityCommitRevprops || session.info.Capabilities[capability], nil
}

// LatestRevision queries the server for the youngest repository revision.
func (session *Session) LatestRevision(ctx context.Context) (svn.Revnum, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if !session.info.Youngest.IsValid() {
		return session.legacyLatestRevision(ctx)
	}
	info, _, err := discover(ctx, session.transport, session.optionsURL)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if !info.Youngest.IsValid() {
		return svn.InvalidRevnum, svn.ErrRADAVResponseHeaderBadness
	}
	return info.Youngest, nil
}

// RevProps returns revision properties without DAV metadata.
func (session *Session) RevProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	// libsvn_ra_serf/serf.c: serf__rev_proplist. A labelled VCC
	// PROPFIND returns the baseline's properties, not a checked-in href.
	var resource string
	var headers http.Header
	if session.info.RevStub == "" && !revision.IsValid() {
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return nil, err
		}
	}
	if session.info.RevStub == "" {
		resource, err = session.legacyVCC(ctx)
		headers = http.Header{davxml.Label: {fmt.Sprint(revision)}}
	} else {
		resource, err = session.revisionPropURL(ctx, revision)
	}
	if err != nil {
		return nil, err
	}
	responses, err := session.propfindHeaders(ctx, resource, "0", headers)
	if err != nil {
		return nil, err
	}
	if len(responses) != 1 {
		return nil, malformed("revision PROPFIND returned %d responses", len(responses))
	}
	// ra_serf/property.c: svnname_from_wirename and keep_only_regular_props
	// discard DAV live metadata, even when authz hides the actual revprops.
	return versionedProps(successfulProperties(responses[0]))
}

// RevProp returns a revision property and whether it exists.
func (session *Session) RevProp(ctx context.Context, revision svn.Revnum, name string) ([]byte, bool, error) {
	props, err := session.RevProps(ctx, revision)
	if err != nil {
		return nil, false, err
	}
	value, found := props[name]
	return value, found, nil
}

// ChangeRevProp sets or removes a revision property, checking oldValue unless dontCare is true.
func (session *Session) ChangeRevProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	return session.changeRevProp(ctx, revision, name, value, oldValue, dontCare)
}

// CheckPath returns the node kind, or svn.NodeNone if the path is missing.
func (session *Session) CheckPath(ctx context.Context, name string, revision svn.Revnum) (svn.NodeKind, error) {
	entry, err := session.Stat(ctx, name, revision)
	if err == nil && entry == nil {
		return svn.NodeNone, nil
	}
	if err != nil {
		return svn.NodeUnknown, err
	}
	return entry.Kind, nil
}

// Stat returns a directory entry, or nil for a missing path.
func (session *Session) Stat(ctx context.Context, name string, revision svn.Revnum) (*svn.Dirent, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	resource, _, err := session.revisionURL(ctx, revision, name)
	if err != nil {
		return nil, err
	}
	responses, err := session.propfind(ctx, resource, "0")
	// libsvn_ra_serf/stat.c:275: missing paths have no dirent.
	if errors.Is(err, svn.ErrFSNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(responses) == 0 {
		return nil, nil
	}
	return direntFromProperties(path.Base(strings.TrimSuffix(name, "/")), successfulProperties(responses[0]))
}

// maxInitialGetDirCap bounds upfront Dirent slice capacity derived from an
// untrusted PROPFIND multistatus response count so millions of empty
// <D:response/> elements cannot trigger a multi-hundred-MiB allocation before
// the first child entry is validated.
const maxInitialGetDirCap = 256

// extractDirChildName resolves a PROPFIND Depth:1 <D:href> against the queried
// collection's canonical origin and path, returning isSelf=true for the
// collection itself, or a validated single-segment child basename free of
// cross-origin authorities, ".", "..", "/", and NUL bytes.
func extractDirChildName(href, resourceOrigin, parentPath string) (string, bool, error) {
	trimmedHref := strings.TrimSpace(href)
	if trimmedHref == "" || strings.ContainsAny(trimmedHref, "?#") {
		return "", false, malformed("invalid PROPFIND href %q", sanitizeTransportURL(trimmedHref))
	}
	parsed, err := url.Parse(trimmedHref)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false, malformed("invalid PROPFIND href %q", sanitizeTransportURL(trimmedHref))
	}
	if parsed.Scheme != "" || parsed.Host != "" || strings.HasPrefix(trimmedHref, "//") {
		if resourceOrigin == "" || canonicalOrigin(parsed) != resourceOrigin {
			return "", false, malformed("cross-origin PROPFIND href %q", sanitizeTransportURL(trimmedHref))
		}
	}
	escaped := parsed.EscapedPath()
	hrefPath, ok := normalizeURLPath(escaped)
	if !ok {
		return "", false, malformed("invalid PROPFIND href path %q", sanitizeTransportURL(trimmedHref))
	}
	if hrefPath == parentPath {
		return "", true, nil
	}
	prefix := parentPath + "/"
	if !strings.HasPrefix(hrefPath, prefix) {
		return "", false, malformed("PROPFIND child href %q is outside %q", sanitizeTransportURL(trimmedHref), parentPath)
	}
	childName := hrefPath[len(prefix):]
	if childName == "" || strings.Contains(childName, "/") || !isSafeCanonicalRelpath(childName) {
		return "", false, malformed("invalid PROPFIND child name %q", childName)
	}
	return childName, false, nil
}

// GetDir returns sorted children, the resolved revision and the directory properties.
func (session *Session) GetDir(ctx context.Context, name string, revision svn.Revnum, fields svn.DirentFields) ([]svn.Dirent, svn.Revnum, svn.Props, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	resource, resolved, err := session.revisionURL(ctx, revision, name)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	responses, err := session.propfind(ctx, resource, "1")
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	if len(responses) == 0 {
		return nil, svn.InvalidRevnum, nil, svn.NewError(svn.ErrFSNotFound, name)
	}
	resourceURL, parseResourceErr := url.Parse(resource)
	if parseResourceErr != nil {
		return nil, svn.InvalidRevnum, nil, malformed("invalid directory resource URL")
	}
	resourceOrigin := canonicalOrigin(resourceURL)
	resourcePath := strings.TrimSuffix(resourceURL.Path, "/")
	entries := make([]svn.Dirent, 0, min(max(0, len(responses)-1), maxInitialGetDirCap))
	var props svn.Props
	for _, response := range responses {
		childName, isSelf, hrefErr := extractDirChildName(response.Href, resourceOrigin, resourcePath)
		if hrefErr != nil {
			return nil, svn.InvalidRevnum, nil, hrefErr
		}
		properties := successfulProperties(response)
		if isSelf {
			props, err = versionedProps(properties)
			if err != nil {
				return nil, svn.InvalidRevnum, nil, err
			}
			continue
		}
		entry, parseErr := direntFromProperties(childName, properties)
		if parseErr != nil {
			return nil, svn.InvalidRevnum, nil, parseErr
		}
		entries = append(entries, maskDirent(*entry, fields))
	}
	sortDirents(entries)
	return entries, resolved, props, nil
}

// List reports name and its descendants by absolute repository path, respecting the requested depth.
func (session *Session) List(ctx context.Context, name string, revision svn.Revnum, patterns []string, depth svn.Depth, fields svn.DirentFields, handler func(string, *svn.Dirent) error) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	if depth < svn.DepthEmpty && depth != svn.DepthUnknown {
		return svn.ErrReposBadArgs
	}
	start, err := session.Stat(ctx, name, revision)
	if err != nil {
		return err
	}
	if start == nil {
		resource, _, urlErr := session.revisionURL(ctx, revision, name)
		if urlErr != nil {
			return urlErr
		}
		return svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("'%s' path not found", svnpath.URIEncode(responsePath(resource))))
	}
	if patterns != nil && len(patterns) == 0 {
		return nil
	}
	anchor, err := session.sessionAnchor()
	if err != nil {
		return err
	}
	walker := listWalker{session: session, anchor: anchor, revision: revision, patterns: patterns, fields: fields, handler: handler}
	return walker.walk(ctx, name, *start, depth)
}

type listWalker struct {
	session  *Session
	anchor   string
	revision svn.Revnum
	patterns []string
	fields   svn.DirentFields
	handler  func(string, *svn.Dirent) error
}

func (w *listWalker) walk(ctx context.Context, name string, entry svn.Dirent, depth svn.Depth) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	full := "/" + path.Join(w.anchor, name)
	if w.handler != nil && svnutf.Matches(w.patterns, full) {
		masked := maskDirent(entry, w.fields)
		masked.Path = full
		if err := w.handler(full, &masked); err != nil {
			return err
		}
	}
	if entry.Kind != svn.NodeDir || depth == svn.DepthEmpty {
		return nil
	}
	children, _, _, err := w.session.GetDir(ctx, name, w.revision, svn.DirentAll)
	if err != nil {
		return err
	}
	childDepth := svn.DepthEmpty
	if depth == svn.DepthInfinity || depth == svn.DepthUnknown {
		childDepth = svn.DepthInfinity
	}
	for _, child := range children {
		if depth == svn.DepthFiles && child.Kind == svn.NodeDir {
			continue
		}
		if err := w.walk(ctx, path.Join(name, child.Path), child, childDepth); err != nil {
			return err
		}
	}
	return nil
}

// GetCommitEditor creates an editor that starts a DAV transaction on OpenRoot.
func (session *Session) GetCommitEditor(ctx context.Context, revprops svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	if _, err := session.prepareState(ctx); err != nil {
		return nil, err
	}
	return session.startCommit(revprops, lockTokens, keepLocks, callback)
}

// Lock locks paths in sorted order and reports each result to callback if provided.
func (session *Session) Lock(ctx context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	return session.lock(ctx, pathRevisions, comment, steal, callback)
}

// Unlock releases locks, looking up missing tokens when breaking locks.
func (session *Session) Unlock(ctx context.Context, pathTokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	return session.unlock(ctx, pathTokens, breakLock, callback)
}

// Close releases idle HTTP connections on a transport owned by this session.
func (session *Session) Close() error {
	if session != nil && session.transport != nil && session.transport.owned != nil {
		session.transport.owned.CloseIdleConnections()
	}
	return nil
}
