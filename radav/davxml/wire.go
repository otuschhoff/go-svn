// Package davxml defines the Subversion DAV wire conventions shared by client and server.
package davxml

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// XML namespaces used by DAV live properties, reports and dead properties.
const (
	DAV     = "DAV:"
	SVN     = "svn:"
	DAVSVN  = "http://subversion.tigris.org/xmlns/dav/"
	SVNProp = "http://subversion.tigris.org/xmlns/svn/"
	Custom  = "http://subversion.tigris.org/xmlns/custom/"
)

// Absent marks a missing property in an atomic PROPPATCH (svn_dav_protocol.h:55-56).
const Absent = "absent"

// Svndiff is the media type for Subversion text deltas.
const Svndiff = "application/vnd.svn-svndiff"

// HTTP header names (svn_dav.h).
const (
	DAVHeader           = "DAV"
	Label               = "Label"
	Depth               = "Depth"
	CreationDate        = "X-SVN-Creation-Date"
	LockOwner           = "X-SVN-Lock-Owner"
	LockToken           = "Lock-Token"
	Options             = "X-SVN-Options"
	VersionName         = "X-SVN-Version-Name"
	DeltaBase           = "X-SVN-VR-Base"
	YoungestRev         = "SVN-Youngest-Rev"
	RepositoryUUID      = "SVN-Repository-UUID"
	RepositoryMergeInfo = "SVN-Repository-MergeInfo"
	RepositoryRoot      = "SVN-Repository-Root"
	MeResource          = "SVN-Me-Resource"
	RevRootStub         = "SVN-Rev-Root-Stub"
	RevStub             = "SVN-Rev-Stub"
	TxnRootStub         = "SVN-Txn-Root-Stub"
	TxnStub             = "SVN-Txn-Stub"
	VTxnRootStub        = "SVN-VTxn-Root-Stub"
	VTxnStub            = "SVN-VTxn-Stub"
	AllowBulkUpdates    = "SVN-Allow-Bulk-Updates"
	SupportedPosts      = "SVN-Supported-Posts"
)

// Error is a DAV error response. Clients accept human-readable in any
// namespace, including svn: on older servers.
type Error struct {
	XMLName xml.Name
	Marker  struct{} `xml:"svn: error"`
	Human   struct {
		Namespace string `xml:"xmlns,attr"`
		Code      string `xml:"errcode,attr"`
		Text      string `xml:",chardata"`
	} `xml:"human-readable"`
}

const (
	propertyColonEscape        = "__svn_colon__"
	minMultiplyQualifiedColons = 2
	xmlPISuffix                = "?>"
	xmlCommentPrefix           = "!--"
	xmlCommentSuffix           = "-->"
	xmlCDATAPrefix             = "![CDATA["
	xmlCDATASuffix             = "]]>"

	// MaxPropertyDecoderOutputBytes bounds the total expanded XML stream emitted
	// by PropertyDecoder when rewriting multiply-qualified custom property tags
	// (each extra ':' expands to 13 bytes), preventing memory or CPU amplification
	// from hostile ":a:a:..." metadata payloads while matching radav's 64 MiB cap.
	MaxPropertyDecoderOutputBytes = 64 << 20
)

// ErrPropertyXMLTooLarge reports that rewriting multiply-qualified XML property
// tags exceeded MaxPropertyDecoderOutputBytes.
var ErrPropertyXMLTooLarge = errors.New("davxml: escaped property XML exceeds maximum size")

func isXMLNameStartChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
}

func isXMLTagChar(b byte) bool {
	return isXMLNameStartChar(b) || b >= '0' && b <= '9' || b == '.' || b == '-'
}

