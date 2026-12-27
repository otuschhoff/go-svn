package radav

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

type property struct {
	XMLName xml.Name
	Attr    []xml.Attr `xml:",any,attr"`
	Text    string     `xml:",chardata"`
	Inner   string     `xml:",innerxml"`
	Href    string     `xml:"href"`
}

type propertySet struct {
	Values []property `xml:",any"`
}

type propstat struct {
	Properties propertySet `xml:"prop"`
	Status     string      `xml:"status"`
}

type propResponse struct {
	Href      string     `xml:"href"`
	Propstats []propstat `xml:"propstat"`
}

type multistatus struct {
	Responses []propResponse `xml:"response"`
}

func (session *Session) propfind(ctx context.Context, rawURL, depth string) ([]propResponse, error) {
	return session.propfindHeaders(ctx, rawURL, depth, nil)
}

const maxDAVMetadataBytes = 64 << 20

func readDAVMetadataBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read DAV metadata response: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, malformed("DAV metadata response exceeds %d bytes", limit)
	}
	return data, nil
}

//nolint:gochecknoglobals // immutable PROPFIND allprop XML payload reused across metadata calls
var propfindAllpropBody = []byte(`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`)

func (session *Session) propfindHeaders(ctx context.Context, rawURL, depth string, extra http.Header) ([]propResponse, error) {
	headers := http.Header{"Content-Type": []string{contentXML}, davxml.Depth: []string{depth}}
	for name, values := range extra {
		headers[name] = append([]string(nil), values...)
	}
	response, err := session.transport.request(ctx, "PROPFIND", rawURL, propfindAllpropBody, headers)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusMultiStatus {
		defer drainAndClose(response)
		return nil, responseError(response)
	}
	defer response.Body.Close()
	responseBody, err := readDAVMetadataBody(response.Body, maxDAVMetadataBytes)
	if err != nil {
		return nil, err
	}
	var result multistatus
	if err := davxml.PropertyDecoder(responseBody).Decode(&result); err != nil {
		return nil, malformed("invalid multistatus: %v", err)
	}
	return result.Responses, nil
}

func (session *Session) revisionURL(ctx context.Context, revision svn.Revnum, name string) (string, svn.Revnum, error) {
	if err := validateRelpath(name); err != nil {
		return "", svn.InvalidRevnum, err
	}
	anchor, err := session.sessionAnchor()
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	return session.repositoryRevisionURL(ctx, revision, path.Join(anchor, name))
}

func (session *Session) repositoryRevisionURL(ctx context.Context, revision svn.Revnum, name string) (string, svn.Revnum, error) {
	if !revision.IsValid() {
		var err error
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return "", svn.InvalidRevnum, err
		}
	}
	if !revision.IsValid() {
		return "", svn.InvalidRevnum, malformed("repository did not advertise a youngest revision")
	}
	if session.info.RevRootStub == "" {
		collection, _, discovered, err := session.legacyRevisionResources(ctx, revision)
		if err != nil {
			return "", svn.InvalidRevnum, err
		}
		return appendURLPath(collection, name), discovered, nil
	}
	stub, err := resolveURL(session.stubBase(), session.info.RevRootStub)
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	return appendURLPath(stub, strconv.FormatInt(int64(revision), 10), name), revision, nil
}

// isSafeCanonicalRelpath reports whether value is a canonical Subversion
// relative path free of NUL bytes, empty "//" or leading/trailing "/" segments,
// "." segments, and ".." parent-traversal segments.
func isSafeCanonicalRelpath(value string) bool {
	if value == "" {
		return true
	}
	segStart := 0
	for i := 0; i <= len(value); i++ {
		if i < len(value) && value[i] == 0 {
			return false
		}
		if i == len(value) || value[i] == '/' {
			seg := value[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
			segStart = i + 1
		}
	}
	return true
}

func validateRelpath(name string) error {
	if !isSafeCanonicalRelpath(name) {
		return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("repository-relative path %q", name))
	}
	return nil
}

