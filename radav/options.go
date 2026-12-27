package radav

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

// ServerInfo describes the repository and DAV endpoints advertised by OPTIONS.
type ServerInfo struct {
	RepositoryRoot string
	UUID           string
	Youngest       svn.Revnum
	MeResource     string
	RevRootStub    string
	RevStub        string
	TxnRootStub    string
	TxnStub        string
	VTxnRootStub   string
	VTxnStub       string
	BulkUpdates    string
	SupportedPosts map[string]bool
	Capabilities   map[ra.Capability]bool
}

//nolint:gochecknoglobals // immutable OPTIONS XML request payload reused across discovery and LatestRevision calls
var optionsRequestBody = []byte(`<D:options xmlns:D="DAV:"><D:activity-collection-set/></D:options>`)

func discover(ctx context.Context, transport *transport, rawURL string) (ServerInfo, string, error) {
	response, err := transport.request(ctx, "OPTIONS", rawURL, optionsRequestBody, http.Header{"Content-Type": []string{contentXML}})
	if err != nil {
		return ServerInfo{}, rawURL, err
	}
	defer drainAndClose(response)
	corrected := rawURL
	if response.Request != nil && response.Request.URL != nil {
		corrected = response.Request.URL.String()
	}
	if !isHTTPSuccess(response.StatusCode) {
		return ServerInfo{}, corrected, responseError(response)
	}
	info := ServerInfo{
		UUID: response.Header.Get(davxml.RepositoryUUID), MeResource: response.Header.Get(davxml.MeResource),
		RevRootStub: response.Header.Get(davxml.RevRootStub), RevStub: response.Header.Get(davxml.RevStub),
		TxnRootStub: response.Header.Get(davxml.TxnRootStub), TxnStub: response.Header.Get(davxml.TxnStub),
		VTxnRootStub: response.Header.Get(davxml.VTxnRootStub), VTxnStub: response.Header.Get(davxml.VTxnStub),
		BulkUpdates: response.Header.Get(davxml.AllowBulkUpdates), SupportedPosts: make(map[string]bool),
		Youngest: svn.InvalidRevnum,
	}
	root := response.Header.Get(davxml.RepositoryRoot)
	if root == "" {
		root = corrected
	}
	info.RepositoryRoot, err = resolveAdvertisedURL(corrected, root)
	if err != nil {
		return ServerInfo{}, corrected, err
	}
	if err := info.resolveStubs(corrected); err != nil {
		return ServerInfo{}, corrected, err
	}
	if raw := response.Header.Get(davxml.YoungestRev); raw != "" {
		number, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || number < 0 {
			return ServerInfo{}, corrected, svn.NewError(svn.ErrRADAVResponseHeaderBadness, fmt.Sprintf("invalid youngest revision %q", raw))
		}
		info.Youngest = svn.Revnum(number)
	}
	for _, token := range strings.FieldsFunc(strings.Join(response.Header.Values(davxml.SupportedPosts), ","), func(r rune) bool { return r == ',' || r == ' ' }) {
		info.SupportedPosts[token] = true
	}
	info.Capabilities = advertisedCapabilities(response.Header.Values(davxml.DAVHeader))
	return info, corrected, nil
}

// resolveStubs resolves and retains all HTTPv2 stubs against the OPTIONS
// discovery URL (RFC 3986 Section 5.1.3) so subsequent Reparent calls to
// deeper subpaths (e.g. "/repo/trunk/") never shift relative stubs such as
// "!svn/rvr" or "!svn/me" off the repository mount point.
func (info *ServerInfo) resolveStubs(corrected string) error {
	for _, stub := range [...]*string{
		&info.MeResource, &info.RevRootStub, &info.RevStub,
		&info.TxnRootStub, &info.TxnStub, &info.VTxnRootStub, &info.VTxnStub,
	} {
		if *stub == "" {
			continue
		}
		resolved, stubErr := resolveAdvertisedURL(corrected, *stub)
		if stubErr != nil {
			return stubErr
		}
		if _, confErr := confinedRelpath(info.RepositoryRoot, resolved); confErr != nil {
			return illegalRepositoryURL(*stub)
		}
		*stub = resolved
	}
	return nil
}

// resolveAdvertisedURL validates a raw OPTIONS-advertised repository root or
// stub reference before RFC 3986 ResolveReference can collapse ".." segments,
// rejecting query/fragment delimiters, encoded slashes, ".", "..", "//", and NUL.
func resolveAdvertisedURL(base, reference string) (string, error) {
	if strings.ContainsAny(reference, "?#") {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV reference %q", sanitizeTransportURL(reference)))
	}
	refURL, err := url.Parse(reference)
	if err != nil || refURL.Opaque != "" || refURL.User != nil || refURL.ForceQuery || refURL.RawQuery != "" || refURL.Fragment != "" {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV reference %q", sanitizeTransportURL(reference)))
	}
	escaped := refURL.EscapedPath()
	if containsEncodedSlash(escaped) {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV reference %q", sanitizeTransportURL(reference)))
	}
	decoded, err := url.PathUnescape(escaped)
	if err != nil || strings.Contains(decoded, "//") || !isSafeCanonicalRelpath(strings.Trim(decoded, "/")) {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV reference %q", sanitizeTransportURL(reference)))
	}
	return resolveURL(base, reference)
}

func advertisedCapabilities(headers []string) map[ra.Capability]bool {
	known := [...]ra.Capability{
		"replay-rev-resource", ra.CapabilityDepth, ra.CapabilityMergeinfo,
		ra.CapabilityLogRevprops, ra.CapabilityPartialReplay, ra.CapabilityAtomicRevprops,
		ra.CapabilityInheritedProps, ra.CapabilityEphemeralTxnprops, ra.CapabilityList,
		ra.CapabilitySvndiff1, ra.CapabilitySvndiff2,
	}
	capabilities := make(map[ra.Capability]bool)
	for _, value := range headers {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			if strings.HasSuffix(token, "/reverse-file-revs") {
				capabilities[ra.CapabilityFileRevsReverse] = true
				continue
			}
			for _, capability := range known {
				if strings.HasSuffix(token, "/"+string(capability)) {
					capabilities[capability] = true
					break
				}
			}
		}
	}
	return capabilities
}

func resolveURL(base, reference string) (string, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		// Never wrap *url.Error with %w: url.Error.URL holds the unredacted input.
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV base URL %q", sanitizeTransportURL(base)))
	}
	referenceURL, err := url.Parse(reference)
	if err != nil || referenceURL.Opaque != "" || referenceURL.Fragment != "" || strings.Contains(reference, "#") {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid DAV reference %q", sanitizeTransportURL(reference)))
	}
	referenceURL.User = nil
	resolved := baseURL.ResolveReference(referenceURL)
	baseOrigin := canonicalOrigin(baseURL)
	if baseOrigin == "" || canonicalOrigin(resolved) != baseOrigin {
		return "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("cross-origin DAV reference %q", sanitizeTransportURL(reference)))
	}
	return resolved.String(), nil
}
