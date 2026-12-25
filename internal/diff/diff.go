package diff

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var (
	diffPrefixEqual  = []byte{' '} //nolint:gochecknoglobals // immutable diff line prefix
	diffPrefixDelete = []byte{'-'} //nolint:gochecknoglobals // immutable diff line prefix
	diffPrefixAdd    = []byte{'+'} //nolint:gochecknoglobals // immutable diff line prefix
)

type Options struct {
	IgnoreAllSpace    bool
	IgnoreSpaceChange bool
	IgnoreEOL         bool
	ContextLines      int
	ContextSet        bool
}

type OperationKind uint8

const (
	Equal OperationKind = iota
	Delete
	Add
)

type Operation struct {
	Kind OperationKind
	Line string
}

func Lines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	lineCount := bytes.Count(data, []byte{'\n'})
	if lineCount == 0 {
		lineCount = bytes.Count(data, []byte{'\r'})
	}
	lines := make([]string, 0, lineCount+1)
	for s := string(data); len(s) > 0; {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 {
			return append(lines, s)
		}
		if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
			i++
		}
		lines = append(lines, s[:i+1])
		s = s[i+1:]
	}
	return lines
}

// libsvn_diff/util.c:264-306: even leading and trailing runs count for -b.
func normalize(line string, o Options) string {
	if o.IgnoreEOL && strings.HasSuffix(line, "\r\n") {
		line = line[:len(line)-2] + "\n"
	} else if o.IgnoreEOL && strings.HasSuffix(line, "\r") {
		line = line[:len(line)-1] + "\n"
	}
	if !o.IgnoreAllSpace && !o.IgnoreSpaceChange {
		return line
	}
	var b strings.Builder
	space := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ', '\t', '\v', '\f':
			if !o.IgnoreAllSpace && !space {
				b.WriteByte(' ')
			}
			space = true
		default:
			b.WriteByte(line[i])
			space = false
		}
	}
	return b.String()
}

// OperationsContext computes the diff operations between oldData and newData,
// aborting early if ctx is canceled.
func OperationsContext(ctx context.Context, oldData, newData []byte, options Options) ([]Operation, error) {
	return operations(ctx, oldData, newData, options)
}

func Operations(oldData, newData []byte, options Options) []Operation {
	ops, _ := operations(context.Background(), oldData, newData, options)
	return ops
}

func Unified(oldData, newData []byte, oldLabel, newLabel string, options Options) []byte {
	var out bytes.Buffer
	_ = WriteUnified(context.Background(), &out, oldData, newData, oldLabel, newLabel, options, nil)
	return out.Bytes()
}

func UnifiedProperty(oldData, newData []byte) []byte {
	var out bytes.Buffer
	_ = WriteProperty(context.Background(), &out, oldData, newData)
	return out.Bytes()
}

const (
	fileHunkMarker     = "@@"
	propertyHunkMarker = "##"
)

func WriteProperty(ctx context.Context, w io.Writer, a, b []byte) error {
	return unified(ctx, w, a, b, Options{}, nil, propertyHunkMarker, "property")
}

// WriteUnified calls start only when a hunk survives normalization.
func WriteUnified(ctx context.Context, w io.Writer, a, b []byte, oldLabel, newLabel string, o Options, start func() error) error {
	return unified(ctx, w, a, b, o, func() error {
		if start != nil {
			if err := start(); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(w, "--- %s\n+++ %s\n", oldLabel, newLabel)
		return err
	}, fileHunkMarker, "file")
}

func unified(ctx context.Context, output io.Writer, a, b []byte, options Options, startHeader func() error, marker, noun string) error {
	operations, err := operations(ctx, a, b, options)
	if err != nil {
		return err
	}
	var changes []int
	for index, operation := range operations {
		if operation.Kind != Equal {
			changes = append(changes, index)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if startHeader != nil {
		if err := startHeader(); err != nil {
			return err
		}
	}
	const defaultContextLines = 3
	previous, oldStart, newStart := 0, 1, 1
	contextLines := defaultContextLines
	if options.ContextSet {
		contextLines = max(0, options.ContextLines)
	}
	for len(changes) > 0 {
		last := changes[0]
		start := max(0, last-contextLines)
		changes = changes[1:]
		for len(changes) > 0 && changes[0]-last <= max(1, 2*contextLines) {
			last = changes[0]
			changes = changes[1:]
		}
		end := min(len(operations), last+contextLines+1)
		dx, dy := linePositions(operations[previous:start])
		oldStart += dx
		newStart += dy
		previous = start
		if err := writeHunk(ctx, output, operations[start:end], oldStart, newStart, marker, noun); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func writeHunk(ctx context.Context, output io.Writer, hunk []Operation, oldStart, newStart int, marker, noun string) error {
	oldCount, newCount := linePositions(hunk)
	if _, err := fmt.Fprintf(output, "%s -%s +%s %s\n", marker, formatRange(oldStart, oldCount), formatRange(newStart, newCount), marker); err != nil {
		return err
	}
	for _, operation := range hunk {
		prefix := diffPrefixEqual
		switch operation.Kind {
		case Delete:
			prefix = diffPrefixDelete
		case Add:
			prefix = diffPrefixAdd
		case Equal:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := output.Write(prefix)
		if err == nil {
			_, err = io.WriteString(output, operation.Line)
		}
		if err == nil && !strings.HasSuffix(operation.Line, "\n") && !strings.HasSuffix(operation.Line, "\r") {
			_, err = fmt.Fprintf(output, "\n\\ No newline at end of %s\n", noun)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func linePositions(operations []Operation) (int, int) {
	oldLine, newLine := 0, 0
	for _, operation := range operations {
		if operation.Kind != Add {
			oldLine++
		}
		if operation.Kind != Delete {
			newLine++
		}
	}
	return oldLine, newLine
}

func formatRange(start, count int) string {
	if count == 1 {
		return strconv.Itoa(start)
	}
	var buf [32]byte
	if count == 0 {
		b := strconv.AppendInt(buf[:0], int64(start-1), 10)
		b = append(b, ',', '0')
		return string(b)
	}
	b := strconv.AppendInt(buf[:0], int64(start), 10)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(count), 10)
	return string(b)
}

func CarryOrigins(oldData, newData []byte, oldOrigins []int, revision int, options Options) []int {
	result, _ := CarryOriginsContext(context.Background(), oldData, newData, oldOrigins, revision, options)
	return result
}

func CarryOriginsContext(ctx context.Context, oldData, newData []byte, oldOrigins []int, revision int, options Options) ([]int, error) {
	operations, err := operations(ctx, oldData, newData, options)
	if err != nil {
		return nil, err
	}
	result := make([]int, 0, len(operations))
	oldIndex := 0
	for _, operation := range operations {
		switch operation.Kind {
		case Equal:
			if oldIndex < len(oldOrigins) {
				result = append(result, oldOrigins[oldIndex])
			} else {
				result = append(result, revision)
			}
			oldIndex++
		case Delete:
			oldIndex++
		case Add:
			result = append(result, revision)
		}
	}
	return result, ctx.Err()
}
