package props

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

const translateBufSize = 32 << 10

//nolint:gochecknoglobals // process-wide sync.Pool for keyword/EOL translation readers
var translateReaders = sync.Pool{
	New: func() any { return bufio.NewReaderSize(nil, translateBufSize) },
}

//nolint:gochecknoglobals // process-wide sync.Pool for keyword/EOL translation writers
var translateWriters = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, translateBufSize) },
}

// KeywordValues maps enabled keyword spellings to their expansion text.
type KeywordValues map[string]string

// KeywordContext supplies repository and last-change metadata for keyword expansion.
type KeywordContext struct {
	Author   string
	Basename string
	Date     time.Time
	Path     string
	Revision svn.Revnum
	RootURL  string
	URL      string
}

// ParseKeywords resolves standard aliases and custom formats in an svn:keywords value.
func ParseKeywords(spec string, context KeywordContext) KeywordValues {
	return parseKeywords(spec, context, fmt.Sprint(context.Revision))
}

// ParseModifiedKeywords uses the local author and revision marker for WC exports.
func ParseModifiedKeywords(spec string, context KeywordContext) KeywordValues {
	context.Author = "(local)"
	return parseKeywords(spec, context, fmt.Sprintf("%dM", context.Revision))
}

func parseKeywords(spec string, context KeywordContext, revision string) KeywordValues {
	values := make(KeywordValues)
	standard := map[string]string{
		"Rev": revision, "Revision": revision, "LastChangedRevision": revision,
		"Date": formatKeywordDate(context.Date), "LastChangedDate": formatKeywordDate(context.Date),
		"Author": context.Author, "LastChangedBy": context.Author,
		"URL": context.URL, "HeadURL": context.URL,
		"Id":     strings.TrimSpace(fmt.Sprintf("%s %s %s %s", context.Basename, revision, formatKeywordDate(context.Date), context.Author)),
		"Header": strings.TrimSpace(fmt.Sprintf("%s %s %s %s", context.URL, revision, formatKeywordDate(context.Date), context.Author)),
	}
	for _, field := range strings.Fields(spec) {
		name, format, custom := strings.Cut(field, "=")
		if custom {
			values[name] = expandKeywordFormat(format, context, revision)
			continue
		}
		// libsvn_subr/subst.c enables every spelling in a standard keyword family.
		for _, aliases := range [][]string{{"Rev", "Revision", "LastChangedRevision"}, {"Date", "LastChangedDate"}, {"Author", "LastChangedBy"}, {"URL", "HeadURL"}, {"Id"}, {"Header"}} {
			if !strings.EqualFold(name, aliases[0]) && !slices.Contains(aliases[1:], name) {
				continue
			}
			for _, alias := range aliases {
				values[alias] = standard[alias]
			}
			break
		}
	}
	return values
}

// Translate copies text from reader to writer, converting line endings and expanding
// or contracting keywords. With a target EOL, repair allows mixed input line endings.
func Translate(reader io.Reader, writer io.Writer, eol string, keywords KeywordValues, expand, repair bool) error {
	targetEOL, err := canonicalEOL(eol)
	if err != nil {
		return err
	}
	if targetEOL == nil && len(keywords) == 0 {
		if _, copyErr := io.Copy(writer, reader); copyErr != nil {
			return fmt.Errorf("copy untranslated stream: %w", copyErr)
		}
		return nil
	}
	buffered, ok := translateReaders.Get().(*bufio.Reader)
	if !ok || buffered == nil {
		buffered = bufio.NewReaderSize(reader, translateBufSize)
	} else {
		buffered.Reset(reader)
	}
	defer func() {
		buffered.Reset(nil)
		translateReaders.Put(buffered)
	}()

	bw, ok := translateWriters.Get().(*bufio.Writer)
	if !ok || bw == nil {
		bw = bufio.NewWriterSize(writer, translateBufSize)
	} else {
		bw.Reset(writer)
	}
	defer func() {
		bw.Reset(io.Discard)
		translateWriters.Put(bw)
	}()

	state := &translationState{writer: bw, eol: targetEOL, keywords: keywords, expand: expand, repair: repair}
	if err := state.translate(buffered); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush translation stream: %w", err)
	}
	return nil
}

func (state *translationState) translate(buffered *bufio.Reader) error {
	for {
		value, readErr := buffered.ReadByte()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read translation stream: %w", readErr)
		}
		if err := state.consume(value); err != nil {
			return err
		}
	}
	return state.close()
}

// DetranslateFile contracts keywords and uses LF for the native EOL style.
func DetranslateFile(reader io.Reader, writer io.Writer, eol string, keywords KeywordValues, repair bool) error {
	if strings.EqualFold(eol, "native") {
		eol = "LF"
	}
	return Translate(reader, writer, eol, keywords, false, repair)
}

// EncodeSpecial encodes a symlink target in Subversion repository format.
func EncodeSpecial(target string) []byte { return []byte("link " + target) }

// DecodeSpecial extracts the target from a repository symlink representation.
func DecodeSpecial(contents []byte) (string, error) {
	if !bytes.HasPrefix(contents, []byte("link ")) {
		return "", fmt.Errorf("%w: special file does not start with link marker", svn.ErrBadPropertyValue)
	}
	return string(contents[len("link "):]), nil
}

