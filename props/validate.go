package props

import (
	"bytes"
	"fmt"
	"mime"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

// Subversion node and revision property names recognized by Canonicalize.
const (
	Executable    = "svn:executable"
	NeedsLock     = "svn:needs-lock"
	Special       = "svn:special"
	MIMEType      = "svn:mime-type"
	EOLStyle      = "svn:eol-style"
	Keywords      = "svn:keywords"
	Ignore        = "svn:ignore"
	GlobalIgnores = "svn:global-ignores"
	Externals     = "svn:externals"
	Mergeinfo     = "svn:mergeinfo"
	AutoProps     = "svn:auto-props"
	Author        = "svn:author"
	Date          = "svn:date"
	Log           = "svn:log"

	eolStyleNative = "native"
	eolStyleLF     = "LF"
	eolStyleCRLF   = "CRLF"
	eolStyleCR     = "CR"
	eolStyleNone   = "none"

	mimeTextPrefix   = "text/"
	mimeTextPlain    = "text/plain"
	mimeOctetStream  = "application/octet-stream"
	mimeImageXBitmap = "image/x-xbitmap"
	mimeImageXPixmap = "image/x-xpixmap"
	// mimeSniffBytes matches Apache libsvn_subr/io.c:svn_io_detect_mimetype2.
	mimeSniffBytes = 1024
)

func fileProperty(name string) bool {
	switch name {
	case Executable, NeedsLock, Special, MIMEType, EOLStyle, Keywords:
		return true
	}
	return false
}

func directoryProperty(name string) bool {
	switch name {
	case Ignore, GlobalIgnores, Externals, AutoProps:
		return true
	}
	return false
}

// KnownNodeProperty reports whether name is a built-in svn: node property.
func KnownNodeProperty(name string) bool {
	return fileProperty(name) || directoryProperty(name) || name == Mergeinfo
}

// Canonicalize validates a property and returns its canonical Subversion value.
func Canonicalize(name string, value []byte, kind svn.NodeKind) ([]byte, error) {
	if !ValidPropertyName(name) {
		return nil, svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("invalid property name %q", name))
	}
	if !svn.IsSVNProp(name) {
		return bytes.Clone(value), nil
	}
	switch {
	case name == Author || name == Date || name == Log:
		if kind != svn.NodeNone {
			return nil, wrongKind(name, kind)
		}
	case fileProperty(name):
		if kind != svn.NodeFile && kind != svn.NodeSymlink {
			return nil, wrongKind(name, kind)
		}
	case directoryProperty(name):
		if kind != svn.NodeDir {
			return nil, wrongKind(name, kind)
		}
	case name != Mergeinfo:
		return nil, svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("reserved property %q", name))
	}
	switch name {
	case Author:
		return normalizeText(value, false)
	case Date:
		parsed, err := svn.ParseDate(string(value))
		if err != nil {
			return nil, err
		}
		return []byte(svn.FormatDate(parsed)), nil
	case Log:
		return normalizeText(value, true)
	case Executable, NeedsLock, Special:
		return []byte("*"), nil
	case MIMEType:
		return canonicalMIME(value)
	case EOLStyle:
		return canonicalEOLStyle(value)
	case Keywords:
		if !utf8.Valid(value) || bytes.IndexByte(value, 0) >= 0 {
			return nil, svn.NewError(svn.ErrBadPropertyValue, "property value is not valid UTF-8 text")
		}
		fields := strings.Fields(string(value))
		return []byte(strings.Join(fields, " ")), nil
	default:
		return canonicalText(name, value)
	}
}

func canonicalEOLStyle(value []byte) ([]byte, error) {
	style := strings.TrimSpace(string(value))
	switch strings.ToLower(style) {
	case eolStyleNative:
		return []byte(eolStyleNative), nil
	case "lf":
		return []byte(eolStyleLF), nil
	case "crlf":
		return []byte(eolStyleCRLF), nil
	case "cr":
		return []byte(eolStyleCR), nil
	default:
		return nil, svn.NewError(svn.ErrIOUnknownEol, fmt.Sprintf("unknown EOL style %q", style))
	}
}

func canonicalText(name string, value []byte) ([]byte, error) {
	text, err := normalizeText(value, false)
	if err != nil {
		return nil, err
	}
	switch name {
	case Mergeinfo:
		parsed, parseErr := mergeinfo.Parse(string(text))
		if parseErr != nil {
			return nil, parseErr
		}
		return []byte(mergeinfo.String(parsed)), nil
	case Externals:
		err = validateExternals(string(text))
	case AutoProps:
		err = validateAutoProps(string(text))
	case Ignore, GlobalIgnores:
		err = validateIgnore(string(text))
	}
	if err != nil {
		return nil, err
	}
	return text, nil
}

