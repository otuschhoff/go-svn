package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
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
		literal := host[1:closeIdx]
		if strings.IndexByte(literal, '%') >= 0 {
			return false
		}
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() {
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