// skipSpecialMarkup advances past XML comments, CDATA sections, processing
// instructions, and declarations starting right after '<', returning the
// number of bytes to skip (0 when tag starts a normal start/end element).
func skipSpecialMarkup(afterLT []byte) int {
	if len(afterLT) == 0 {
		return 0
	}
	if afterLT[0] == '?' {
		if end := bytes.Index(afterLT[1:], []byte(xmlPISuffix)); end >= 0 {
			return 1 + end + len(xmlPISuffix)
		}
		return len(afterLT)
	}
	if afterLT[0] != '!' {
		return 0
	}
	if bytes.HasPrefix(afterLT, []byte(xmlCommentPrefix)) {
		if end := bytes.Index(afterLT[len(xmlCommentPrefix):], []byte(xmlCommentSuffix)); end >= 0 {
			return len(xmlCommentPrefix) + end + len(xmlCommentSuffix)
		}
		return len(afterLT)
	}
	if bytes.HasPrefix(afterLT, []byte(xmlCDATAPrefix)) {
		if end := bytes.Index(afterLT[len(xmlCDATAPrefix):], []byte(xmlCDATASuffix)); end >= 0 {
			return len(xmlCDATAPrefix) + end + len(xmlCDATASuffix)
		}
		return len(afterLT)
	}
	if end := bytes.IndexByte(afterLT, '>'); end >= 0 {
		return end + 1
	}
	return len(afterLT)
}

// scanTagColons inspects an XML start or end tag name immediately following '<'
// and returns (colonsInValidSegments, consumedBytes). Each colon-delimited
// segment must begin with an XML NameStartChar ([A-Za-z_]).
func scanTagColons(afterLT []byte) (int, int) {
	pos := 0
	if len(afterLT) > 0 && afterLT[0] == '/' {
		pos = 1
	}
	if pos >= len(afterLT) || !isXMLNameStartChar(afterLT[pos]) {
		return 0, pos
	}
	pos++
	for pos < len(afterLT) && isXMLTagChar(afterLT[pos]) {
		pos++
	}
	colons := 0
	for pos+1 < len(afterLT) && afterLT[pos] == ':' && isXMLNameStartChar(afterLT[pos+1]) {
		colons++
		pos += 2
		for pos < len(afterLT) && isXMLTagChar(afterLT[pos]) {
			pos++
		}
	}
	return colons, pos
}

// hasMultiplyQualifiedTag reports whether body contains an XML element tag
// name with two or more colons (e.g. <C:matrix:root>), skipping comments and
// CDATA sections and avoiding allocations on standard DAV XML payloads.
func hasMultiplyQualifiedTag(body []byte) bool {
	for len(body) > 0 {
		lt := bytes.IndexByte(body, '<')
		if lt < 0 {
			return false
		}
		body = body[lt+1:]
		if skip := skipSpecialMarkup(body); skip > 0 {
			body = body[skip:]
			continue
		}
		colons, n := scanTagColons(body)
		if colons >= minMultiplyQualifiedColons {
			return true
		}
		body = body[n:]
	}
	return false
}

// colonEscapeReader streams XML while rewriting extra colons after the
// namespace prefix in multiply-qualified element tag names (e.g. <C:a:b:c> ->
// <C:a__svn_colon__b__svn_colon__c>) with O(1) memory and a hard output byte
// ceiling (maxOut), leaving comments, CDATA, PIs, and element text intact.
type colonEscapeReader struct {
	src         []byte
	passthrough int
	inTagRest   int
	pending     string
	emitted     int64
	maxOut      int64
}

func (r *colonEscapeReader) emitBytes(dst, chunk []byte) (int, error) {
	if len(chunk) == 0 {
		return 0, nil
	}
	n := min(len(dst), len(chunk))
	remaining := r.maxOut - r.emitted
	if int64(n) > remaining {
		if remaining > 0 {
			copied := copy(dst, chunk[:remaining])
			r.emitted += int64(copied)
			return copied, ErrPropertyXMLTooLarge
		}
		return 0, ErrPropertyXMLTooLarge
	}
	copied := copy(dst, chunk[:n])
	r.emitted += int64(copied)
	return copied, nil
}

func (r *colonEscapeReader) stepTagLocal(dst []byte) (int, error) {
	// Bound the search slice to len(dst) so small Read buffers never rescan a
	// long colon-free local segment quadratically across calls.
	window := r.src[:min(r.inTagRest, len(dst))]
	colon := bytes.IndexByte(window, ':')
	if colon == 0 {
		r.src = r.src[1:]
		r.inTagRest--
		r.pending = propertyColonEscape
		return 0, nil
	}
	span := window
	if colon > 0 {
		span = window[:colon]
	}
	copied, err := r.emitBytes(dst, span)
	r.src = r.src[copied:]
	r.inTagRest -= copied
	return copied, err
}

