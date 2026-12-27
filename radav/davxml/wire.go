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
	// Reversible ASCII escape tokens for XML local tag names:
	//   ":"         -> "__svn_esc_c__"
	//   "__svn_esc" -> "__svn_esc_e__"
	//
	// Note that 'c' appears only as the final byte of propertyEscapePrefix
	// ("__svn_esc"), so no proper prefix of propertyEscapePrefix can overlap
	// with the start of a following replacement token (e.g. "foo__svn_es:bar"
	// encodes to "foo__svn_es__svn_esc_c__bar", while "foo__svn_esc:bar"
	// escapes both tokens to "foo__svn_esc_e____svn_esc_c__bar").
	propertyEscapePrefix       = "__svn_esc"
	propertyColonSuffix        = "_c__"
	propertyLiteralEscSuffix   = "_e__"
	propertyColonReplacement   = propertyEscapePrefix + propertyColonSuffix
	propertyPrefixReplacement  = propertyEscapePrefix + propertyLiteralEscSuffix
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

	// MaxPropertyTagRawBytes bounds the raw wire length of any single XML start
	// or end tag name (256 KiB), accommodating large Subversion property names
	// (e.g. 10 KiB multi-colon or 70 KiB raw names accepted by Apache svn 1.15)
	// while fitting dual start/end tags inside server/dav's 1 MiB request cap.
	MaxPropertyTagRawBytes = 256 << 10

	// MaxPropertyDecoderTagBytes bounds the expanded length of any single XML
	// start or end tag name after escaping extra colons and literal markers
	// (2 MiB), bounding encoding/xml's per-tag buffer without penalizing
	// realistic colon-heavy property names.
	MaxPropertyDecoderTagBytes = 2 << 20
)

var (
	// ErrPropertyXMLTooLarge reports that rewriting multiply-qualified XML
	// property tags exceeded MaxPropertyDecoderOutputBytes.
	ErrPropertyXMLTooLarge = errors.New("davxml: escaped property XML exceeds maximum size")

	// ErrPropertyTagTooLarge reports that a single raw or expanded XML element
	// tag name exceeded MaxPropertyDecoderTagBytes.
	ErrPropertyTagTooLarge = errors.New("davxml: property XML tag exceeds maximum length")
)

// isXMLNameStartChar accepts ASCII XML NameStartChar bytes plus all multi-byte
// UTF-8 bytes (>= 0x80) so Unicode namespace prefixes (e.g. <é:...>) and local
// names (e.g. <C:über:...>) are scanned completely while delegating strict
// Unicode XML Name validation to encoding/xml.
func isXMLNameStartChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_' || b >= utf8.RuneSelf
}

func isXMLTagChar(b byte) bool {
	return isXMLNameStartChar(b) || b >= '0' && b <= '9' || b == '.' || b == '-'
}

func skipCommentOrPI(afterLT []byte) int {
	if len(afterLT) == 0 {
		return 0
	}
	if afterLT[0] == '?' {
		if end := bytes.Index(afterLT[1:], []byte(xmlPISuffix)); end >= 0 {
			return 1 + end + len(xmlPISuffix)
		}
		return len(afterLT)
	}
	if bytes.HasPrefix(afterLT, []byte(xmlCommentPrefix)) {
		if end := bytes.Index(afterLT[len(xmlCommentPrefix):], []byte(xmlCommentSuffix)); end >= 0 {
			return len(xmlCommentPrefix) + end + len(xmlCommentSuffix)
		}
		return len(afterLT)
	}
	return 0
}

