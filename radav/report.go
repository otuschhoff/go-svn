package radav

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func isHTTPSuccess(statusCode int) bool {
	return statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
}

func (session *Session) report(ctx context.Context, rawURL string, body []byte, decode func(*xml.Decoder) error) error {
	response, err := session.transport.request(ctx, "REPORT", rawURL, body, http.Header{"Content-Type": []string{contentXML}})
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if !isHTTPSuccess(response.StatusCode) {
		return responseError(response)
	}
	return decode(xml.NewDecoder(response.Body))
}

// reportElements streams matching SVN elements without buffering the report.
// Only the decoder's EOF ends the report; visitor errors pass through unchanged.
func (session *Session) reportElements(ctx context.Context, rawURL string, body []byte, local string, visit func(*xml.Decoder, xml.StartElement) error) error {
	return session.report(ctx, rawURL, body, func(decoder *xml.Decoder) error {
		for ctx.Err() == nil {
			token, err := decoder.Token()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read DAV %s element: %w", local, err)
			}
			start, ok := token.(xml.StartElement)
			if !ok || start.Name.Space != nsSVN || start.Name.Local != local {
				continue
			}
			if err := visit(decoder, start); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

func xmlText(builder *strings.Builder, name, value string) {
	builder.WriteByte('<')
	builder.WriteString(name)
	builder.WriteByte('>')
	_ = xml.EscapeText(builder, []byte(value))
	builder.WriteString("</")
	builder.WriteString(name)
	builder.WriteByte('>')
}

func (session *Session) reportURL(ctx context.Context, revision svn.Revnum) (string, error) {
	rawURL, _, err := session.revisionURL(ctx, revision, "")
	return rawURL, err
}

// DatedRevision finds the youngest revision committed at or before date.
func (session *Session) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	rawURL, err := session.reportResource(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	body := `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>` + svn.FormatDate(date) + `</D:creationdate></S:dated-rev-report>`
	var response struct {
		Revision svn.Revnum `xml:"version-name"`
	}
	response.Revision = svn.InvalidRevnum
	err = session.report(ctx, rawURL, []byte(body), func(decoder *xml.Decoder) error { return decoder.Decode(&response) })
	if err == nil && !response.Revision.IsValid() {
		err = malformed("dated revision response omitted version-name")
	}
	return response.Revision, err
}

// GetLocations maps requested revisions to the historical paths of name at peg.
func (session *Session) GetLocations(ctx context.Context, name string, peg svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	if err = validateRelpath(name); err != nil {
		return nil, err
	}
	rawURL, err := session.reportURL(ctx, peg)
	if err != nil {
		return nil, err
	}
	var body strings.Builder
	body.WriteString(`<S:get-locations xmlns:S="svn:">`)
	xmlText(&body, "S:path", name)
	xmlText(&body, "S:peg-revision", strconv.FormatInt(int64(peg), 10))
	for _, revision := range revisions {
		xmlText(&body, "S:location-revision", strconv.FormatInt(int64(revision), 10))
	}
	body.WriteString(`</S:get-locations>`)
	result := make(map[svn.Revnum]string)
	err = session.reportElements(ctx, rawURL, []byte(body.String()), "location", func(_ *xml.Decoder, start xml.StartElement) error {
		revision := svn.InvalidRevnum
		var location string
		for _, attribute := range start.Attr {
			switch attribute.Name.Local {
			case "rev":
				value, parseErr := strconv.ParseInt(attribute.Value, 10, 64)
				if parseErr != nil {
					return fmt.Errorf("parse location revision: %w", parseErr)
				}
				revision = svn.Revnum(value)
			case "path":
				location = attribute.Value
			}
		}
		if !revision.IsValid() {
			return malformed("location has invalid revision")
		}
		result[revision] = location
		return nil
	})
	return result, err
}

// GetLocationSegments reports consecutive ranges of revisions sharing the same path.
func (session *Session) GetLocationSegments(ctx context.Context, name string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	if err = validateRelpath(name); err != nil {
		return err
	}
	rawURL, err := session.reportURL(ctx, peg)
	if err != nil {
		return err
	}
	var body strings.Builder
	body.WriteString(`<S:get-location-segments xmlns:S="svn:">`)
	xmlText(&body, "S:path", name)
	xmlText(&body, "S:peg-revision", strconv.FormatInt(int64(peg), 10))
	xmlText(&body, "S:start-revision", strconv.FormatInt(int64(start), 10))
	xmlText(&body, "S:end-revision", strconv.FormatInt(int64(end), 10))
	body.WriteString(`</S:get-location-segments>`)
	return session.reportElements(ctx, rawURL, []byte(body.String()), "location-segment", func(_ *xml.Decoder, startElement xml.StartElement) error {
		segment, parseErr := decodeLocationSegment(startElement)
		if parseErr != nil || handler == nil {
			return parseErr
		}
		return handler(segment)
	})
}

func decodeLocationSegment(startElement xml.StartElement) (ra.LocationSegment, error) {
	segment := ra.LocationSegment{RangeStart: svn.InvalidRevnum, RangeEnd: svn.InvalidRevnum}
	for _, attribute := range startElement.Attr {
		switch attribute.Name.Local {
		case "path":
			segment.Path = attribute.Value
		case "range-start", "range-end":
			value, err := strconv.ParseInt(attribute.Value, 10, 64)
			if err != nil {
				return segment, fmt.Errorf("parse location %s: %w", attribute.Name.Local, err)
			}
			if attribute.Name.Local == "range-start" {
				segment.RangeStart = svn.Revnum(value)
			} else {
				segment.RangeEnd = svn.Revnum(value)
			}
		}
	}
	if !segment.RangeStart.IsValid() || !segment.RangeEnd.IsValid() {
		return segment, malformed("location segment has invalid range")
	}
	return segment, nil
}

// GetDeletedRev finds the revision that deleted name between peg and end.
func (session *Session) GetDeletedRev(ctx context.Context, name string, peg, end svn.Revnum) (svn.Revnum, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if err = validateRelpath(name); err != nil {
		return svn.InvalidRevnum, err
	}
	rawURL, err := session.reportURL(ctx, peg)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	var body strings.Builder
	body.WriteString(`<S:get-deleted-rev-report xmlns:S="svn:">`)
	xmlText(&body, "S:path", name)
	xmlText(&body, "S:peg-revision", strconv.FormatInt(int64(peg), 10))
	xmlText(&body, "S:end-revision", strconv.FormatInt(int64(end), 10))
	body.WriteString(`</S:get-deleted-rev-report>`)
	var response struct {
		Revision svn.Revnum `xml:"version-name"`
	}
	response.Revision = svn.InvalidRevnum
	err = session.report(ctx, rawURL, []byte(body.String()), func(decoder *xml.Decoder) error { return decoder.Decode(&response) })
	if err == nil && !response.Revision.IsValid() {
		err = malformed("deleted revision response omitted version-name")
	}
	return response.Revision, err
}

// GetMergeinfo fetches merge tracking data using the requested inheritance mode.
func (session *Session) GetMergeinfo(ctx context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	inheritanceName := [...]string{"explicit", "inherited", "nearest-ancestor"}
	if int(inheritance) >= len(inheritanceName) {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid mergeinfo inheritance")
	}
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range paths {
		if err = validateRelpath(name); err != nil {
			return nil, err
		}
	}
	rawURL, err := session.reportURL(ctx, revision)
	if err != nil {
		return nil, err
	}
	var body strings.Builder
	body.WriteString(`<S:mergeinfo-report xmlns:S="svn:">`)
	if revision.IsValid() {
		xmlText(&body, "S:revision", strconv.FormatInt(int64(revision), 10))
	}
	xmlText(&body, "S:inherit", inheritanceName[inheritance])
	if descendants {
		xmlText(&body, "S:include-descendants", "yes")
	}
	for _, name := range paths {
		xmlText(&body, "S:path", name)
	}
	body.WriteString(`</S:mergeinfo-report>`)
	result := make(map[string]mergeinfo.Mergeinfo)
	// Stream items so large mergeinfo reports honor cancellation and avoid buffering both XML structs and parsed maps.
	err = session.reportElements(ctx, rawURL, []byte(body.String()), "mergeinfo-item", func(decoder *xml.Decoder, start xml.StartElement) error {
		var item struct {
			Path string `xml:"mergeinfo-path"`
			Info string `xml:"mergeinfo-info"`
		}
		if decodeErr := decoder.DecodeElement(&item, &start); decodeErr != nil {
			return fmt.Errorf("decode mergeinfo item: %w", decodeErr)
		}
		parsed, parseErr := mergeinfo.Parse(item.Info)
		if parseErr != nil {
			return parseErr
		}
		result[strings.TrimPrefix(item.Path, "/")] = parsed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetInheritedProps returns ancestor properties grouped by path in report order.
func (session *Session) GetInheritedProps(ctx context.Context, name string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	if err = validateRelpath(name); err != nil {
		return nil, err
	}
	rawURL, err := session.reportURL(ctx, revision)
	if err != nil {
		return nil, err
	}
	var body strings.Builder
	body.WriteString(`<S:inherited-props-report xmlns:S="svn:">`)
	xmlText(&body, "S:path", name)
	if revision.IsValid() {
		xmlText(&body, "S:revision", strconv.FormatInt(int64(revision), 10))
	}
	body.WriteString(`</S:inherited-props-report>`)
	byPath := make(map[string]svn.Props)
	var order []string
	// Stream items so large inherited-props reports honor cancellation and avoid double buffering.
	// Each <S:iprop-item> carries one <S:iprop-path> followed by one or more
	// <S:iprop-propname> / <S:iprop-propval> pairs (mod_dav_svn/reports/inherited-props.c).
	err = session.reportElements(ctx, rawURL, []byte(body.String()), "iprop-item", func(decoder *xml.Decoder, start xml.StartElement) error {
		type ipropValue struct {
			Encoding string `xml:"encoding,attr"`
			Text     string `xml:",chardata"`
		}
		var item struct {
			Path   string       `xml:"iprop-path"`
			Names  []string     `xml:"iprop-propname"`
			Values []ipropValue `xml:"iprop-propval"`
		}
		if decodeErr := decoder.DecodeElement(&item, &start); decodeErr != nil {
			return fmt.Errorf("decode inherited property item: %w", decodeErr)
		}
		if len(item.Names) != len(item.Values) {
			return malformed("inherited property item has %d names and %d values", len(item.Names), len(item.Values))
		}
		if len(item.Names) == 0 {
			return nil
		}
		if byPath[item.Path] == nil {
			byPath[item.Path] = make(svn.Props, len(item.Names))
			order = append(order, item.Path)
		}
		for i, propName := range item.Names {
			decoded, valErr := decodeInheritedPropValue(item.Values[i].Encoding, item.Values[i].Text)
			if valErr != nil {
				return valErr
			}
			byPath[item.Path][propName] = decoded
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]ra.InheritedProps, 0, len(order))
	for _, itemPath := range order {
		result = append(result, ra.InheritedProps{Path: itemPath, Props: byPath[itemPath]})
	}
	return result, nil
}

func decodeInheritedPropValue(encoding, text string) ([]byte, error) {
	switch encoding {
	case "":
		return []byte(text), nil
	case encodingBase64:
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
		if err != nil {
			return nil, malformed("invalid inherited property encoding")
		}
		if decoded == nil {
			return []byte{}, nil
		}
		return decoded, nil
	default:
		return nil, malformed("unsupported inherited property encoding %q", encoding)
	}
}

// GetLocks returns locks under name within the requested depth.
func (session *Session) GetLocks(ctx context.Context, name string, depth svn.Depth) (map[string]*svn.Lock, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return nil, err
	}
	if err = validateRelpath(name); err != nil {
		return nil, err
	}
	anchor, err := session.sessionAnchor()
	if err != nil {
		return nil, err
	}
	var body strings.Builder
	body.WriteString(`<S:get-locks-report xmlns:S="svn:" depth="`)
	body.WriteString(depth.String())
	body.WriteString(`"></S:get-locks-report>`)
	rawURL := appendURLPath(session.url, name)
	result := make(map[string]*svn.Lock)
	requestedPath := "/" + strings.Trim(path.Join(anchor, name), "/")
	// Stream <S:lock> elements so large lock reports honor ctx cancellation
	// and avoid buffering both XML structs and the resulting lock map.
	err = session.reportElements(ctx, rawURL, []byte(body.String()), "lock", func(decoder *xml.Decoder, start xml.StartElement) error {
		var value struct {
			Path    string `xml:"path"`
			Token   string `xml:"token"`
			Owner   string `xml:"owner"`
			Comment string `xml:"comment"`
			IsDAV   bool   `xml:"is-dav-comment"`
			Created string `xml:"creationdate"`
			Expires string `xml:"expirationdate"`
		}
		if decodeErr := decoder.DecodeElement(&value, &start); decodeErr != nil {
			return fmt.Errorf("decode lock item: %w", decodeErr)
		}
		lock := &svn.Lock{Path: value.Path, Token: value.Token, Owner: value.Owner, Comment: value.Comment, IsDAVComment: value.IsDAV}
		if value.Created != "" {
			parsed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(value.Created))
			if parseErr != nil {
				return malformed("invalid lock creation date")
			}
			lock.CreationDate = parsed
		}
		if value.Expires != "" {
			parsed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(value.Expires))
			if parseErr != nil {
				return malformed("invalid lock expiration date")
			}
			lock.ExpirationDate = parsed
		}
		if lockMatchesDepth(requestedPath, lock.Path, depth) {
			result[lock.Path] = lock
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func lockMatchesDepth(requested, locked string, depth svn.Depth) bool {
	requested = strings.TrimSuffix(requested, "/")
	locked = strings.TrimSuffix(locked, "/")
	if requested == locked {
		return true
	}
	if len(locked) <= len(requested) || locked[len(requested)] != '/' || !strings.HasPrefix(locked, requested) {
		return false
	}
	if depth == svn.DepthInfinity {
		return true
	}
	if depth == svn.DepthFiles || depth == svn.DepthImmediates {
		return strings.IndexByte(locked[len(requested)+1:], '/') < 0
	}
	return false
}

// GetLock returns the lock on name, or nil if the path is not locked.
func (session *Session) GetLock(ctx context.Context, name string) (*svn.Lock, error) {
	locks, err := session.GetLocks(ctx, name, svn.DepthEmpty)
	if err != nil {
		return nil, err
	}
	for _, lock := range locks {
		return lock, nil
	}
	return nil, nil
}