func (session *Session) revisionPropURL(ctx context.Context, revision svn.Revnum) (string, error) {
	if !revision.IsValid() {
		var err error
		revision, err = session.LatestRevision(ctx)
		if err != nil {
			return "", err
		}
	}
	if !revision.IsValid() {
		return "", malformed("repository did not advertise a youngest revision")
	}
	if session.info.RevStub == "" {
		_, baseline, _, err := session.legacyRevisionResources(ctx, revision)
		return baseline, err
	}
	stub, err := resolveURL(session.stubBase(), session.info.RevStub)
	if err != nil {
		return "", err
	}
	return appendURLPath(stub, strconv.FormatInt(int64(revision), 10)), nil
}

func (session *Session) legacyLatestRevision(ctx context.Context) (svn.Revnum, error) {
	vcc, err := session.legacyVCC(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	responses, err := session.propfind(ctx, vcc, "0")
	if err != nil {
		return svn.InvalidRevnum, err
	}
	baseline, ok := responseDAVHref(responses, "checked-in")
	if !ok {
		return svn.InvalidRevnum, malformed("checked-in baseline is missing")
	}
	baseline, err = session.resolveRepositoryResource(vcc, baseline)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	responses, err = session.propfind(ctx, baseline, "0")
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if len(responses) == 0 {
		return svn.InvalidRevnum, malformed("baseline PROPFIND returned no responses")
	}
	prop, ok := findProperty(successfulProperties(responses[0]), nsDAV, "version-name")
	if !ok {
		return svn.InvalidRevnum, malformed("baseline version-name is missing")
	}
	value, err := strconv.ParseInt(strings.TrimSpace(prop.Text), 10, 64)
	if err != nil || value < 0 {
		return svn.InvalidRevnum, malformed("invalid baseline version-name %q", prop.Text)
	}
	return svn.Revnum(value), nil
}

func (session *Session) reportResource(ctx context.Context) (string, error) {
	if session.info.MeResource != "" {
		return resolveURL(session.stubBase(), session.info.MeResource)
	}
	return session.legacyVCC(ctx)
}

func (session *Session) legacyVCC(ctx context.Context) (string, error) {
	if cached := session.legacyVCCURL.Load(); cached != nil {
		return *cached, nil
	}
	ancestor, responses, err := session.legacyAncestor(ctx)
	if err != nil {
		return "", err
	}
	vcc, ok := responseDAVHref(responses, "version-controlled-configuration")
	if !ok {
		return "", malformed("version-controlled configuration is missing")
	}
	resolved, err := session.resolveRepositoryResource(ancestor, vcc)
	if err != nil {
		return "", err
	}
	session.legacyVCCURL.Store(&resolved)
	return resolved, nil
}

func (session *Session) legacyRevisionResources(ctx context.Context, revision svn.Revnum) (string, string, svn.Revnum, error) {
	vcc, err := session.legacyVCC(ctx)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	responses, err := session.propfindHeaders(ctx, vcc, "0", http.Header{davxml.Label: []string{strconv.FormatInt(int64(revision), 10)}})
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	// libsvn_ra_serf/property.c:664,715: Label selects the baseline
	// directly. Only an unlabelled VCC needs checked-in discovery.
	if len(responses) == 0 {
		return "", "", svn.InvalidRevnum, malformed("baseline PROPFIND returned no responses")
	}
	baseline, err := session.resolveRepositoryResource(vcc, responses[0].Href)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	collection, ok := responseDAVHref(responses, "baseline-collection")
	if !ok {
		return "", "", svn.InvalidRevnum, malformed("baseline collection is missing")
	}
	collection, err = session.resolveRepositoryResource(baseline, collection)
	if err != nil {
		return "", "", svn.InvalidRevnum, err
	}
	return collection, baseline, revision, nil
}

func responseDAVHref(responses []propResponse, local string) (string, bool) {
	if len(responses) == 0 {
		return "", false
	}
	prop, ok := findProperty(successfulProperties(responses[0]), nsDAV, local)
	href := strings.TrimSpace(prop.Href)
	return href, ok && href != ""
}

func appendURLPath(rawURL string, elements ...string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	parts := make([]string, 0, 1+len(elements))
	parts = append(parts, parsed.Path)
	parts = append(parts, elements...)
	parsed.Path = path.Join(parts...)
	return parsed.String()
}

func successfulProperties(response propResponse) []property {
	var result []property
	for _, stat := range response.Propstats {
		if strings.Contains(stat.Status, " 200 ") {
			result = append(result, stat.Properties.Values...)
		}
	}
	return result
}

func findProperty(properties []property, space, local string) (property, bool) {
	for _, value := range properties {
		if value.XMLName.Space == space && value.XMLName.Local == local {
			return value, true
		}
	}
	return property{}, false
}

func versionedProps(properties []property) (svn.Props, error) {
	result := make(svn.Props)
	for _, value := range properties {
		name := davxml.PropertyName(value.XMLName)
		if name == "" {
			continue
		}
		data := []byte(value.Text)
		for _, attribute := range value.Attr {
			if attribute.Name.Space == nsDAVSVN && attribute.Name.Local == "encoding" && attribute.Value == "base64" {
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value.Text))
				if err != nil {
					return nil, malformed("invalid base64 property %s", name)
				}
				data = decoded
			}
		}
		result[name] = data
	}
	return result, nil
}