// skipDeclaration advances past an XML markup declaration starting at '!'
// (such as <!DOCTYPE ... [<!-- ' --> <!ENTITY x "> <!--">]>, <!">, <!'>, <!<>).
// Matching encoding/xml's Directive scanner, the first byte after '!'
// (afterLT[1]) is consumed verbatim before tracking quotes, nested '<!-- ... -->'
// comments, or '<'/'>' depth so directives like <!"> or <!<> never skip
// subsequent element tags.
func skipDeclaration(afterLT []byte) int {
	depth := 1
	quote := byte(0)
	for i := 2; i < len(afterLT); i++ {
		b := afterLT[i]
		if quote != 0 {
			if b == quote {
				quote = 0
			}
			continue
		}
		switch b {
		case '"', '\'':
			quote = b
		case '<':
			if bytes.HasPrefix(afterLT[i+1:], []byte(xmlCommentPrefix)) {
				commentBody := afterLT[i+1+len(xmlCommentPrefix):]
				end := bytes.Index(commentBody, []byte(xmlCommentSuffix))
				if end < 0 {
					return len(afterLT)
				}
				i += len(xmlCommentPrefix) + end + len(xmlCommentSuffix)
				continue
			}
			depth++
		case '>':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(afterLT)
}

// skipSpecialMarkup advances past XML comments, CDATA sections, processing
// instructions, and declarations starting right after '<', returning the
// number of bytes to skip (0 when tag starts a normal start/end element).
func skipSpecialMarkup(afterLT []byte) int {
	if len(afterLT) == 0 {
		return 0
	}
	if skip := skipCommentOrPI(afterLT); skip > 0 {
		return skip
	}
	if afterLT[0] != '!' {
		return 0
	}
	if bytes.HasPrefix(afterLT, []byte(xmlCDATAPrefix)) {
		if end := bytes.Index(afterLT[len(xmlCDATAPrefix):], []byte(xmlCDATASuffix)); end >= 0 {
			return len(xmlCDATAPrefix) + end + len(xmlCDATASuffix)
		}
		return len(afterLT)
	}
	return skipDeclaration(afterLT)
}

// scanTagColons inspects an XML start or end tag name immediately following '<'
// and returns (colons, consumedBytes), scanning all contiguous XML NameChar and
// ':' bytes up to MaxPropertyTagRawBytes+1 (excluding any leading '/' on end
// tags) so start and end tags share the exact same tag-name limit.
func scanTagColons(afterLT []byte) (int, int) {
	start := 0
	if len(afterLT) > 0 && afterLT[0] == '/' {
		start = 1
	}
	pos := start
	colons := 0
	for pos < len(afterLT) && pos-start <= MaxPropertyTagRawBytes {
		b := afterLT[pos]
		if b == ':' {
			colons++
			pos++
			continue
		}
		if !isXMLTagChar(b) {
			break
		}
		pos++
	}
	return colons, pos
}

func tagNameLen(tag []byte) (int, int) {
	if len(tag) > 0 && tag[0] == '/' {
		return 1, len(tag) - 1
	}
	return 0, len(tag)
}

func expandedTagExceedsLimit(tag []byte, localStart, limit int) bool {
	start, nameLen := tagNameLen(tag)
	if nameLen > limit {
		return true
	}
	expanded := localStart - start
	rem := tag[localStart:]
	for len(rem) > 0 {
		switch {
		case rem[0] == ':':
			expanded += len(propertyColonReplacement)
			rem = rem[1:]
		case bytes.HasPrefix(rem, []byte(propertyEscapePrefix)):
			expanded += len(propertyPrefixReplacement)
			rem = rem[len(propertyEscapePrefix):]
		default:
			step := len(rem)
			if stop := bytes.IndexAny(rem[1:], ":_"); stop >= 0 {
				step = 1 + stop
			}
			expanded += step
			rem = rem[step:]
		}
		if expanded > limit {
			return true
		}
	}
	return false
}

// tagLocalOffset returns the start offset of the local name within tag (after
// any leading '/' or '<prefix>:') and whether that local name requires
// escaping (extra ':' segments, leading-colon default-namespace names such as
// <:foo__svn_esc_c__bar xmlns="..."/>, trailing-colon default-namespace names
// containing literal markers such as <x__svn_esc_c__: xmlns="..."/>, or any
// other tag containing a literal propertyEscapePrefix).
func tagLocalOffset(tag []byte, colons int) (int, bool) {
	start := 0
	if len(tag) > 0 && tag[0] == '/' {
		start = 1
	}
	name := tag[start:]
	if len(name) == 0 {
		return 0, false
	}
	if name[0] == ':' {
		return start, true
	}
	if !isXMLNameStartChar(name[0]) {
		return 0, false
	}
	if colons == 0 {
		return start, bytes.Contains(name, []byte(propertyEscapePrefix))
	}
	firstColon := bytes.IndexByte(name, ':')
	if firstColon+1 >= len(name) {
		// encoding/xml's Decoder.nsname treats a single trailing-colon tag
		// (local == "", e.g. <foo: xmlns="..."/>) as an unprefixed local name
		// in the default namespace; escape from start when a literal marker is
		// present so <x__svn_esc_c__: xmlns="..."/> never collides with <C:x::>.
		return start, bytes.Contains(name, []byte(propertyEscapePrefix))
	}
	localStart := start + firstColon + 1
	if colons >= minMultiplyQualifiedColons {
		return localStart, true
	}
	return localStart, bytes.Contains(tag[localStart:], []byte(propertyEscapePrefix))
}

// hasTagNeedingEscape reports whether body contains an XML element tag whose
// local part has extra colons (e.g. <C:matrix:root>), a literal
// propertyEscapePrefix marker (prefixed or unprefixed), or an overlong tag
// exceeding MaxPropertyDecoderTagBytes, skipping comments and CDATA sections
// and avoiding allocations on standard DAV XML payloads.
func hasTagNeedingEscape(body []byte) bool {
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
		if _, nameLen := tagNameLen(body[:n]); nameLen > MaxPropertyTagRawBytes {
			return true
		}
		if _, needs := tagLocalOffset(body[:n], colons); needs {
			return true
		}
		body = body[n:]
	}
	return false
}

// colonEscapeReader streams XML while reversibly rewriting extra colons (":" ->
// "__svn_esc_c__") and literal escape prefixes ("__svn_esc" -> "__svn_esc_e__")
// in element local names with O(1) memory, per-tag expanded length enforcement
// (maxTag), and a hard output byte ceiling (maxOut), leaving comments, CDATA,
// PIs, and element text intact.
type colonEscapeReader struct {
	src         []byte
	passthrough int
	inTagRest   int
	pending     string
	emitted     int64
	maxOut      int64
	maxTag      int
	err         error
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
	if r.src[0] == ':' {
		r.src = r.src[1:]
		r.inTagRest--
		r.pending = propertyColonReplacement
		return 0, nil
	}
	if r.inTagRest >= len(propertyEscapePrefix) && bytes.HasPrefix(r.src[:r.inTagRest], []byte(propertyEscapePrefix)) {
		r.src = r.src[len(propertyEscapePrefix):]
		r.inTagRest -= len(propertyEscapePrefix)
		r.pending = propertyPrefixReplacement
		return 0, nil
	}
	// r.src[0] is guaranteed to be a literal byte; bound the lookahead to
	// len(dst) and stop before the next ':' or '_' so small Read buffers stay O(N)
	// and never split a potential "__svn_esc" prefix prematurely.
	window := r.src[:min(r.inTagRest, len(dst))]
	span := window
	if stop := bytes.IndexAny(window[1:], ":_"); stop >= 0 {
		span = window[:1+stop]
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
	tag := afterLT[:n]
	if _, nameLen := tagNameLen(tag); nameLen > MaxPropertyTagRawBytes {
		r.err = ErrPropertyTagTooLarge
		return
	}
	maxTag := r.maxTag
	if maxTag <= 0 {
		maxTag = MaxPropertyDecoderTagBytes
	}
	localStart, needs := tagLocalOffset(tag, colons)
	if !needs {
		r.passthrough = 1 + n
		return
	}
	if expandedTagExceedsLimit(tag, localStart, maxTag) {
		r.err = ErrPropertyTagTooLarge
		return
	}
	r.passthrough = 1 + localStart
	r.inTagRest = n - localStart
}

func (r *colonEscapeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for written < len(p) {
		switch {
		case r.err != nil:
			return written, r.err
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
// allocations; payloads needing local-name escaping stream through a bounded
// O(1) reader capped at MaxPropertyDecoderOutputBytes.
func PropertyDecoder(body []byte) *xml.Decoder {
	if !hasTagNeedingEscape(body) {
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

// UnescapeLocal reverses PropertyDecoder's local-name escaping for any XML
// namespace (Custom, SVNProp, DAV:, vendor/arbitrary URIs, or unqualified
// names) in a single left-to-right pass, returning local unchanged with zero
// allocations when no escape prefix is present.
func UnescapeLocal(local string) string {
	idx := strings.Index(local, propertyEscapePrefix)
	if idx < 0 {
		return local
	}
	var out strings.Builder
	out.Grow(len(local))
	for {
		out.WriteString(local[:idx])
		rest := local[idx+len(propertyEscapePrefix):]
		switch {
		case strings.HasPrefix(rest, propertyColonSuffix):
			out.WriteByte(':')
			local = rest[len(propertyColonSuffix):]
		case strings.HasPrefix(rest, propertyLiteralEscSuffix):
			out.WriteString(propertyEscapePrefix)
			local = rest[len(propertyLiteralEscSuffix):]
		default:
			// Unrecognized suffix (e.g. direct UnescapeLocal/PropertyName call
			// without PropertyDecoder): emit one byte and resume scanning from
			// idx+1 so an overlapping valid escape immediately following is preserved.
			out.WriteByte(local[idx])
			local = local[idx+1:]
		}
		idx = strings.Index(local, propertyEscapePrefix)
		if idx < 0 {
			out.WriteString(local)
			return out.String()
		}
	}
}

func isASCIIPropTagByte(b byte, first bool) bool {
	switch {
	case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b == '_', b == ':':
		return true
	case b >= '0' && b <= '9', b == '.', b == '-':
		return !first
	default:
		return false
	}
}

// maxWireTagPrefixBytes reserves headroom for closing and namespace prefixes
// (such as "/C:", "/S:", or "/g999:") so any local name accepted by
// ValidPropertyTag fits within MaxPropertyDecoderTagBytes on both start and
// end tags after escaping.
const maxWireTagPrefixBytes = 8

func expandedLocalExceedsLimit(local string, limit int) bool {
	if len(local) > limit {
		return true
	}
	expanded := 0
	rem := local
	for len(rem) > 0 {
		switch {
		case rem[0] == ':':
			expanded += len(propertyColonReplacement)
			rem = rem[1:]
		case strings.HasPrefix(rem, propertyEscapePrefix):
			expanded += len(propertyPrefixReplacement)
			rem = rem[len(propertyEscapePrefix):]
		default:
			step := len(rem)
			if stop := strings.IndexAny(rem[1:], ":_"); stop >= 0 {
				step = 1 + stop
			}
			expanded += step
			rem = rem[step:]
		}
		if expanded > limit {
			return true
		}
	}
	return false
}

// ValidPropertyTagSyntax reports whether local satisfies Subversion's DAV XML
// property tag character grammar ([A-Za-z_:] or Unicode XML NameStartChar
// followed by [A-Za-z0-9_.:-] or Unicode XML NameChar runes), independent of
// wire length limits.
func ValidPropertyTagSyntax(local string) bool {
	if local == "" {
		return false
	}
	hasNonASCII := false
	for i := range len(local) {
		b := local[i]
		if b >= utf8.RuneSelf {
			hasNonASCII = true
			continue
		}
		if !isASCIIPropTagByte(b, i == 0) {
			return false
		}
	}
	if !hasNonASCII {
		return true
	}
	if !utf8.ValidString(local) {
		return false
	}
	sample := compactUnicodeNameSample(local)
	token, err := xml.NewDecoder(strings.NewReader("<" + sample + "/>")).RawToken()
	start, ok := token.(xml.StartElement)
	return err == nil && ok && start.Name.Space == "" && start.Name.Local == sample && len(start.Attr) == 0
}

func compactUnicodeNameSample(local string) string {
	const directSampleLimit = 4096
	if len(local) <= directSampleLimit {
		return strings.ReplaceAll(local, ":", "_")
	}
	var b strings.Builder
	seen := make(map[rune]struct{})
	for i, r := range local {
		if r == ':' {
			r = '_'
		}
		if i == 0 {
			b.WriteRune(r)
			continue
		}
		if r < utf8.RuneSelf {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		b.WriteRune(r)
	}
	return b.String()
}

// ValidPropertyTag reports whether local can be emitted after a DAV namespace
// prefix (e.g. "<C:" + local + ">") and round-tripped losslessly through
// PropertyDecoder + encoding/xml within MaxPropertyTagRawBytes and
// MaxPropertyDecoderTagBytes.
func ValidPropertyTag(local string) bool {
	const (
		maxLocalRawBudget      = MaxPropertyTagRawBytes - maxWireTagPrefixBytes
		maxLocalExpandedBudget = MaxPropertyDecoderTagBytes - maxWireTagPrefixBytes
	)
	if local == "" || len(local) > maxLocalRawBudget || expandedLocalExceedsLimit(local, maxLocalExpandedBudget) {
		return false
	}
	return ValidPropertyTagSyntax(local)
}

// PropertyName reverses WireName after PropertyDecoder, ignoring live properties.
// Both custom ("C:") and Subversion ("S:") namespaces decode reversible escape
// markers in a single left-to-right pass so names containing colons and names
// containing literal marker text never collide.
func PropertyName(name xml.Name) string {
	switch name.Space {
	case SVNProp:
		return SVN + UnescapeLocal(name.Local)
	case Custom:
		return UnescapeLocal(name.Local)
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
