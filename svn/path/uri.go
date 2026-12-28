package path

import (
	"fmt"
	stdpath "path"
	"runtime"
	"strings"
)

const (
	schemeSep        = "://"
	schemeFile       = "file"
	fileURLPrefix    = "file://"
	fileURLHostLocal = "localhost"

	defaultHTTPPort  = "80"
	defaultHTTPSPort = "443"
	defaultSVNPort   = "3690"
)

// IsURL checks for a valid scheme followed by ://, not the validity of the entire URL.
func IsURL(value string) bool {
	separator := strings.Index(value, schemeSep)
	if separator <= 0 {
		return false
	}
	for index, char := range value[:separator] {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' {
			continue
		}
		if index > 0 && (char >= '0' && char <= '9' || char == '+' || char == '-' || char == '.') {
			continue
		}
		return false
	}
	return true
}

// URICanonicalize normalizes the scheme, authority, path and escapes of a Subversion URI.
// It returns an empty string if no scheme precedes ://.
func URICanonicalize(value string) string {
	separator := strings.Index(value, schemeSep)
	if separator < 1 {
		return ""
	}
	origScheme := value[:separator]
	scheme := strings.ToLower(origScheme)
	remainder := value[separator+len(schemeSep):]
	pathIndex := strings.IndexByte(remainder, '/')
	origAuthority := remainder
	rawPath := ""
	if pathIndex >= 0 {
		origAuthority = remainder[:pathIndex]
		rawPath = remainder[pathIndex:]
	}
	authority := canonicalAuthority(scheme, origAuthority)
	decodedPath := normalizeURIEscapes(rawPath)
	canonicalPath := canonicalComponents(decodedPath, stdpath.IsAbs(decodedPath))
	if canonicalPath == "/" {
		canonicalPath = ""
	}
	if scheme == origScheme && authority == origAuthority && canonicalPath == rawPath {
		return value
	}
	return scheme + schemeSep + authority + canonicalPath
}

// CanonicalizePegTarget exposes encoded @ signs in URL paths for peg parsing.
// An explicit peg (including a trailing @) takes precedence and is not URL-decoded.
func CanonicalizePegTarget(value string) string {
	if !strings.Contains(value, "%40") || strings.LastIndexByte(value, '@') > strings.LastIndexByte(value, '/') {
		return value
	}
	if suffix, ok := strings.CutPrefix(value, "^/"); ok {
		return "^/" + RelpathCanonicalize(normalizeURIEscapes(suffix))
	}
	if IsURL(value) && strings.Contains(value[len(uriRoot(value)):], "%40") {
		return URICanonicalize(value)
	}
	return value
}

// URIIsCanonical reports whether value is a URL in canonical Subversion form.
func URIIsCanonical(value string) bool { return IsURL(value) && value == URICanonicalize(value) }

// URIIsRoot reports whether the URI has no path and, for file URLs, no host.
func URIIsRoot(value string) bool {
	value = URICanonicalize(value)
	separator := strings.Index(value, schemeSep)
	if separator < 0 || strings.Contains(value[separator+len(schemeSep):], "/") {
		return false
	}
	return value[:separator] != schemeFile || value[separator+len(schemeSep):] == ""
}

// URIJoin appends unescaped path components, starting over at each complete URL.
func URIJoin(base string, components ...string) string {
	result := URICanonicalize(base)
	for _, component := range components {
		if IsURL(component) {
			result = URICanonicalize(component)
			continue
		}
		component = URIEncode(RelpathCanonicalize(component))
		result = joinCanonical(result, component)
	}
	return URICanonicalize(result)
}

// URIDirname returns the canonical parent URI without decoding escapes.
func URIDirname(value string) string {
	value = URICanonicalize(value)
	root := uriRoot(value)
	directory, _ := splitPath(value, root)
	return directory
}

// URIBasename returns the decoded last path component, or an empty string for a root.
func URIBasename(value string) string {
	value = URICanonicalize(value)
	_, basename := splitPath(value, uriRoot(value))
	decoded, _ := URIDecode(basename)
	return decoded
}

// URISplit returns the encoded parent URI and decoded final component.
func URISplit(value string) (string, string) {
	value = URICanonicalize(value)
	directory, basename := splitPath(value, uriRoot(value))
	decoded, _ := URIDecode(basename)
	return directory, decoded
}

