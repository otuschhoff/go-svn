package props

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

const translateBufSize = 32 << 10

var (
	eolCRBytes   = []byte{'\r'}       //nolint:gochecknoglobals // immutable EOL token
	eolCRLFBytes = []byte{'\r', '\n'} //nolint:gochecknoglobals // immutable EOL token
	eolLFBytes   = []byte{'\n'}       //nolint:gochecknoglobals // immutable EOL token
)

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
// An empty or whitespace-only spec returns nil without allocating.
func ParseKeywords(spec string, context KeywordContext) KeywordValues {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	return parseKeywords(spec, context, strconv.FormatInt(int64(context.Revision), 10))
}

// ParseModifiedKeywords uses the local author and revision marker for WC exports.
func ParseModifiedKeywords(spec string, context KeywordContext) KeywordValues {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	context.Author = "(local)"
	return parseKeywords(spec, context, strconv.FormatInt(int64(context.Revision), 10)+"M")
}

func parseKeywords(spec string, context KeywordContext, revision string) KeywordValues {
	values := make(KeywordValues)
	for field := range strings.FieldsSeq(spec) {
		name, format, custom := strings.Cut(field, "=")
		if custom {
			values[name] = expandKeywordFormat(format, context, revision)
			continue
		}
		addStandardKeywords(values, name, revision, context)
	}
	return values
}

// libsvn_subr/subst.c enables every spelling in a standard keyword family.
func addStandardKeywords(values KeywordValues, name, revision string, context KeywordContext) {
	switch {
	case strings.EqualFold(name, "Rev") || name == "Revision" || name == "LastChangedRevision":
		values["Rev"], values["Revision"], values["LastChangedRevision"] = revision, revision, revision
	case strings.EqualFold(name, "Date") || name == "LastChangedDate":
		date := expandKeywordFormat("%D", context, revision)
		values["Date"], values["LastChangedDate"] = date, date
	case strings.EqualFold(name, "Author") || name == "LastChangedBy":
		values["Author"], values["LastChangedBy"] = context.Author, context.Author
	case strings.EqualFold(name, "URL") || name == "HeadURL":
		values["URL"], values["HeadURL"] = context.URL, context.URL
	case strings.EqualFold(name, "Id"):
		values["Id"] = expandKeywordFormat("%b %r %d %a", context, revision)
	case strings.EqualFold(name, "Header"):
		values["Header"] = expandKeywordFormat("%u %r %d %a", context, revision)
	}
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
		wrote, spanErr := state.writePlainPrefix(buffered)
		if spanErr != nil {
			return spanErr
		}
		if wrote && buffered.Buffered() == 0 {
			continue
		}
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

func (state *translationState) writePlainPrefix(buffered *bufio.Reader) (bool, error) {
	if state.pendingCR || state.inKeyword {
		return false, nil
	}
	if buffered.Buffered() == 0 {
		if _, err := buffered.Peek(1); err != nil {
			return false, nil //nolint:nilerr // ReadByte handles EOF and read errors immediately after
		}
	}
	chunk, _ := buffered.Peek(buffered.Buffered())
	span := plainSpanLen(chunk, len(state.keywords) > 0)
	if span == 0 {
		return false, nil
	}
	if _, err := state.writer.Write(chunk[:span]); err != nil {
		return false, fmt.Errorf("write translated span: %w", err)
	}
	_, _ = buffered.Discard(span)
	return true, nil
}

func plainSpanLen(chunk []byte, hasKeywords bool) int {
	for i, b := range chunk {
		if b == '\r' || b == '\n' || (hasKeywords && b == '$') {
			return i
		}
	}
	return len(chunk)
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
		return "", svn.NewError(svn.ErrBadPropertyValue, "special file does not start with link marker")
	}
	return string(contents[len("link "):]), nil
}

type eolKind byte

const (
	eolNone eolKind = iota
	eolCR
	eolCRLF
	eolLF

	maxKeywordBytes     = 255
	maxKeywordNameBytes = 250
)

type translationState struct {
	writer    *bufio.Writer
	eol       []byte
	keywords  KeywordValues
	expand    bool
	repair    bool
	keyword   []byte
	inKeyword bool
	pendingCR bool
	seenEOL   eolKind
}

