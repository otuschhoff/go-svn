package client

import (
	"cmp"
	"slices"
	"strings"
)

type patchMatch struct {
	patchHunk
	line, fuzz int
	state      byte
}

// hunkMatcher matches hunks against the unmodified lines of a target.
type hunkMatcher struct {
	lines               []string
	ignore              bool // whitespace
	matches             []patchMatch
	offset, previousEnd int
}

// Match against the unmodified target; only splice hunks after all offsets
// are known (libsvn_client/patch.c:get_hunk_info, scan_for_match).
func applyHunks(src string, exists bool, hunks []patchHunk, ignore bool) (string, []patchMatch) {
	t := &hunkMatcher{lines: patchLines(src), ignore: ignore, matches: make([]patchMatch, 0, len(hunks))}
	for _, h := range hunks {
		m := patchMatch{patchHunk: h, state: 'C'}
		switch {
		case h.start == 0:
			t.matchNew(&m, exists)
		case exists:
			t.match(&m)
		case h.next == 0:
			m.state = 'G'
		}
		t.matches = append(t.matches, m)
	}
	slices.SortStableFunc(t.matches, func(a, b patchMatch) int {
		if a.state != 'U' || b.state != 'U' {
			return cmp.Compare(b.line, a.line)
		}
		return cmp.Compare(a.line, b.line)
	})
	return t.splice(len(src)), t.matches
}

// matchNew matches a hunk that creates the target.
func (t *hunkMatcher) matchNew(m *patchMatch, exists bool) {
	if m.penalty != 0 || len(m.old) != 0 {
		return
	}
	if !exists || len(t.lines) == 0 {
		m.line, m.state = 1, 'U'
	} else if len(t.lines) == len(m.new) && t.equal(m, 1, m.new, 0) {
		m.state = 'G'
	}
}

// match finds the closest place for a hunk, with as little fuzz as possible.
func (t *hunkMatcher) match(m *patchMatch) {
	for f := m.penalty; f <= 2; f++ {
		center := m.start + t.offset
		applied := f == 0 && t.equal(m, m.next, m.new, 0)
		if applied && (m.leading == 0 || m.trailing == 0) && len(m.new) > len(m.old) {
			m.state = 'G'
			return
		}
		switch {
		case t.fits(m, center, f):
			m.line = center
		case applied && len(m.new) > 0:
			m.state = 'G'
			return
		default:
			t.scan(m, center, f)
		}
		if m.line != 0 {
			m.state = 'U'
			m.fuzz = f
			t.offset = m.line - m.start
			t.previousEnd = m.line + len(m.old)
			return
		}
	}
}

// scan sets the matching line closest to center. At equal distance it prefers
// the first one after the previous hunk.
func (t *hunkMatcher) scan(m *patchMatch, center, fuzz int) {
	for i := 1; i <= len(t.lines)+1; i++ {
		distance, best := max(i-center, center-i), max(m.line-center, center-m.line)
		if (m.line == 0 || distance < best || m.line < t.previousEnd && i >= t.previousEnd && distance == best) && t.fits(m, i, fuzz) {
			m.line = i
		}
	}
}

// fits reports whether a hunk matches at line and no earlier hunk is there.
func (t *hunkMatcher) fits(m *patchMatch, line, fuzz int) bool {
	return t.equal(m, line, m.old, fuzz-m.penalty) && !slices.ContainsFunc(t.matches, func(prev patchMatch) bool {
		return prev.state == 'U' && line < prev.line+len(prev.old) && prev.line < line+len(m.old)
	})
}

// equal compares the lines from line on, except for fuzz lines of context at
// both ends.
func (t *hunkMatcher) equal(m *patchMatch, line int, want []string, fuzz int) bool {
	if line < 1 || line-1+len(want) > len(t.lines) {
		return false
	}
	for j, s := range want {
		if (j < fuzz && m.leading > fuzz) || (j >= len(want)-fuzz && m.trailing > fuzz) {
			continue
		}
		a, b := noEOL(s), noEOL(t.lines[line-1+j])
		if a != b && (!t.ignore || !slices.Equal(strings.Fields(a), strings.Fields(b))) {
			return false
		}
	}
	return true
}

// splice returns the target with all matching hunks applied.
func (t *hunkMatcher) splice(size int) string {
	var out strings.Builder
	out.Grow(size)
	write := func(lines []string) {
		for _, s := range lines {
			out.WriteString(s)
		}
	}
	pos := 0
	for _, m := range t.matches {
		if m.state != 'U' || m.line-1 < pos {
			continue
		}
		f := m.fuzz - m.penalty
		left, right := 0, 0
		if m.leading > f {
			left = f
		}
		if m.trailing > f {
			right = f
		}
		write(t.lines[pos : m.line-1+left])
		write(m.new[left : len(m.new)-right])
		pos = m.line - 1 + len(m.old) - right
	}
	write(t.lines[pos:])
	return out.String()
}