func direntFromProperties(name string, properties []property) (*svn.Dirent, error) {
	entry := &svn.Dirent{Path: name, CreatedRev: svn.InvalidRevnum}
	resource, ok := findProperty(properties, nsDAV, "resourcetype")
	if !ok {
		return nil, malformed("resource %s has no type", name)
	}
	entry.Kind = svn.NodeFile
	if strings.Contains(resource.Inner, "collection") {
		entry.Kind = svn.NodeDir
	}
	if value, ok := findProperty(properties, nsDAV, "getcontentlength"); ok && strings.TrimSpace(value.Text) != "" {
		size, err := strconv.ParseInt(strings.TrimSpace(value.Text), 10, 64)
		if err != nil || size < 0 {
			return nil, malformed("invalid content length for %s", name)
		}
		entry.Size = size
	}
	if value, ok := findProperty(properties, nsDAV, "version-name"); ok {
		revision, err := strconv.ParseInt(strings.TrimSpace(value.Text), 10, 64)
		if err != nil || revision < 0 {
			return nil, malformed("invalid version for %s", name)
		}
		entry.CreatedRev = svn.Revnum(revision)
	}
	if value, ok := findProperty(properties, nsDAV, "creationdate"); ok && strings.TrimSpace(value.Text) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value.Text))
		if err != nil {
			return nil, malformed("invalid creation date for %s", name)
		}
		entry.Time = parsed
	}
	if value, ok := findProperty(properties, nsDAV, "creator-displayname"); ok {
		entry.LastAuthor = value.Text
	}
	hasProps, err := hasVersionedProps(properties)
	if err != nil {
		return nil, err
	}
	entry.HasProps = hasProps
	return entry, nil
}

func hasVersionedProps(properties []property) (bool, error) {
	if value, ok := findProperty(properties, nsDAVSVN, "deadprop-count"); ok {
		return strings.TrimSpace(value.Text) != "0", nil
	}
	props, err := versionedProps(properties)
	return len(props) > 0, err
}

func maskDirent(entry svn.Dirent, fields svn.DirentFields) svn.Dirent {
	if fields&svn.DirentKind == 0 {
		entry.Kind = svn.NodeUnknown
	}
	if fields&svn.DirentSize == 0 {
		entry.Size = 0
	}
	if fields&svn.DirentHasProps == 0 {
		entry.HasProps = false
	}
	if fields&svn.DirentCreatedRev == 0 {
		entry.CreatedRev = svn.InvalidRevnum
	}
	if fields&svn.DirentTime == 0 {
		entry.Time = time.Time{}
	}
	if fields&svn.DirentLastAuthor == 0 {
		entry.LastAuthor = ""
	}
	return entry
}

func sortDirents(entries []svn.Dirent) {
	slices.SortFunc(entries, func(a, b svn.Dirent) int { return cmp.Compare(a.Path, b.Path) })
}

func responsePath(href string) string {
	parsed, err := url.Parse(href)
	if err != nil {
		return href
	}
	return strings.TrimSuffix(parsed.Path, "/")
}
