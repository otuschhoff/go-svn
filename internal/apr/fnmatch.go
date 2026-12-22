// Package apr implements APR byte-wise filename matching for Subversion patterns.
package apr

// Ported from Apache APR 1.7.x strings/apr_fnmatch.c: apr_fnmatch (flags=0).
// Match bytes, including leading dots. Retry only the latest star.
func Match(pattern, name string) bool {
	p, i, star, retry := 0, 0, -1, 0
	for i < len(name) {
		if p < len(pattern) {
			if pattern[p] == '*' {
				p++
				star, retry = p, i
				continue
			}
			if n, ok := matchByte(pattern[p:], name[i]); ok {
				p += n
				i++
				continue
			}
		}
		if star < 0 {
			return false
		}
		retry++
		i, p = retry, star
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// Ported from Apache APR 1.7.x strings/apr_fnmatch.c: fnmatch_ch.
// An unterminated class or trailing escape is a literal.
func matchByte(p string, b byte) (int, bool) {
	switch p[0] {
	case '?':
		return 1, true
	case '\\':
		if len(p) > 1 {
			return 2, p[1] == b
		}
	case '[':
		return matchClass(p, b)
	}
	return 1, p[0] == b
}

func matchClass(p string, b byte) (int, bool) {
	first := 1
	neg := len(p) > 1 && (p[1] == '!' || p[1] == '^')
	if neg {
		first++
	}
	matched := false
	for i := first; i < len(p); {
		if p[i] == ']' && i != first {
			return i + 1, matched != neg
		}
		lo, next := classByte(p, i)
		i = next
		hi := lo
		if i+1 < len(p) && p[i] == '-' && p[i+1] != ']' {
			hi, i = classByte(p, i+1)
		}
		matched = matched || lo <= b && b <= hi
	}
	return 1, b == '['
}

func classByte(p string, i int) (byte, int) {
	if p[i] == '\\' && i+1 < len(p) {
		i++
	}
	return p[i], i + 1
}
