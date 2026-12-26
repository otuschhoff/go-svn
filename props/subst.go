package props

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	translateBufSize    = 32 << 10
	keywordRevisionBase = 10
	localKeywordAuthor  = "(local)"
	modifiedRevSuffix   = "M"
	specialLinkPrefix   = "link "

	keywordFormatID          = "%b %r %d %a"
	keywordFormatHeader      = "%u %r %d %a"
	keywordFormatHeaderShort = "%P %r %d %a"

	// Fixed-width keyword fields have the form ": <width-bytes><' ' or '#'>":
	// 2 bytes for ": ", 1 byte for the trailing space/'#', and >= 1 byte of width.
	fixedWidthOverhead    = 3
	fixedWidthMinFieldLen = fixedWidthOverhead + 1
)

var (
	eolCRBytes             = []byte{'\r'}              //nolint:gochecknoglobals // immutable EOL token
	eolCRLFBytes           = []byte{'\r', '\n'}        //nolint:gochecknoglobals // immutable EOL token
	eolLFBytes             = []byte{'\n'}              //nolint:gochecknoglobals // immutable EOL token
	keywordColonBytes      = []byte{':'}               //nolint:gochecknoglobals // immutable keyword separator
	specialLinkPrefixBytes = []byte(specialLinkPrefix) //nolint:gochecknoglobals // immutable symlink prefix token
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
	return parseKeywords(spec, context, strconv.FormatInt(int64(context.Revision), keywordRevisionBase))
}

// ParseModifiedKeywords uses the local author and revision marker for WC exports.
func ParseModifiedKeywords(spec string, context KeywordContext) KeywordValues {
	if strings.TrimSpace(spec) == "" {
		return nil
	}
	context.Author = localKeywordAuthor
	return parseKeywords(spec, context, strconv.FormatInt(int64(context.Revision), keywordRevisionBase)+modifiedRevSuffix)
}

func parseKeywords(spec string, context KeywordContext, revision string) KeywordValues {
	values := make(KeywordValues)
	for field := range strings.FieldsSeq(spec) {
		name, format, custom := strings.Cut(field, "=")
		if custom {
			if name == "" {
				continue
			}
			values[name] = expandKeywordFormat(format, context, revision)
			continue
		}
		addStandardKeywords(values, name, revision, context)
	}
	return values
}

// libsvn_subr/subst.c:svn_subst_build_keywords3 matches all standard keyword
// spellings case-insensitively and enables every alias in the family.
func addStandardKeywords(values KeywordValues, name, revision string, context KeywordContext) {
	switch strings.ToLower(name) {
	case "rev", "revision", "lastchangedrevision":
		values["Rev"], values["Revision"], values["LastChangedRevision"] = revision, revision, revision
	case "date", "lastchangeddate":
		date := formatKeywordDate(context.Date.Local(), keywordLongDateLayout)
		values["Date"], values["LastChangedDate"] = date, date
	case "author", "lastchangedby":
		values["Author"], values["LastChangedBy"] = context.Author, context.Author
	case "url", "headurl":
		values["URL"], values["HeadURL"] = context.URL, context.URL
	case "id":
		values["Id"] = expandKeywordFormat(keywordFormatID, context, revision)
	case "header":
		values["Header"] = expandKeywordFormat(keywordFormatHeader, context, revision)
	}
}

// Translate copies text from reader to writer, converting line endings and expanding
// or contracting keywords. With a target EOL, repair allows mixed input line endings.
func Translate(reader io.Reader, writer io.Writer, eol string, keywords KeywordValues, expand, repair bool) error {
	if reader == nil || writer == nil {
		return svn.ErrIncorrectParams
	}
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

	state := translationState{writer: bw, eol: targetEOL, keywords: keywords, expand: expand, repair: repair}
	state.keyword = state.keywordBuf[:0]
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
	span := len(chunk)
	if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
		span = idx
	}
	if idx := bytes.IndexByte(chunk[:span], '\r'); idx >= 0 {
		span = idx
	}
	if hasKeywords {
		if idx := bytes.IndexByte(chunk[:span], '$'); idx >= 0 {
			span = idx
		}
	}
	return span
}

// DetranslateFile contracts keywords and uses LF for the native EOL style.
func DetranslateFile(reader io.Reader, writer io.Writer, eol string, keywords KeywordValues, repair bool) error {
	if strings.EqualFold(eol, eolStyleNative) {
		eol = eolStyleLF
	}
	return Translate(reader, writer, eol, keywords, false, repair)
}

// EncodeSpecial encodes a symlink target in Subversion repository format.
func EncodeSpecial(target string) []byte { return []byte(specialLinkPrefix + target) }

