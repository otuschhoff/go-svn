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

type hunkMatcher struct {
	lines               []string
	matches             []patchMatch
	ignore              bool
	offset, previousEnd int
}

// Match against the unmodified target; only splice hunks after all offsets
// are known (libsvn_client/patch.c:get_hunk_info, scan_for_match).
func applyHunks(src string, exists bool, hunks []patchHunk, ignore bool) (string, []patchMatch) {
	matcher := hunkMatcher{lines: patchLines(src), ignore: ignore}
	for _, h := range hunks {
		m := matcher.match(&h, exists)
		matcher.matches = append(matcher.matches, m)
	}
	matches := matcher.matches
	slices.SortStableFunc(matches, func(a, b patchMatch) int {
		if a.state != 'U' || b.state != 'U' {
			return cmp.Compare(b.line, a.line)
		}
		return cmp.Compare(a.line, b.line)
	})
	return spliceHunks(matcher.lines, matches), matches
}

func (s *hunkMatcher) equal(h *patchHunk, line int, want []string, fuzz int) bool {
	if line < 1 || line-1+len(want) > len(s.lines) {
		return false
	}
	for j, text := range want {
		if (j < fuzz && h.leading > fuzz) || (j >= len(want)-fuzz && h.trailing > fuzz) {
			continue
		}
		a, b := noEOL(text), noEOL(s.lines[line-1+j])
		if a != b && (!s.ignore || !slices.Equal(strings.Fields(a), strings.Fields(b))) {
			return false
		}
	}
	return true
}

func (s *hunkMatcher) fits(h *patchHunk, line, fuzz int) bool {
	if !s.equal(h, line, h.old, fuzz) {
		return false
	}
	for _, prev := range s.matches {
		if prev.state == 'U' && line < prev.line+len(prev.old) && prev.line < line+len(h.old) {
			return false
		}
	}
	return true
}

func (s *hunkMatcher) nearest(h *patchHunk, center, fuzz int) int {
	best := 0
	for i := 1; i <= len(s.lines)+1; i++ {
		dist := max(i-center, center-i)
		bestDist := max(best-center, center-best)
		// Break ties in favor of keeping hunks in source order.
		ordered := best < s.previousEnd && i >= s.previousEnd
		if (best == 0 || dist < bestDist || ordered && dist == bestDist) && s.fits(h, i, fuzz) {
			best = i
		}
	}
	return best
}

func (s *hunkMatcher) match(h *patchHunk, exists bool) patchMatch {
	m := patchMatch{patchHunk: *h, state: 'C'}
	switch {
	case h.start == 0:
		if h.penalty != 0 || len(h.old) != 0 {
			return m
		}
		if !exists || len(s.lines) == 0 {
			m.line, m.state = 1, 'U'
		} else if len(s.lines) == len(h.new) && s.equal(h, 1, h.new, 0) {
			m.state = 'G'
		}
	case !exists:
		if h.next == 0 {
			m.state = 'G'
		}
	default:
		s.scan(&m)
	}
	return m
}

func (s *hunkMatcher) scan(m *patchMatch) {
	h := &m.patchHunk
	center := h.start + s.offset
	for f := h.penalty; f <= 2; f++ {
		fuzz := f - h.penalty
		switch {
		case f == 0 && (h.leading == 0 || h.trailing == 0) && len(h.new) > len(h.old) && s.equal(h, h.next, h.new, 0):
			m.state = 'G'
			return
		case s.fits(h, center, fuzz):
			m.line = center
		case f == 0 && len(h.new) > 0 && s.equal(h, h.next, h.new, 0):
			m.state = 'G'
			return
		default:
			m.line = s.nearest(h, center, fuzz)
		}
		if m.line != 0 {
			m.state, m.fuzz = 'U', f
			s.offset = m.line - h.start
			s.previousEnd = m.line + len(h.old)
			return
		}
	}
}

func spliceHunks(lines []string, matches []patchMatch) string {
	var out strings.Builder
	pos := 0
	for _, m := range matches {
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
		for _, s := range lines[pos : m.line-1+left] {
			out.WriteString(s)
		}
		for _, s := range m.new[left : len(m.new)-right] {
			out.WriteString(s)
		}
		pos = m.line - 1 + len(m.old) - right
	}
	for _, s := range lines[pos:] {
		out.WriteString(s)
	}
	return out.String()
}
