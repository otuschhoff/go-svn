package main

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	locationKindRepo   = "repo"
	locationKindParent = "parent"
	repoAuthzPrefix    = "^/"
	plainAllowHeader   = "GET,POST,OPTIONS,HEAD,TRACE"
	maxHostHeaderBytes = 1024
)

func hasUnicodeControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// validateMountPrefix canonicalizes and validates an HTTP mount prefix.
// Empty "" and "/" both normalize to "" (the server root). It rejects "//",
// traversal segments, Unicode whitespace/control runes (matching server/dav),
// '?', '#', '\', and Go 1.22+ http.ServeMux routing metacharacters ('{', '}',
// '$') so ServeMux.Handle can never panic or capture wildcards.
func validateMountPrefix(raw string) (string, error) {
	if raw == "" || raw == "/" {
		return "", nil
	}
	if !utf8.ValidString(raw) || hasUnicodeControl(raw) || strings.IndexFunc(raw, unicode.IsSpace) >= 0 ||
		!strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", fmt.Errorf("invalid mount %q", raw)
	}
	for i := range len(raw) {
		b := raw[i]
		if b <= ' ' || b == 0x7f || b == '?' || b == '#' || b == '\\' || b == '{' || b == '}' || b == '$' {
			return "", fmt.Errorf("invalid mount %q", raw)
		}
	}
	clean := strings.TrimSuffix(raw, "/")
	if clean == "" || strings.Contains(clean, "//") || path.Clean(clean) != clean {
		return "", fmt.Errorf("invalid mount %q", raw)
	}
	return clean, nil
}

// validateAuthzPath validates an optional --authz-file or location AuthzFile
// value, ensuring in-repository "^/path" specs are valid UTF-8, free of
// Unicode control characters (including C1 controls per server/config.go), and
// slash-segment clean while still allowing literal FSFS backslashes.
func validateAuthzPath(spec string) error {
	if spec == "" {
		return nil
	}
	for i := range len(spec) {
		if spec[i] < ' ' || spec[i] == 0x7f {
			return errors.New("invalid control character in authz path")
		}
	}
	if name, ok := strings.CutPrefix(spec, repoAuthzPrefix); ok {
		if name == "" || !utf8.ValidString(name) || hasUnicodeControl(name) || strings.Contains(name, "//") || path.Clean("/"+name) != "/"+name {
			return errors.New("invalid repository authz path")
		}
	}
	return nil
}

func isAllowedRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func isCleanRedirectPrefix(p string) bool {
	if p == "" || !utf8.ValidString(p) || hasUnicodeControl(p) || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return false
	}
	for i := range len(p) {
		b := p[i]
		if b < ' ' || b == 0x7f || b == '?' || b == '#' || b == '\\' {
			return false
		}
	}
	if p == "/" {
		return true
	}
	trimmed := strings.TrimSuffix(p, "/")
	return trimmed != "" && !strings.Contains(trimmed, "//") && path.Clean(trimmed) == trimmed
}

func validateRedirectRule(rule redirect) error {
	if !isAllowedRedirectStatus(rule.Status) || !isCleanRedirectPrefix(rule.From) || !isCleanRedirectPrefix(rule.To) {
		return errors.New("invalid redirect")
	}
	return nil
}

func hasEncodedSlash(escapedPath string) bool {
	for i := 0; i+2 < len(escapedPath); i++ {
		if escapedPath[i] == '%' && escapedPath[i+1] == '2' && (escapedPath[i+2] == 'f' || escapedPath[i+2] == 'F') {
			return true
		}
	}
	return false
}

func isSafeRedirectTargetPath(targetPath string) bool {
	if !strings.HasPrefix(targetPath, "/") || strings.HasPrefix(targetPath, "//") || strings.HasPrefix(targetPath, "/\\") || !utf8.ValidString(targetPath) {
		return false
	}
	if len(targetPath) > 1 && (targetPath[1] == '/' || targetPath[1] == '\\') {
		return false
	}
	return !hasUnicodeControl(targetPath)
}