// DecodeSpecial extracts the target from a repository symlink representation.
func DecodeSpecial(contents []byte) (string, error) {
	target, ok := bytes.CutPrefix(contents, specialLinkPrefixBytes)
	if !ok {
		return "", svn.NewError(svn.ErrBadPropertyValue, "special file does not start with link marker")
	}
	return string(target), nil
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
	writer        *bufio.Writer
	eol           []byte
	keywords      KeywordValues
	expand        bool
	repair        bool
	keyword       []byte
	keywordBuf    [maxKeywordBytes + 2]byte
	keywordOutBuf [maxKeywordBytes + 2]byte
	inKeyword     bool
	pendingCR     bool
	seenEOL       eolKind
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
		return svn.NewError(svn.ErrIOInconsistentEol, "Inconsistent line ending style")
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
	if state.inKeyword {
		state.inKeyword = false
		if _, err := state.writer.Write(state.keyword); err != nil {
			return fmt.Errorf("write unclosed keyword: %w", err)
		}
		state.keyword = state.keyword[:0]
	}
	if _, err := state.writer.Write(eol); err != nil {
		return fmt.Errorf("write translated eol: %w", err)
	}
	return nil
}

func (state *translationState) emitTextByte(value byte) error {
	if !state.inKeyword {
		if value != '$' || len(state.keywords) == 0 {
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
		return state.finishKeyword()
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

func (state *translationState) finishKeyword() error {
	result, matched := translateKeywordInto(state.keywordOutBuf[:0], state.keyword, state.keywords, state.expand)
	if !matched {
		// Emit everything before the closing '$' and retain it as the start of
		// a potential next keyword (libsvn_subr/subst.c:translate_chunk), so
		// adjacent sequences like "$$Rev$" and "$foo$Rev$" still expand.
		if _, err := state.writer.Write(state.keyword[:len(state.keyword)-1]); err != nil {
			return fmt.Errorf("write unclosed keyword: %w", err)
		}
		state.keyword = append(state.keyword[:0], '$')
		return nil
	}
	state.inKeyword = false
	state.keyword = state.keyword[:0]
	if _, err := state.writer.Write(result); err != nil {
		return fmt.Errorf("write translated keyword: %w", err)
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

// translateKeywordInto formats an expanded or contracted Subversion keyword
// directly into dst (zero heap allocations when cap(dst) >= maxKeywordBytes),
// implementing libsvn_subr/subst.c:keyword_printf for standard and fixed-width
// ("$Name:: ... $") fields.
func translateKeywordInto(dst, candidate []byte, values KeywordValues, expand bool) ([]byte, bool) {
	if len(candidate) < 2 || len(candidate) > maxKeywordBytes {
		return candidate, false
	}
	inside := candidate[1 : len(candidate)-1]
	nameBytes, fieldBytes, colon := bytes.Cut(inside, keywordColonBytes)
	value, enabled := values[string(nameBytes)]
	if !enabled || len(nameBytes) > maxKeywordNameBytes {
		return candidate, false
	}
	if len(fieldBytes) >= fixedWidthMinFieldLen && fieldBytes[0] == ':' && fieldBytes[1] == ' ' &&
		(fieldBytes[len(fieldBytes)-1] == ' ' || fieldBytes[len(fieldBytes)-1] == '#') {
		width := len(fieldBytes) - fixedWidthOverhead
		if !expand {
			value = ""
		}
		dst = append(dst, '$')
		dst = append(dst, nameBytes...)
		dst = append(dst, ':', ':', ' ')
		if len(value) > width {
			dst = append(dst, value[:width]...)
			dst = append(dst, '#', '$')
			return dst, true
		}
		dst = append(dst, value...)
		for range width - len(value) + 1 {
			dst = append(dst, ' ')
		}
		dst = append(dst, '$')
		return dst, true
	}
	if colon && len(fieldBytes) > 0 && (fieldBytes[0] != ' ' || fieldBytes[len(fieldBytes)-1] != ' ') {
		return candidate, false
	}
	dst = append(dst, '$')
	dst = append(dst, nameBytes...)
	if !expand {
		return append(dst, '$'), true
	}
	dst = append(dst, ':', ' ')
	if value != "" {
		dst = append(dst, value[:min(len(value), maxKeywordNameBytes-len(nameBytes))]...)
		dst = append(dst, ' ')
	}
	return append(dst, '$'), true
}

func canonicalEOL(style string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "", eolStyleNone:
		return nil, nil
	case eolStyleNative:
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

const (
	keywordShortDateLayout = "2006-01-02 15:04:05Z"
	keywordLongDateLayout  = "2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)"
)

func keywordFormatSpecifier(code byte, context KeywordContext, revision string) (string, bool) {
	switch code {
	case 'a':
		return context.Author, true
	case 'b':
		return context.Basename, true
	case 'd':
		return formatKeywordDate(context.Date.UTC(), keywordShortDateLayout), true
	case 'D':
		return formatKeywordDate(context.Date.Local(), keywordLongDateLayout), true
	case 'H':
		return expandKeywordFormat(keywordFormatHeaderShort, context, revision), true
	case 'I':
		return expandKeywordFormat(keywordFormatID, context, revision), true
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
	return slices.Sorted(maps.Keys(values))
}
