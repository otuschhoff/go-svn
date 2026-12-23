// Package apr ports the Apache Portable Runtime string helpers that Subversion relies on.
package apr

// Match reports whether name matches the glob pattern.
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
	i := 1
	neg := i < len(p) && (p[i] == '!' || p[i] == '^')
	if neg {
		i++
	}
	first := i
	matched := false
	for i < len(p) {
		if p[i] == ']' && i != first {
			return i + 1, matched != neg
		}
		lo, hi, next := classRange(p, i)
		if next == 0 {
			break
		}
		i = next
		matched = matched || lo <= b && b <= hi
	}
	return 1, p[0] == b
}

// classRange reads a member or range at p[i] and returns its bounds and the index after it,
// or a zero index when it ends in a trailing escape.
func classRange(p string, i int) (byte, byte, int) {
	lo, i, ok := classByte(p, i)
	if !ok {
		return 0, 0, 0
	}
	if i+1 >= len(p) || p[i] != '-' || p[i+1] == ']' {
		return lo, lo, i
	}
	hi, i, ok := classByte(p, i+1)
	if !ok {
		return 0, 0, 0
	}
	return lo, hi, i
}

// classByte reads the possibly escaped class member at p[i] and returns the index after it.
// It fails on a trailing escape.
func classByte(p string, i int) (byte, int, bool) {
	if p[i] == '\\' {
		i++
		if i == len(p) {
			return 0, i, false
		}
	}
	return p[i], i + 1, true
}
