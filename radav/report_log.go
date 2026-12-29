package radav

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

type logPathXML struct {
	XMLName      xml.Name
	Path         string `xml:",chardata"`
	NodeKind     string `xml:"node-kind,attr"`
	TextModified string `xml:"text-mods,attr"`
	PropModified string `xml:"prop-mods,attr"`
	CopyfromPath string `xml:"copyfrom-path,attr"`
	CopyfromRev  string `xml:"copyfrom-rev,attr"`
}

type logRevPropXML struct {
	Name     string `xml:"name,attr"`
	Encoding string `xml:"encoding,attr"`
	Value    string `xml:",chardata"`
}

type logItemXML struct {
	Revision         *svn.Revnum     `xml:"version-name"`
	Author           string          `xml:"creator-displayname"`
	Date             string          `xml:"date"`
	CreationDate     string          `xml:"creationdate"`
	Comment          string          `xml:"comment"`
	Paths            []logPathXML    `xml:",any"`
	RevProps         []logRevPropXML `xml:"revprop"`
	HasChildren      *struct{}       `xml:"has-children"`
	SubtractiveMerge *struct{}       `xml:"subtractive-merge"`
}

// Log streams revision history to handler in server order.
func (session *Session) Log(ctx context.Context, options ra.LogOptions, handler func(*svn.LogEntry) error) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	for _, name := range options.Paths {
		if err = validateRelpath(name); err != nil {
			return err
		}
	}
	rawURL, err := session.reportURL(ctx, max(options.Start, options.End))
	if err != nil {
		return err
	}
	return session.reportElements(ctx, rawURL, logReportBody(options), "log-item", func(decoder *xml.Decoder, start xml.StartElement) error {
		var item logItemXML
		if decodeErr := decoder.DecodeElement(&item, &start); decodeErr != nil {
			return fmt.Errorf("decode log item: %w", decodeErr)
		}
		entry, decodeErr := decodeLogItem(item)
		if decodeErr != nil || handler == nil {
			return decodeErr
		}
		return handler(entry)
	})
}

func logReportBody(options ra.LogOptions) []byte {
	var body strings.Builder
	body.WriteString(`<S:log-report xmlns:S="svn:" xmlns:D="DAV:">`)
	if options.Start.IsValid() {
		xmlText(&body, "S:start-revision", strconv.FormatInt(int64(options.Start), 10))
	}
	if options.End.IsValid() {
		xmlText(&body, "S:end-revision", strconv.FormatInt(int64(options.End), 10))
	}
	if options.Limit > 0 {
		xmlText(&body, "S:limit", strconv.Itoa(options.Limit))
	}
	if options.DiscoverChangedPaths {
		body.WriteString(`<S:discover-changed-paths/>`)
	}
	if options.StrictNodeHistory {
		body.WriteString(`<S:strict-node-history/>`)
	}
	if options.IncludeMerged {
		body.WriteString(`<S:include-merged-revisions/>`)
	}
	body.WriteString(`<S:encode-binary-props/>`)
	if options.RevProps == nil {
		body.WriteString(`<S:all-revprops/>`)
	} else {
		if len(options.RevProps) == 0 {
			body.WriteString(`<S:no-revprops/>`)
		}
		for _, name := range options.RevProps {
			xmlText(&body, "S:revprop", name)
		}
	}
	for _, name := range options.Paths {
		xmlText(&body, "S:path", name)
	}
	body.WriteString(`</S:log-report>`)
	return []byte(body.String())
}

// parseDAVTimestamp decodes a DAV/SVN XML or HTTP header timestamp string.
// Canonical Subversion UTC microsecond dates, trailing-Z commentary, leap
// seconds (:60Z), and pre-0.14 legacy dates take the zero-allocation
// svn.ParseDate fast path; non-canonical RFC 3339 variants fall back to
// time.Parse.
func parseDAVTimestamp(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if parsed, err := svn.ParseDate(trimmed); err == nil {
		return parsed, true
	}
	parsed, err := time.Parse(time.RFC3339Nano, trimmed)
	return parsed, err == nil
}

func decodeLogItem(item logItemXML) (*svn.LogEntry, error) {
	// svn.InvalidRevnum closes the children of a merged revision.
	if item.Revision == nil || !item.Revision.IsValid() && *item.Revision != svn.InvalidRevnum {
		return nil, malformed("log item omitted a valid revision")
	}
	entry := &svn.LogEntry{Revision: *item.Revision, Author: item.Author, Message: item.Comment, RevProps: make(svn.Props), HasChildren: item.HasChildren != nil, SubtractiveMerge: item.SubtractiveMerge != nil}
	date := item.Date
	if date == "" {
		date = item.CreationDate
	}
	if trimmed := strings.TrimSpace(date); trimmed != "" {
		parsed, ok := parseDAVTimestamp(trimmed)
		if !ok {
			return nil, malformed("invalid log date")
		}
		entry.Date = parsed
	}
	if item.Author != "" {
		entry.RevProps[props.Author] = []byte(item.Author)
	}
	if date != "" {
		entry.RevProps[props.Date] = []byte(date)
	}
	if item.Comment != "" {
		entry.RevProps[props.Log] = []byte(item.Comment)
	}
	if err := decodeLogRevProps(entry.RevProps, item.RevProps); err != nil {
		return nil, err
	}
	paths, err := decodeLogPaths(item.Paths)
	if err != nil {
		return nil, err
	}
	entry.ChangedPaths = paths
	return entry, nil
}

func decodeLogRevProps(revprops svn.Props, values []logRevPropXML) error {
	for _, value := range values {
		switch value.Encoding {
		case "":
			revprops[value.Name] = []byte(value.Value)
		case encodingBase64:
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value.Value))
			if err != nil {
				return malformed("invalid log revision property %s", value.Name)
			}
			revprops[value.Name] = decoded
		default:
			return malformed("unsupported log revision property encoding %q", value.Encoding)
		}
	}
	return nil
}

func decodeLogPaths(values []logPathXML) ([]svn.ChangedPath, error) {
	paths := make([]svn.ChangedPath, 0, len(values))
	for _, value := range values {
		var action svn.LogChangeAction
		switch value.XMLName.Local {
		case "added-path":
			action = svn.LogAdded
		case "deleted-path":
			action = svn.LogDeleted
		case "modified-path":
			action = svn.LogModified
		case "replaced-path":
			action = svn.LogReplaced
		default:
			continue
		}
		kind := svn.NodeUnknown
		if value.NodeKind != "" {
			parsed, err := svn.ParseNodeKind(value.NodeKind)
			if err != nil {
				return nil, svn.Wrap(svn.ErrRADAVMalformedData, "", err)
			}
			kind = parsed
		}
		changed := svn.ChangedPath{Path: strings.TrimSpace(value.Path), Action: action, NodeKind: kind, TextModified: parseTristate(value.TextModified), PropsModified: parseTristate(value.PropModified), CopyfromPath: value.CopyfromPath, CopyfromRev: svn.InvalidRevnum}
		if value.CopyfromRev != "" {
			revision, err := strconv.ParseInt(value.CopyfromRev, 10, 64)
			if err != nil || revision < 0 {
				return nil, malformed("invalid copyfrom revision")
			}
			changed.CopyfromRev = svn.Revnum(revision)
		}
		paths = append(paths, changed)
	}
	return paths, nil
}

func parseTristate(value string) svn.Tristate {
	switch value {
	case "true":
		return svn.TristateTrue
	case "false":
		return svn.TristateFalse
	default:
		return svn.TristateUnknown
	}
}
