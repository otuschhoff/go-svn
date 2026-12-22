// Package diff3 merges local and incoming line edits against a common base.
package diff3

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
)

type Result struct {
	Contents   []byte
	Conflicted bool
}

type hunk struct {
	start, end int
	lines      []string
}

// TranslateEOL keeps the three inputs and conflict markers in the same style.
func TranslateEOL(style string, texts ...*[]byte) error {
	if style == "" {
		return nil
	}
	for _, data := range texts {
		var buf bytes.Buffer
		if err := props.Translate(bytes.NewReader(*data), &buf, style, nil, false, true); err != nil {
			return errctx.Wrap("translate merge line endings", err)
		}
		*data = buf.Bytes()
	}
	return nil
}

func Merge(base, mine, theirs []byte, oldLabel, newLabel string) Result {
	return MergeWithOptions(base, mine, theirs, ".mine", oldLabel, newLabel, diff.Options{})
}

func MergeWithOptions(base, mine, theirs []byte, mineLabel, oldLabel, newLabel string, options diff.Options) Result {
	return MergeWithFavor(base, mine, theirs, mineLabel, oldLabel, newLabel, options, Markers)
}

type Favor int

const (
	Markers Favor = iota
	Mine
	Theirs
)

// Select conflicting hunks before rendering markers: a side may lack a final newline.
func MergeWithFavor(base, mine, theirs []byte, mineLabel, oldLabel, newLabel string, options diff.Options, favor Favor) Result {
	res, _ := MergeWithFavorContext(context.Background(), base, mine, theirs, mineLabel, oldLabel, newLabel, options, favor)
	return res
}

// MergeWithFavorContext performs a 3-way merge honoring ctx cancellation.
func MergeWithFavorContext(ctx context.Context, base, mine, theirs []byte, mineLabel, oldLabel, newLabel string, options diff.Options, favor Favor) (Result, error) {
	baseLines := diff.Lines(base)
	var local []string
	if options.IgnoreSpaceChange || options.IgnoreAllSpace || options.IgnoreEOL {
		local = diff.Lines(mine)
	}
	mineHunks, err := differences(ctx, base, mine, options, baseLines, local)
	if err != nil {
		return Result{}, err
	}
	theirHunks, err := differences(ctx, base, theirs, options, nil, nil)
	if err != nil {
		return Result{}, err
	}
	return mergeHunks(baseLines, mineHunks, theirHunks, mineLabel, oldLabel, newLabel, favor), nil
}

func mergeHunks(baseLines []string, mineHunks, theirHunks []hunk, mineLabel, oldLabel, newLabel string, favor Favor) Result {
	var output bytes.Buffer
	position := 0
	conflicted := false
	for mineIndex < len(mineHunks) || theirIndex < len(theirHunks) {
		next := nextHunkStart(len(baseLines), mineHunks, mineIndex, theirHunks, theirIndex)
		writeLines(&output, baseLines[position:next])
		end, mineEnd, theirEnd := advanceTouchingHunks(next, mineHunks, mineIndex, theirHunks, theirIndex)
		mineChanged := mineEnd > mineIndex
		theirsChanged := theirEnd > theirIndex
		mineResult := apply(baseLines, next, end, mineHunks[mineIndex:mineEnd])
		theirResult := apply(baseLines, next, end, theirHunks[theirIndex:theirEnd])
		if renderHunkChoice(&output, baseLines[next:end], mineResult, theirResult, mineChanged, theirsChanged, mineLabel, oldLabel, newLabel, favor) {
			conflicted = true
		}
		position = end
		mineHunks, theirHunks = mineHunks[mineEnd:], theirHunks[theirEnd:]
	}
	writeLines(&output, baseLines[position:])
	return Result{Contents: output.Bytes(), Conflicted: conflicted}
}

func nextHunkStart(limit int, mineHunks []hunk, mineIndex int, theirHunks []hunk, theirIndex int) int {
	next := limit
	if mineIndex < len(mineHunks) && mineHunks[mineIndex].start < next {
		next = mineHunks[mineIndex].start
	}
	if theirIndex < len(theirHunks) && theirHunks[theirIndex].start < next {
		next = theirHunks[theirIndex].start
	}
	return next
}

func advanceTouchingHunks(next int, mineHunks []hunk, mineStart int, theirHunks []hunk, theirStart int) (int, int, int) {
	end := next
	mineEnd, theirEnd := mineStart, theirStart
	for {
		changed := false
		for mineEnd < len(mineHunks) && touches(mineHunks[mineEnd], next, end) {
			if mineHunks[mineEnd].end > end {
				end = mineHunks[mineEnd].end
			}
			mineEnd++
			changed = true
		}
		for theirEnd < len(theirHunks) && touches(theirHunks[theirEnd], next, end) {
			if theirHunks[theirEnd].end > end {
				end = theirHunks[theirEnd].end
			}
			theirEnd++
			changed = true
		}
		if !changed {
			return end, mineEnd, theirEnd
		}
	}
}

func renderHunkChoice(output *bytes.Buffer, baseSlice, mineResult, theirResult []string, mineChanged, theirsChanged bool, mineLabel, oldLabel, newLabel string, favor Favor) bool {
	switch {
	case !mineChanged:
		writeLines(output, theirResult)
		return false
	case !theirsChanged || slices.Equal(mineResult, theirResult):
		writeLines(output, mineResult)
		return false
	case favor == Mine:
		writeLines(output, mineResult)
		return true
	case favor == Theirs:
		writeLines(output, theirResult)
		return true
	default:
		output.WriteString("<<<<<<< " + mineLabel + "\n")
		writeLines(output, mineResult)
		output.WriteString("||||||| ")
		output.WriteString(oldLabel)
		output.WriteByte('\n')
		writeLines(output, baseSlice)
		output.WriteString("=======\n")
		writeLines(output, theirResult)
		output.WriteString(">>>>>>> ")
		output.WriteString(newLabel)
		output.WriteByte('\n')
		return true
	}
}
func touches(change hunk, start, end int) bool {
	if start == end {
		return change.start == start
	}
	if change.start == change.end {
		return change.start >= start && change.start <= end
	}
	return change.start < end && change.end > start
}

func apply(base []string, start, end int, changes []hunk) []string {
	var result []string
	position := start
	for _, change := range changes {
		result = append(result, base[position:change.start]...)
		result = append(result, change.lines...)
		position = change.end
	}
	return append(result, base[position:end]...)
}

func differences(ctx context.Context, base, target []byte, options diff.Options, baseLines, local []string) ([]hunk, error) {
	ops, err := diff.OperationsContext(ctx, base, target, options)
	if err != nil {
		return nil, fmt.Errorf("diff3 operations: %w", err)
	}
	var hunks []hunk
	pos := 0
	i := 0
	for _, op := range ops {
		if op.Kind == diff.Equal {
			// Preserve the working spelling of lines equal under -x.
			if local != nil {
				baseLines[pos] = local[i]
			}
			i++
			pos++
			continue
		}
		if len(hunks) == 0 || hunks[len(hunks)-1].end != pos {
			hunks = append(hunks, hunk{start: pos, end: pos})
		}
		h := &hunks[len(hunks)-1]
		if op.Kind == diff.Delete {
			pos++
			h.end = pos
		} else {
			h.lines = append(h.lines, op.Line)
			i++
		}
	}
	return hunks, nil
}

func writeLines(output *bytes.Buffer, lines []string) {
	for _, line := range lines {
		output.WriteString(line)
	}
}