func (r *colonEscapeReader) advanceState() {
	lt := bytes.IndexByte(r.src, '<')
	if lt < 0 {
		r.passthrough = len(r.src)
		return
	}
	if lt > 0 {
		r.passthrough = lt
		return
	}
	afterLT := r.src[1:]
	if skip := skipSpecialMarkup(afterLT); skip > 0 {
		r.passthrough = 1 + skip
		return
	}
	colons, n := scanTagColons(afterLT)
	if colons < minMultiplyQualifiedColons {
		r.passthrough = 1 + n
		return
	}
	firstColon := bytes.IndexByte(afterLT[:n], ':')
	r.passthrough = 1 + firstColon + 1
	r.inTagRest = n - (firstColon + 1)
}

func (r *colonEscapeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for written < len(p) {
		switch {
		case r.pending != "":
			copied, err := r.emitBytes(p[written:], []byte(r.pending))
			r.pending = r.pending[copied:]
			written += copied
			if err != nil {
				return written, err
			}
		case r.passthrough > 0:
			copied, err := r.emitBytes(p[written:], r.src[:r.passthrough])
			r.src = r.src[copied:]
			r.passthrough -= copied
			written += copied
			if err != nil {
				return written, err
			}
		case r.inTagRest > 0:
			copied, err := r.stepTagLocal(p[written:])
			written += copied
			if err != nil {
				return written, err
			}
		case len(r.src) == 0:
			if written > 0 {
				return written, nil
			}
			return 0, io.EOF
		default:
			r.advanceState()
		}
	}
	return written, nil
}

// PropertyDecoder accepts Apache custom tags like <C:matrix:root> or
// <C:a:b:c>, which encoding/xml otherwise rejects as multiply qualified.
// Standard DAV XML payloads decode directly from body with zero extra
// allocations; multiply-qualified payloads stream through a bounded O(1)
// reader capped at MaxPropertyDecoderOutputBytes.
func PropertyDecoder(body []byte) *xml.Decoder {
	if !hasMultiplyQualifiedTag(body) {
		return xml.NewDecoder(bytes.NewReader(body))
	}
	return xml.NewDecoder(&colonEscapeReader{
		src:    body,
		maxOut: MaxPropertyDecoderOutputBytes,
	})
}

// WireName maps a repository property to its DAV namespace and local name.
func WireName(name string) xml.Name {
	if local, ok := strings.CutPrefix(name, SVN); ok {
		return xml.Name{Space: SVNProp, Local: local}
	}
	return xml.Name{Space: Custom, Local: name}
}

// PropertyName reverses WireName after PropertyDecoder, ignoring live properties.
// Both custom ("C:") and Subversion ("S:") namespaces restore any escaped
// colons so multiply-qualified names such as "svn:a:b:c" round-trip losslessly.
func PropertyName(name xml.Name) string {
	switch name.Space {
	case SVNProp:
		return SVN + strings.ReplaceAll(name.Local, propertyColonEscape, ":")
	case Custom:
		return strings.ReplaceAll(name.Local, propertyColonEscape, ":")
	}
	return ""
}

// EncodeValue returns XML-safe property text and its optional encoding attribute.
func EncodeValue(value []byte) (string, string) {
	if value == nil {
		return "", ""
	}
	if !xmlSafe(value) {
		return base64.StdEncoding.EncodeToString(value), "base64"
	}
	if !bytes.ContainsAny(value, "&<>'\"\t\n\r") {
		return string(value), ""
	}
	var output strings.Builder
	_ = xml.EscapeText(&output, value)
	return output.String(), ""
}

func xmlSafe(value []byte) bool {
	for i := 0; i < len(value); {
		b := value[i]
		if b < utf8.RuneSelf {
			if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(value[i:])
		if r == utf8.RuneError && size == 1 || r == 0xfffe || r == 0xffff {
			return false
		}
		i += size
	}
	return true
}