type translationState struct {
	writer    *bufio.Writer
	eol       []byte
	keywords  KeywordValues
	expand    bool
	repair    bool
	keyword   []byte
	inKeyword bool
	pendingCR bool
	seenEOL   byte
}

func (state *translationState) consume(value byte) error {
	if state.pendingCR {
		state.pendingCR = false
		if value == '\n' {
			return state.emitEOL(2)
		}
		if err := state.emitEOL(1); err != nil {
			return err
		}
	}
	if value == '\r' {
		state.pendingCR = true
		return nil
	}
	if value == '\n' {
		return state.emitEOL(3)
	}
	return state.emitTextByte(value)
}

func (state *translationState) emitEOL(style byte) error {
	if state.eol != nil && state.seenEOL != 0 && state.seenEOL != style && !state.repair {
		return fmt.Errorf("%w: mixed line endings", svn.ErrIOInconsistentEol)
	}
	state.seenEOL = style
	eol := state.eol
	if eol == nil {
		switch style {
		case 1:
			eol = []byte{'\r'}
		case 2:
			eol = []byte{'\r', '\n'}
		default:
			eol = []byte{'\n'}
		}
	}
	for _, value := range eol {
		if err := state.emitTextByte(value); err != nil {
			return err
		}
	}
	return nil
}

func (state *translationState) emitTextByte(value byte) error {
	if !state.inKeyword {
		if value != '$' {
			if err := state.writer.WriteByte(value); err != nil {
				return fmt.Errorf("write translated byte: %w", err)
			}
			return nil
		}
		state.inKeyword = true
		state.keyword = append(state.keyword[:0], value)
		return nil
	}
	state.keyword = append(state.keyword, value)
	if value == '$' && len(state.keyword) > 1 {
		result := translateKeyword(state.keyword, state.keywords, state.expand)
		state.inKeyword = false
		state.keyword = state.keyword[:0]
		if err := writeAll(state.writer, result); err != nil {
			return fmt.Errorf("write translated keyword: %w", err)
		}
		return nil
	}
	if len(state.keyword) > 255 || value == '\n' || value == '\r' {
		state.inKeyword = false
		err := writeAll(state.writer, state.keyword)
		state.keyword = state.keyword[:0]
		if err != nil {
			return fmt.Errorf("write unclosed keyword: %w", err)
		}
	}
	return nil
}

func (state *translationState) close() error {
	if state.pendingCR {
		if err := state.emitEOL(1); err != nil {
			return err
		}
	}
	if state.inKeyword {
		if err := writeAll(state.writer, state.keyword); err != nil {
			return fmt.Errorf("write trailing keyword: %w", err)
		}
	}
	return nil
}

func translateKeyword(candidate []byte, values KeywordValues, expand bool) []byte {
	inside := string(candidate[1 : len(candidate)-1])
	name, field, colon := strings.Cut(inside, ":")
	value, enabled := values[name]
	if !enabled || len(name) > 250 || len(candidate) > 255 {
		return candidate
	}
	if strings.HasPrefix(field, ": ") && len(field) >= 4 && (strings.HasSuffix(field, " ") || strings.HasSuffix(field, "#")) {
		width := len(field) - 3
		if !expand {
			value = ""
		}
		if len(value) > width {
			return []byte("$" + name + ":: " + value[:width] + "#$")
		}
		return []byte("$" + name + ":: " + value + strings.Repeat(" ", width-len(value)+1) + "$")
	}
	if colon && field != "" && (!strings.HasPrefix(field, " ") || !strings.HasSuffix(field, " ")) {
		return candidate
	}
	if !expand {
		return []byte("$" + name + "$")
	}
	if value == "" {
		return []byte("$" + name + ": $")
	}
	return []byte("$" + name + ": " + value[:min(len(value), 250-len(name))] + " $")
}

func canonicalEOL(style string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", "none":
		return nil, nil
	case "native":
		if runtime.GOOS == "windows" {
			return []byte("\r\n"), nil
		}
		return []byte("\n"), nil
	case "lf":
		return []byte("\n"), nil
	case "crlf":
		return []byte("\r\n"), nil
	case "cr":
		return []byte("\r"), nil
	default:
		return nil, fmt.Errorf("%w: %q", svn.ErrIOUnknownEol, style)
	}
}

func expandKeywordFormat(format string, context KeywordContext, revision string) string {
	values := map[byte]string{
		'a': context.Author, 'b': context.Basename, 'd': formatKeywordDate(context.Date), 'D': context.Date.UTC().Format(time.RFC3339),
		'P': context.Path, 'r': revision, 'R': context.RootURL, 'u': context.URL, '_': " ", '%': "%",
	}
	var result strings.Builder
	for index := 0; index < len(format); index++ {
		if format[index] == '%' && index+1 < len(format) {
			if replacement, ok := values[format[index+1]]; ok {
				result.WriteString(replacement)
				index++
				continue
			}
		}
		result.WriteByte(format[index])
	}
	return result.String()
}

func formatKeywordDate(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format("2006-01-02 15:04:05 +0000 (Mon, 02 Jan 2006)")
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

// KeywordNames returns the enabled keyword spellings in sorted order.
func KeywordNames(values KeywordValues) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
