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

// Match against the unmodified target; only splice hunks after all offsets
// are known (libsvn_client/patch.c:get_hunk_info, scan_for_match).
func applyHunks(src string, exists bool, hunks []patchHunk, ignore bool) (string, []patchMatch) {
	lines := patchLines(src)
	var matches []patchMatch
	offset, previousEnd := 0, 0
	for _, h := range hunks {
		m := patchMatch{patchHunk: h, state: 'C'}
		equal := func(line int, want []string, fuzz int) bool {
			if line < 1 || line-1+len(want) > len(lines) {
				return false
			}
			for j, s := range want {
				if (j < fuzz && h.leading > fuzz) || (j >= len(want)-fuzz && h.trailing > fuzz) {
					continue
				}
				a, b := noEOL(s), noEOL(lines[line-1+j])
				if a != b && (!ignore || !slices.Equal(strings.Fields(a), strings.Fields(b))) {
					return false
				}
			}
			return true
		}
		switch {
		case h.start == 0:
			if h.penalty == 0 && len(h.old) == 0 {
				if !exists || src == "" {
					m.line, m.state = 1, 'U'
				} else if len(lines) == len(h.new) && equal(1, h.new, 0) {
					m.state = 'G'
				}
			}
		case !exists:
			if h.next == 0 {
				m.state = 'G'
			}
		default:
		fuzz:
			for f := h.penalty; f <= 2; f++ {
				fits := func(line int) bool {
					if !equal(line, h.old, f-h.penalty) {
						return false
					}
					for _, prev := range matches {
						if prev.state == 'U' && line < prev.line+len(prev.old) && prev.line < line+len(h.old) {
							return false
						}
					}
					return true
				}
				center := h.start + offset
				if f == 0 && (h.leading == 0 || h.trailing == 0) && len(h.new) > len(h.old) && equal(h.next, h.new, 0) {
					m.state = 'G'
					break
				}
				switch {
				case fits(center):
					m.line = center
				case f == 0 && len(h.new) > 0 && equal(h.next, h.new, 0):
					m.state = 'G'
					break fuzz
				default:
					for i := 1; i <= len(lines)+1; i++ {
						curDist := max(i-center, center-i)
						bestDist := max(m.line-center, center-m.line)
						if (m.line == 0 || curDist < bestDist || m.line < previousEnd && i >= previousEnd && curDist == bestDist) && fits(i) {
							m.line = i
						}
					}
				}
				if m.line != 0 {
					m.state = 'U'
					m.fuzz = f
					offset = m.line - h.start
					previousEnd = m.line + len(h.old)
					break
				}
			}
		}
		matches = append(matches, m)
	}
	slices.SortStableFunc(matches, func(a, b patchMatch) int {
		if a.state != 'U' || b.state != 'U' {
			return cmp.Compare(b.line, a.line)
		}
		return cmp.Compare(a.line, b.line)
	})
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
	return out.String(), matches
}