// URISkipAncestor returns the decoded path from parent to child if child is at or below parent.
func URISkipAncestor(parent, child string) (string, bool) {
	parent, child = URICanonicalize(parent), URICanonicalize(child)
	if uriRoot(parent) != uriRoot(child) {
		return "", false
	}
	remainder, ok := skipAncestor(parent, child)
	if !ok {
		return "", false
	}
	decoded, err := URIDecode(remainder)
	return decoded, err == nil
}

// URIIsAncestor reports whether child equals parent or lies below it.
func URIIsAncestor(parent, child string) bool {
	_, ok := URISkipAncestor(parent, child)
	return ok
}

// URIIsChild returns the decoded relative path only for strict descendants, at any depth.
func URIIsChild(parent, child string) (string, bool) {
	remainder, ok := URISkipAncestor(parent, child)
	return remainder, ok && remainder != ""
}

// URILongestAncestor returns the deepest shared URI or an empty string for different roots.
func URILongestAncestor(first, second string) string {
	first, second = URICanonicalize(first), URICanonicalize(second)
	return longestAncestor(first, second, URIDirname, func(a, b string) bool { return uriRoot(a) == uriRoot(b) })
}

// URICondense returns the common URI and decoded relative paths when possible.
// If removeRedundant is set, targets below another target are omitted.
func URICondense(targets []string, removeRedundant bool) (string, []string, error) {
	common, condensed := condense(targets, URICanonicalize, URILongestAncestor, URISkipAncestor, removeRedundant)
	return common, condensed, nil
}

//nolint:gochecknoglobals // immutable RFC 3986 Subversion URI safe-byte lookup table
var uriSafeTable = buildURISafeTable()

func buildURISafeTable() [256]bool {
	var t [256]bool
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = true
	}
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = true
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = true
	}
	for i := range len("-._~!$&'()*+,;=:@/") {
		t["-._~!$&'()*+,;=:@/"[i]] = true
	}
	return t
}

// URIEncode percent-encodes unsafe path bytes, preserving slashes.
func URIEncode(value string) string {
	firstUnsafe := 0
	for firstUnsafe < len(value) && uriSafeTable[value[firstUnsafe]] {
		firstUnsafe++
	}
	if firstUnsafe == len(value) {
		return value
	}
	var result strings.Builder
	result.Grow(len(value) + 8)
	result.WriteString(value[:firstUnsafe])
	const hexadecimal = "0123456789ABCDEF"
	for i := firstUnsafe; i < len(value); i++ {
		current := value[i]
		if uriSafeTable[current] {
			result.WriteByte(current)
		} else {
			result.WriteByte('%')
			result.WriteByte(hexadecimal[current>>4])
			result.WriteByte(hexadecimal[current&0x0f])
		}
	}
	return result.String()
}

// URIDecode decodes percent escapes without interpreting plus signs as spaces.
func URIDecode(value string) (string, error) {
	if strings.IndexByte(value, '%') < 0 {
		return value, nil
	}
	decoded := make([]byte, 0, len(value))
	for index := 0; index < len(value); index++ {
		if value[index] != '%' {
			decoded = append(decoded, value[index])
			continue
		}
		if index+2 >= len(value) {
			return "", fmt.Errorf("invalid URI escape at byte %d", index)
		}
		high, highOK := fromHex(value[index+1])
		low, lowOK := fromHex(value[index+2])
		if !highOK || !lowOK {
			return "", fmt.Errorf("invalid URI escape at byte %d", index)
		}
		decoded = append(decoded, high<<4|low)
		index += 2
	}
	return string(decoded), nil
}

// URIToDirent converts a file URL to a local path, accepting remote hosts only on Windows.
func URIToDirent(value string) (string, error) {
	canonical := URICanonicalize(value)
	if !strings.HasPrefix(canonical, fileURLPrefix) {
		return "", fmt.Errorf("%q is not a file URL", value)
	}
	remainder := canonical[len(fileURLPrefix):]
	slash := strings.IndexByte(remainder, '/')
	host, rawPath := remainder, ""
	if slash >= 0 {
		host, rawPath = remainder[:slash], remainder[slash:]
	}
	decoded, err := URIDecode(rawPath)
	if err != nil {
		return "", err
	}
	if host != "" && host != fileURLHostLocal {
		if runtime.GOOS != "windows" {
			return "", fmt.Errorf("file URL host %q is not local", host)
		}
		return DirentCanonicalize("//" + host + decoded), nil
	}
	if runtime.GOOS == "windows" && len(decoded) >= 3 && decoded[0] == '/' && isDrive(decoded[1:]) {
		decoded = decoded[1:]
	}
	if decoded == "" {
		decoded = "/"
	}
	return DirentCanonicalize(decoded), nil
}

