package authz

import (
	"cmp"
	"slices"
	"strings"
)

type kind byte

const (
	literal kind = iota
	prefix
	suffix
	anySegment
	recursive
	fnmatch

	globTypeToken       = "glob"
	ruleKeyKindOffset   = byte('@')
	maxRulePathSegments = 1024 // bounds filtered-tree depth and recursive finish() stack
)

type segment struct {
	kind    kind
	pattern string
}

// Ported from Apache APR strings/apr_fnmatch.c: apr_fnmatch_test.
func hasGlob(s string) bool {
	bracket := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*', '?':
			return true
		case '\\':
			i++
		case '[':
			bracket = true
		case ']':
			if bracket {
				return true
			}
		}
	}
	return false
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): unescape_in_place
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): parse_rule_path, svn_authz__reverse_string
func globSegment(s string) segment {
	switch {
	case !hasGlob(s):
		return segment{literal, unescape(s)}
	case s == "*":
		return segment{kind: anySegment}
	case s == "**":
		return segment{kind: recursive}
	case s[0] == '*' && !hasGlob(s[1:]):
		// Suffix lookup uses byte-reversed prefixes, not reversed runes.
		b := []byte(unescape(s[1:]))
		slices.Reverse(b)
		return segment{suffix, string(b)}
	case len(s) >= 2 && strings.HasSuffix(s, "*") && s[len(s)-2] != '\\' && !hasGlob(s[:len(s)-1]):
		return segment{prefix, unescape(s[:len(s)-1])}
	default:
		return segment{fnmatch, s}
	}
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): parse_rule_path
func (c *acl) parsePath(path, section string, glob bool) error {
	if len(path) == 0 || path[0] != '/' {
		return invalid("Section is not valid in the authz file: [%s]", section)
	}
	for part := range strings.SplitSeq(path[1:], "/") {
		if part == "" && len(c.path) == 0 {
			return nil
		} // Apache treats an empty first segment as root.
		if part == "" || part == "." || part == ".." {
			reason := "'" + part + "'"
			if part == "" {
				reason = "empty name"
			}
			return invalid("Non-canonical path '%s' in authz rule [%s]: Found %s in authz rule path", path, section, reason)
		}
		if glob {
			c.appendGlob(globSegment(part))
		} else {
			c.path = append(c.path, segment{literal, part})
		}
		if len(c.path) > maxRulePathSegments {
			return invalid("Authz rule path '%s' in [%s] exceeds maximum depth of %d segments", path, section, maxRulePathSegments)
		}
	}
	return nil
}

// Collapse adjacent ** segments and normalize **/* to */**.
func (c *acl) appendGlob(s segment) {
	if n := len(c.path); n > 0 && c.path[n-1].kind == recursive {
		if s.kind == recursive {
			return
		}
		if s.kind == anySegment {
			c.path[n-1].kind = anySegment
			s.kind = recursive
		}
	}
	c.path = append(c.path, s)
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): check_unique_rule
func (p *parser) unique(c *acl, section string) error {
	p.keyBuf = p.keyBuf[:0]
	p.keyBuf = append(p.keyBuf, c.repo...)
	p.keyBuf = append(p.keyBuf, '\n')
	for _, s := range c.path {
		p.keyBuf = append(p.keyBuf, ruleKeyKindOffset+byte(s.kind))
		p.keyBuf = append(p.keyBuf, s.pattern...)
		p.keyBuf = append(p.keyBuf, '\n')
	}
	// Go's compiler avoids allocating for map[string]V lookups keyed by string([]byte);
	// only unique entries copy p.keyBuf into an immutable string key.
	if prev, ok := p.rules[string(p.keyBuf)]; ok {
		return invalid("Section [%s] describes the same rule as section [%s]", section, prev)
	}
	p.rules[string(p.keyBuf)] = section
	return nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): rules_open_section
func (p *parser) openRule(section string) error {
	path, glob := strings.CutPrefix(section, ":")
	if glob {
		token, rest, ok := strings.Cut(path, ":")
		if !ok {
			return invalid("Empty repository name in authz rule [%s]", section)
		}
		if token != globTypeToken {
			return invalid("Invalid type token '%s' in authz rule [%s]", token, section)
		}
		path = rest
	}
	c := acl{seq: len(p.pending)}
	if !strings.HasPrefix(path, "/") {
		if repo, rest, ok := strings.Cut(path, ":"); ok {
			if repo == "" {
				return invalid("Empty repository name in authz rule [%s]", section)
			}
			c.repo, path = repo, rest
		}
	}
	if !strings.HasPrefix(path, "/") {
		return invalid("Section is not valid in the authz file: [%s]", section)
	}
	if err := c.parsePath(path, section, glob); err != nil {
		return err
	}
	if err := p.unique(&c, section); err != nil {
		return err
	}
	p.pending = append(p.pending, parsedACL{acl: c})
	return nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): compare_parsed_acls, svn_authz__compare_paths, svn_authz__compare_rules
func compareACL(a, b parsedACL) int {
	diff := slices.CompareFunc(a.path, b.path, func(x, y segment) int {
		if x.kind != y.kind {
			return cmp.Compare(x.kind, y.kind)
		}
		return strings.Compare(x.pattern, y.pattern)
	})
	return cmp.Or(diff, strings.Compare(a.repo, b.repo), cmp.Compare(a.seq, b.seq))
}
