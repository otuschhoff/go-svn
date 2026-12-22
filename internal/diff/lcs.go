// Package diff computes line differences and renders unified patches.
// Adapted from Apache Subversion libsvn_diff/lcs.c (Apache License 2.0).
package diff

import (
	"context"
	"fmt"
)

type token struct {
	line int
	key  string
}
type (
	point struct{ x, y int }
	snake struct {
		point
		middle point
	}
)

// Wu-Manber-Myers, with the fp order and tie rule of lcs.c:110-123,340-351.
// Carry the first point crossing the midpoint instead of retaining all paths.
// Replaying each half with the same tie rule keeps traceback linear in space.
func advanceSnake(a, b []token, fp []snake, n, k int) {
	m := len(a)
	limit := len(b)
	i := n + 1 + k
	s := fp[i-1]
	if s.y >= fp[i+1].y {
		s.y++
	} else {
		s = fp[i+1]
		s.x++
	}
	half := (m + limit) / 2
	for {
		if s.middle == (point{}) && s.x+s.y >= half {
			s.middle = s.point
		}
		if s.x >= m || s.y >= limit || a[s.x].key != b[s.y].key {
			break
		}
		s.x++
		s.y++
	}
	fp[i] = s
}

func midpoint(ctx context.Context, a, b []token, scratch *[]snake) (point, error) {
	m, n := len(a), len(b)
	need := m + n + 3
	if cap(*scratch) < need {
		*scratch = make([]snake, need)
	}
	fp := (*scratch)[:need]
	clear(fp)
	for i := range fp {
		fp[i].y = -1
	}
	d := m - n
	for p := 0; ; p++ {
		if err := ctx.Err(); err != nil {
			return point{}, fmt.Errorf("diff canceled: %w", err)
		}
		for k := min(d, 0) - p; k < 0; k++ {
			advanceSnake(a, b, fp, n, k)
		}
		for k := max(d, 0) + p; k >= 0; k-- {
			advanceSnake(a, b, fp, n, k)
		}
		if fp[n+1].y == n {
			return fp[n+1].middle, nil
		}
	}
}

func alignedTokens(old, next []string, o Options) (int, int, []token, []token) {
	// libsvn_diff/diff_file.c:367-457,578-622 compares raw bytes, leaving
	// fifty suffix lines available for alignment.
	prefix, suffix := 0, 0
	size := min(len(old), len(next))
	for prefix < size && old[prefix] == next[prefix] {
		prefix++
	}
	for suffix < size-prefix && old[len(old)-1-suffix] == next[len(next)-1-suffix] {
		suffix++
	}
	suffix = max(0, suffix-50)
	seen := map[string]byte{}
	tokens := func(lines []string, mask byte) []token {
		var result []token
		for i := prefix; i < len(lines)-suffix; i++ {
			key := normalize(lines[i], o)
			seen[key] |= mask
			result = append(result, token{i, key})
		}
		return result
	}
	a, b := tokens(old, 1), tokens(next, 2)
	common := func(t []token) []token {
		out := t[:0]
		for _, v := range t {
			if seen[v.key] == 3 {
				out = append(out, v)
			}
		}
		return out
	}
	return prefix, suffix, common(a), common(b)
}

func traceMatches(ctx context.Context, a, b []token, gap func(int, int), match func()) error {
	var scratch []snake
	var trace func([]token, []token) error
	trace = func(a, b []token) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for len(a) > 0 && len(b) > 0 && a[0].key == b[0].key {
			gap(a[0].line, b[0].line)
			match()
			a, b = a[1:], b[1:]
		}
		if len(a) == 0 || len(b) == 0 {
			return nil
		}
		p, err := midpoint(ctx, a, b, &scratch)
		if err != nil {
			return err
		}
		if err := trace(a[:p.x], b[:p.y]); err != nil {
			return err
		}
		return trace(a[p.x:], b[p.y:])
	}
	return trace(a, b)
}

func operations(ctx context.Context, oldData, newData []byte, o Options) ([]Operation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	old, next := Lines(oldData), Lines(newData)
	prefix, suffix, a, b := alignedTokens(old, next, o)
	ops := make([]Operation, 0, len(old)+len(next))
	i, j := 0, 0
	gap := func(x, y int) {
		for ; i < x; i++ {
			ops = append(ops, Operation{Delete, old[i]})
		}
		for ; j < y; j++ {
			ops = append(ops, Operation{Add, next[j]})
		}
	}
	match := func() { ops = append(ops, Operation{Equal, old[i]}); i++; j++ }
	for i < prefix {
		match()
	}
	if err := traceMatches(ctx, a, b, gap, match); err != nil {
		return nil, err
	}
	gap(len(old)-suffix, len(next)-suffix)
	for i < len(old) {
		match()
	}
	return ops, nil
}