// DirentToFileURL converts an absolute local path to a canonical file URL.
func DirentToFileURL(value string) (string, error) {
	value = DirentCanonicalize(value)
	if !DirentIsAbsolute(value) {
		return "", fmt.Errorf("dirent %q is not absolute", value)
	}
	if runtime.GOOS == "windows" {
		return windowsDirentToFileURL(value), nil
	}
	return URICanonicalize(fileURLPrefix + URIEncode(value)), nil
}

// windowsDirentToFileURL percent-encodes Windows drive and UNC path segments
// before URICanonicalize so literal %XX sequences on disk are not misinterpreted
// as existing percent-escapes by normalizeURIEscapes.
func windowsDirentToFileURL(value string) string {
	if isUNC(value) {
		parts := strings.SplitN(value[2:], "/", 3)
		encoded := parts[0] + "/" + URIEncode(parts[1])
		if len(parts) == 3 {
			encoded += "/" + URIEncode(parts[2])
		}
		return URICanonicalize(fileURLPrefix + encoded)
	}
	return URICanonicalize(fileURLPrefix + "/" + URIEncode(value))
}

func uriRoot(value string) string {
	separator := strings.Index(value, schemeSep)
	if separator < 0 {
		return ""
	}
	remainder := value[separator+len(schemeSep):]
	if slash := strings.IndexByte(remainder, '/'); slash >= 0 {
		return value[:separator+len(schemeSep)+slash]
	}
	return value
}

func defaultSchemePort(scheme string) (string, bool) {
	switch scheme {
	case "http":
		return defaultHTTPPort, true
	case "https":
		return defaultHTTPSPort, true
	case "svn":
		return defaultSVNPort, true
	default:
		return "", false
	}
}

func canonicalAuthority(scheme, authority string) string {
	userInfo := ""
	origHostPort := authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userInfo, origHostPort = authority[:at+1], authority[at+1:]
	}
	hostPort := strings.ToLower(origHostPort)
	port, ok := defaultSchemePort(scheme)
	if !ok {
		if hostPort == origHostPort {
			return authority
		}
		return userInfo + hostPort
	}
	separator := -1
	if strings.HasPrefix(hostPort, "[") {
		if bracket := strings.IndexByte(hostPort, ']'); bracket >= 0 && bracket+1 < len(hostPort) && hostPort[bracket+1] == ':' {
			separator = bracket + 1
		}
	} else if strings.Count(hostPort, ":") == 1 {
		separator = strings.IndexByte(hostPort, ':')
	}
	if separator >= 0 {
		candidate := hostPort[separator+1:]
		if candidate == "" || candidate == port {
			hostPort = hostPort[:separator]
		}
	}
	if hostPort == origHostPort {
		return authority
	}
	return userInfo + hostPort
}

func hasCanonicalURIEscapes(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c != '%' {
			if !uriSafeTable[c] {
				return false
			}
			continue
		}
		if i+2 >= len(value) || !isUpperHex(value[i+1]) || !isUpperHex(value[i+2]) {
			return false
		}
		high, _ := fromHex(value[i+1])
		low, _ := fromHex(value[i+2])
		if uriSafeTable[high<<4|low] {
			return false
		}
		i += 2
	}
	return true
}

func isUpperHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'F')
}

func normalizeURIEscapes(value string) string {
	if strings.IndexByte(value, '%') < 0 {
		return URIEncode(value)
	}
	if hasCanonicalURIEscapes(value) {
		return value
	}
	decoded := make([]byte, 0, len(value))
	for index := 0; index < len(value); index++ {
		current := value[index]
		if current == '%' && index+2 < len(value) {
			high, highOK := fromHex(value[index+1])
			low, lowOK := fromHex(value[index+2])
			if highOK && lowOK {
				decoded = append(decoded, high<<4|low)
				index += 2
				continue
			}
		}
		decoded = append(decoded, current)
	}
	return URIEncode(string(decoded))
}

func fromHex(value byte) (byte, bool) {
	switch {
	case value >= '0' && value <= '9':
		return value - '0', true
	case value >= 'a' && value <= 'f':
		return value - 'a' + 10, true
	case value >= 'A' && value <= 'F':
		return value - 'A' + 10, true
	default:
		return 0, false
	}
}