// ValidPropertyName reports whether name follows Subversion's property name syntax.
func ValidPropertyName(name string) bool {
	if name == "" || !isNameStart(name[0]) {
		return false
	}
	for index := 1; index < len(name); index++ {
		value := name[index]
		if !isNameStart(value) && (value < '0' || value > '9') && value != '-' && value != '.' {
			return false
		}
	}
	return true
}

func isNameStart(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z' || value == ':' || value == '_'
}

// Validate checks a property name, node kind and value without retaining the canonical value.
func Validate(name string, value []byte, kind svn.NodeKind) error {
	_, err := Canonicalize(name, value, kind)
	return err
}

// IsBinaryMIMEType reports whether Subversion treats a valid MIME type as binary.
func IsBinaryMIMEType(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	// Fast-path parameterless ASCII media types (e.g. "text/plain",
	// "application/octet-stream") without allocating mime.ParseMediaType's map.
	if strings.IndexByte(value, ';') < 0 && isSimpleMediaType(value) {
		return isBinaryMediaTypeASCII(value)
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	return isBinaryMediaTypeASCII(mediaType)
}

func isSimpleMediaType(value string) bool {
	slash := strings.IndexByte(value, '/')
	if slash <= 0 || slash == len(value)-1 || strings.IndexByte(value[slash+1:], '/') >= 0 {
		return false
	}
	return isMIMEToken(value[:slash]) && isMIMEToken(value[slash+1:])
}

func isMIMEToken(s string) bool {
	for i := range len(s) {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || strings.IndexByte(`()<>@,;:\"/[]?=`, c) >= 0 {
			return false
		}
	}
	return true
}

func isBinaryMediaTypeASCII(mediaType string) bool {
	if len(mediaType) >= len(mimeTextPrefix) && strings.EqualFold(mediaType[:len(mimeTextPrefix)], mimeTextPrefix) {
		return false
	}
	return !strings.EqualFold(mediaType, mimeImageXBitmap) && !strings.EqualFold(mediaType, mimeImageXPixmap)
}

// DetectMIMEType uses the filename extension, falling back to sniffing the
// first 1024 bytes for binary control bytes (libsvn_subr/io.c:svn_io_detect_mimetype2).
func DetectMIMEType(name string, data []byte) string {
	if extension := filepath.Ext(name); extension != "" {
		if detected := mime.TypeByExtension(extension); detected != "" {
			mediaType, _, _ := strings.Cut(detected, ";")
			return strings.TrimSpace(mediaType)
		}
	}
	sample := data[:min(len(data), mimeSniffBytes)]
	if bytes.IndexByte(sample, 0) >= 0 || hasBinaryControls(sample) {
		return mimeOctetStream
	}
	return mimeTextPlain
}

func canonicalMIME(value []byte) ([]byte, error) {
	text := strings.TrimSpace(string(value))
	if !utf8.ValidString(text) || strings.ContainsAny(text, "\x00\r\n") {
		return nil, svn.NewError(svn.ErrBadMimeType, fmt.Sprintf("%q", text))
	}
	mediaType, params, err := mime.ParseMediaType(text)
	if err != nil || !strings.Contains(mediaType, "/") {
		return nil, svn.NewError(svn.ErrBadMimeType, fmt.Sprintf("%q", text))
	}
	return []byte(mime.FormatMediaType(strings.ToLower(mediaType), params)), nil
}

func validateIgnore(value string) error {
	for line := range strings.SplitSeq(value, "\n") {
		if strings.IndexByte(line, 0) >= 0 {
			return svn.NewError(svn.ErrBadPropertyValue, "invalid ignore pattern")
		}
	}
	return nil
}

func validateAutoProps(value string) error {
	for line := range strings.SplitSeq(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pattern, assignments, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(pattern) == "" || strings.TrimSpace(assignments) == "" {
			return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid auto-props line %q", line))
		}
		for assignment := range strings.SplitSeq(assignments, ";") {
			if err := validateAutoPropAssignment(strings.TrimSpace(assignment)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateAutoPropAssignment(assignment string) error {
	if assignment == "" {
		return nil
	}
	name, rawValue, hasValue := strings.Cut(assignment, "=")
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid auto-props assignment %q", assignment))
	}
	if hasValue && name == MIMEType {
		_, err := canonicalMIME([]byte(strings.TrimSpace(rawValue)))
		return err
	}
	return nil
}

func validateExternals(value string) error {
	for line := range strings.SplitSeq(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if err := validateExternal(line); err != nil {
			return err
		}
	}
	return nil
}

func validateExternal(line string) error {
	fields, err := splitPropExternalFields(line)
	if err != nil || len(fields) < 2 {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external %q", line))
	}
	revIndex := -1
	for index := range min(len(fields), 2) {
		revStr, ok := strings.CutPrefix(fields[index], "-r")
		if !ok {
			continue
		}
		next := index + 1
		if revStr == "" {
			if next == len(fields) {
				return svn.NewError(svn.ErrBadPropertyValue, "missing external revision")
			}
			revStr = fields[next]
			next++
		}
		if _, revErr := svn.ParseRevision(revStr); revErr != nil {
			return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external revision %q", revStr))
		}
		revIndex = index
		fields = append(fields[:index], fields[next:]...)
		break
	}
	if len(fields) != 2 {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external %q", line))
	}
	if strings.Contains(fields[0], "://") && strings.Contains(fields[1], "://") {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external %q", line))
	}
	legacy := revIndex == 1 || !isExternalRemoteField(fields[0]) && isExternalRemoteField(fields[1])
	remote, local := fields[0], fields[1]
	if legacy {
		local, remote = fields[0], fields[1]
	}
	if err := validateExternalLocalPath(local); err != nil {
		return err
	}
	return validateExternalURL(remote)
}

func isExternalRemoteField(field string) bool {
	if strings.Contains(field, "://") || strings.HasPrefix(field, "^/") || strings.HasPrefix(field, "../") || strings.HasPrefix(field, "//") || strings.HasPrefix(field, "/") {
		return true
	}
	parsed, err := url.Parse(field)
	return err == nil && parsed.Scheme != ""
}

func validateExternalLocalPath(local string) error {
	if local == "" || strings.IndexByte(local, 0) >= 0 || strings.Contains(local, "://") || strings.HasPrefix(local, "/") || strings.HasPrefix(local, `\`) || strings.ContainsRune(local, '\\') {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external target %q", local))
	}
	cleaned := path.Clean(local)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external target %q", local))
	}
	for part := range strings.SplitSeq(cleaned, "/") {
		if part == "" || part == "." || part == ".." || part == ".svn" {
			return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external target %q", local))
		}
	}
	return nil
}

func splitPropExternalFields(line string) ([]string, error) {
	var fields []string
	var field strings.Builder
	var quote rune
	escaped := false
	inField := false
	flush := func() {
		if inField {
			fields = append(fields, field.String())
			field.Reset()
			inField = false
		}
	}
	for _, ch := range line {
		switch {
		case escaped:
			field.WriteRune(ch)
			inField = true
			escaped = false
		case ch == '\\':
			inField = true
			escaped = true
		case quote != 0 && ch == quote:
			quote = 0
		case quote != 0:
			field.WriteRune(ch)
		case field.Len() == 0 && (ch == '\'' || ch == '"'):
			quote = ch
			inField = true
		case unicode.IsSpace(ch):
			flush()
		default:
			field.WriteRune(ch)
			inField = true
		}
	}
	if escaped || quote != 0 {
		return nil, svn.NewError(svn.ErrBadPropertyValue, "unterminated quote or escape in external")
	}
	flush()
	return fields, nil
}

func validateExternalURL(value string) error {
	base := value
	if at := strings.LastIndexByte(value, '@'); at > strings.LastIndexByte(value, '/') {
		base = value[:at]
		peg := value[at+1:]
		if peg != "" {
			if _, err := svn.ParseRevision(peg); err != nil {
				return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid peg revision %q", peg))
			}
		}
	}
	if base == "" {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external URL %q", value))
	}
	if parsed, err := url.Parse(base); err != nil || parsed.Scheme != "" && parsed.Scheme != "file" && parsed.Host == "" {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid external URL %q", value))
	}
	return nil
}

func normalizeText(value []byte, ensureTrailingLF bool) ([]byte, error) {
	if !utf8.Valid(value) || bytes.IndexByte(value, 0) >= 0 {
		return nil, svn.NewError(svn.ErrBadPropertyValue, "property value is not valid UTF-8 text")
	}
	if bytes.IndexByte(value, '\r') < 0 {
		if ensureTrailingLF && len(value) > 0 && value[len(value)-1] != '\n' {
			out := make([]byte, len(value)+1)
			copy(out, value)
			out[len(value)] = '\n'
			return out, nil
		}
		return bytes.Clone(value), nil
	}
	out := make([]byte, 0, len(value)+1)
	for i := 0; i < len(value); i++ {
		if value[i] == '\r' {
			out = append(out, '\n')
			if i+1 < len(value) && value[i+1] == '\n' {
				i++
			}
			continue
		}
		out = append(out, value[i])
	}
	if ensureTrailingLF && len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return out, nil
}

func hasBinaryControls(data []byte) bool {
	for _, value := range data {
		if value < 0x20 && value != '\t' && value != '\n' && value != '\r' && value != '\f' && value != '\b' {
			return true
		}
	}
	return false
}

func wrongKind(name string, kind svn.NodeKind) error {
	return svn.NewError(svn.ErrBadPropKind, fmt.Sprintf("property %q cannot be set on %s", name, kind))
}