func isValidOptionalPort(port string) bool {
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

func isValidHTTPAuthorityHost(host string) bool {
	if host == "" || len(host) > maxHostHeaderBytes {
		return false
	}
	if strings.HasPrefix(host, "[") {
		closeIdx := strings.IndexByte(host, ']')
		if closeIdx <= 1 {
			return false
		}
		if !isValidIPv6HostLiteral(host[1:closeIdx]) {
			return false
		}
		rest := host[closeIdx+1:]
		return rest == "" || (rest[0] == ':' && isValidOptionalPort(rest[1:]))
	}
	regName, port, hasColon := strings.Cut(host, ":")
	if regName == "" || (hasColon && !isValidOptionalPort(port)) {
		return false
	}
	for i := range len(regName) {
		b := regName[i]
		if b <= ' ' || b >= 0x7f || strings.IndexByte("/\\@?#[]\"<>^`{|}%", b) >= 0 {
			return false
		}
	}
	return true
}

const (
	minIPv6LiteralBytes = 2  // "::"
	maxIPv6LiteralBytes = 45 // "ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255"
	ipv6GroupTotal      = 8
	maxIPv6GroupHexLen  = 4
	ipv4OctetTotal      = 4
	maxIPv4OctetVal     = 255
	decimalBase         = 10
)

// isValidIPv6HostLiteral validates an RFC 3986 §3.2.2 / RFC 4291 §2.2 IPv6
// address literal (without zone identifiers) with zero heap allocations on both
// valid and malformed inputs.
func isValidIPv6HostLiteral(s string) bool {
	if len(s) < minIPv6LiteralBytes || len(s) > maxIPv6LiteralBytes {
		return false
	}
	head, tail, compressed := strings.Cut(s, "::")
	if !compressed {
		groups, ok := parseIPv6GroupSeq(s, true)
		return ok && groups == ipv6GroupTotal
	}
	if strings.Contains(tail, "::") {
		return false
	}
	headGroups, ok := parseIPv6GroupSeq(head, false)
	if !ok {
		return false
	}
	tailGroups, ok := parseIPv6GroupSeq(tail, tail != "")
	return ok && headGroups+tailGroups < ipv6GroupTotal
}

func parseIPv6GroupSeq(part string, allowTrailingIPv4 bool) (int, bool) {
	if part == "" {
		return 0, true
	}
	groups := 0
	for len(part) > 0 {
		tok, rest, hasMore := strings.Cut(part, ":")
		if tok == "" || (hasMore && rest == "") {
			return 0, false
		}
		if !hasMore && allowTrailingIPv4 && strings.IndexByte(tok, '.') >= 0 {
			if !isValidIPv4Literal(tok) || groups+2 > ipv6GroupTotal {
				return 0, false
			}
			return groups + 2, true
		}
		if !isValidIPv6HexGroup(tok) || groups+1 > ipv6GroupTotal {
			return 0, false
		}
		groups++
		part = rest
	}
	return groups, true
}

func isValidIPv6HexGroup(tok string) bool {
	if len(tok) == 0 || len(tok) > maxIPv6GroupHexLen {
		return false
	}
	for i := range len(tok) {
		b := tok[i]
		isHex := (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func isValidIPv4Literal(s string) bool {
	for octetIdx := range ipv4OctetTotal {
		tok := s
		if octetIdx < ipv4OctetTotal-1 {
			var hasDot bool
			tok, s, hasDot = strings.Cut(s, ".")
			if !hasDot {
				return false
			}
		} else if strings.IndexByte(tok, '.') >= 0 {
			return false
		}
		if len(tok) == 0 || len(tok) > 3 || (len(tok) > 1 && tok[0] == '0') {
			return false
		}
		val := 0
		for i := range len(tok) {
			if tok[i] < '0' || tok[i] > '9' {
				return false
			}
			val = val*decimalBase + int(tok[i]-'0')
		}
		if val > maxIPv4OctetVal {
			return false
		}
	}
	return true
}
