// Package path manipulates the four Subversion path representations defined by
// Apache Subversion's libsvn_subr/dirent_uri.c:
//
//   - Local filesystem paths (Dirent*): platform-aware paths using '/' in
//     internal form, supporting POSIX roots ("/"), Windows drive roots ("C:/")
//     and drive-relative paths ("C:foo"), and Windows UNC shares
//     ("//server/share").
//   - Relative paths (Relpath*): unrooted, slash-separated, unescaped paths
//     whose root is "".
//   - Repository filesystem paths (Fspath*): slash-separated paths always
//     prefixed by "/", whose root is "/".
//   - URIs (URI*): RFC 3986 / Subversion URLs with lowercase scheme and host,
//     omitted default ports (80/443/3690), and canonical uppercase percent
//     escapes for bytes outside Subversion's URI-safe set.
//
// Matching Apache Subversion, *Canonicalize functions collapse repeated
// slashes, trailing slashes, and "." segments while intentionally preserving
// ".." segments. Security boundaries that must reject upward traversal above a
// base directory must call [DirentIsUnderRoot].
package path

import (
	stdpath "path"
	"strings"
)

func isCanonicalComponents(value string, absolute bool) bool {
	if absolute {
		if value == "/" {
			return true
		}
		return len(value) > 1 && value[0] == '/' && hasCleanSegments(value[1:])
	}
	return value == "" || hasCleanSegments(value)
}

func hasCleanSegments(s string) bool {
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '/' {
			seg := s[start:i]
			if seg == "" || seg == "." {
				return false
			}
			start = i + 1
		}
	}
	return true
}

func canonicalComponents(value string, absolute bool) string {
	if isCanonicalComponents(value, absolute) {
		return value
	}
	var b strings.Builder
	b.Grow(len(value) + 1)
	if absolute {
		b.WriteByte('/')
	}
	wrote := false
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || part == "." {
			continue
		}
		if wrote {
			b.WriteByte('/')
		}
		b.WriteString(part)
		wrote = true
	}
	if !wrote {
		if absolute {
			return "/"
		}
		return ""
	}
	return b.String()
}

func joinCanonical(base string, components ...string) string {
	if len(components) == 0 {
		return base
	}
	if len(components) == 1 {
		c := components[0]
		if c == "" {
			return base
		}
		if base == "" || strings.HasSuffix(base, "/") {
			return base + c
		}
		return base + "/" + c
	}
	var b strings.Builder
	total := len(base)
	for _, c := range components {
		total += len(c) + 1
	}
	b.Grow(total)
	b.WriteString(base)
	for _, c := range components {
		if c == "" {
			continue
		}
		if b.Len() > 0 && b.String()[b.Len()-1] != '/' {
			b.WriteByte('/')
		}
		b.WriteString(c)
	}
	return b.String()
}

func splitPath(value, root string) (string, string) {
	if value == root || value == "" {
		return value, ""
	}
	index := strings.LastIndexByte(value, '/')
	if index < len(root) {
		if len(value) <= len(root) {
			return root, ""
		}
		return root, value[len(root):]
	}
	if index == 0 {
		return "/", value[1:]
	}
	return value[:index], value[index+1:]
}

func skipAncestor(parent, child string) (string, bool) {
	if parent == child {
		return "", true
	}
	if parent == "" {
		if stdpath.IsAbs(child) {
			return "", false
		}
		return child, true
	}
	if strings.HasSuffix(parent, "/") {
		if !strings.HasPrefix(child, parent) {
			return "", false
		}
		return child[len(parent):], true
	}
	if len(child) <= len(parent) || !strings.HasPrefix(child, parent) || child[len(parent)] != '/' {
		return "", false
	}
	return child[len(parent)+1:], true
}

func longestAncestor(first, second string, dirname func(string) string, compatible func(string, string) bool) string {
	if !compatible(first, second) {
		return ""
	}
	candidate := first
	for {
		if _, ok := skipAncestor(candidate, second); ok {
			return candidate
		}
		parent := dirname(candidate)
		if parent == candidate {
			return ""
		}
		candidate = parent
	}
}

func condense(targets []string, canonicalize func(string) string, longest func(string, string) string, skip func(string, string) (string, bool), removeRedundant bool) (string, []string) {
	if len(targets) == 0 {
		return "", nil
	}
	canonical := make([]string, len(targets))
	for index, target := range targets {
		canonical[index] = canonicalize(target)
	}
	common := canonical[0]
	for _, target := range canonical[1:] {
		common = longest(common, target)
	}
	result := make([]string, 0, len(canonical))
	for index, target := range canonical {
		if removeRedundant && hasAncestor(canonical, index, skip) {
			continue
		}
		remainder, ok := skip(common, target)
		if common == "" || !ok {
			remainder = target
		}
		result = append(result, remainder)
	}
	return common, result
}

func hasAncestor(targets []string, index int, skip func(string, string) (string, bool)) bool {
	for i, other := range targets {
		if i == index {
			continue
		}
		if child, related := skip(other, targets[index]); related && child != "" {
			return true
		}
	}
	return false
}