func (state *translationState) consume(value byte) error {
	if state.pendingCR {
		state.pendingCR = false
		if value == '\n' {
			return state.emitEOL(eolCRLF)
		}
		if err := state.emitEOL(eolCR); err != nil {
			return err
		}
	}
	if value == '\r' {
		state.pendingCR = true
		return nil
	}
	if value == '\n' {
		return state.emitEOL(eolLF)
	}
	return state.emitTextByte(value)
}

func (state *translationState) emitEOL(style eolKind) error {
	if state.eol != nil && state.seenEOL != eolNone && state.seenEOL != style && !state.repair {
		return svn.NewError(svn.ErrIOInconsistentEol, "mixed line endings")
	}
	state.seenEOL = style
	eol := state.eol
	if eol == nil {
		switch style {
		case eolCR:
			eol = eolCRBytes
		case eolCRLF:
			eol = eolCRLFBytes
		case eolNone, eolLF:
			eol = eolLFBytes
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
		if _, err := state.writer.Write(result); err != nil {
			return fmt.Errorf("write translated keyword: %w", err)
		}
		return nil
	}
	if len(state.keyword) > maxKeywordBytes || value == '\n' || value == '\r' {
		state.inKeyword = false
		_, err := state.writer.Write(state.keyword)
		state.keyword = state.keyword[:0]
		if err != nil {
			return fmt.Errorf("write unclosed keyword: %w", err)
		}
	}
	return nil
}

func (state *translationState) close() error {
	if state.pendingCR {
		if err := state.emitEOL(eolCR); err != nil {
			return err
		}
	}
	if state.inKeyword {
		if _, err := state.writer.Write(state.keyword); err != nil {
			return fmt.Errorf("write trailing keyword: %w", err)
		}
	}
	return nil
}

func translateKeyword(candidate []byte, values KeywordValues, expand bool) []byte {
	inside := string(candidate[1 : len(candidate)-1])
	name, field, colon := strings.Cut(inside, ":")
	value, enabled := values[name]
	if !enabled || len(name) > maxKeywordNameBytes || len(candidate) > maxKeywordBytes {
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
	return []byte("$" + name + ": " + value[:min(len(value), maxKeywordNameBytes-len(name))] + " $")
}

func canonicalEOL(style string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", "none":
		return nil, nil
	case "native":
		if runtime.GOOS == "windows" {
			return eolCRLFBytes, nil
		}
		return eolLFBytes, nil
	case "lf":
		return eolLFBytes, nil
	case "crlf":
		return eolCRLFBytes, nil
	case "cr":
		return eolCRBytes, nil
	default:
		return nil, svn.NewError(svn.ErrIOUnknownEol, fmt.Sprintf("%q", style))
	}
}

func expandKeywordFormat(format string, context KeywordContext, revision string) string {
	var result strings.Builder
	for index := 0; index < len(format); index++ {
		if format[index] == '%' && index+1 < len(format) {
			if replacement, ok := keywordFormatSpecifier(format[index+1], context, revision); ok {
				result.WriteString(replacement)
				index++
				continue
			}
		}
		result.WriteByte(format[index])
	}
	return result.String()
}

func keywordFormatSpecifier(code byte, context KeywordContext, revision string) (string, bool) {
	switch code {
	case 'a':
		return context.Author, true
	case 'b':
		return context.Basename, true
	case 'd':
		return formatKeywordDate(context.Date.UTC(), "2006-01-02 15:04:05Z"), true
	case 'D':
		return formatKeywordDate(context.Date.Local(), "2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)"), true
	case 'H':
		return expandKeywordFormat("%P %r %d %a", context, revision), true
	case 'I':
		return expandKeywordFormat("%b %r %d %a", context, revision), true
	case 'P':
		return context.Path, true
	case 'r':
		return revision, true
	case 'R':
		return context.RootURL, true
	case 'u':
		return context.URL, true
	case '_':
		return " ", true
	case '%':
		return "%", true
	default:
		return "", false
	}
}

func formatKeywordDate(value time.Time, layout string) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(layout)
}

// KeywordNames returns the enabled keyword spellings in sorted order.
func KeywordNames(values KeywordValues) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
