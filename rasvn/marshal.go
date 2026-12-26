package rasvn

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

// Wire limits for string bytes and nesting depth, including the outermost item.
const (
	MaxStringLength      = 64 << 20
	MaxNestingDepth      = 64
	maxWordLength        = 31
	maxUint64Digits      = 20
	decimalBase          = 10
	stringReadChunkBytes = 1 << 20
)

// ItemKind identifies the representation of a wire item.
type ItemKind uint8

// The ra_svn protocol distinguishes numbers, bare words, byte strings and lists.
const (
	NumberKind ItemKind = iota
	WordKind
	StringKind
	ListKind
)

// Item holds a single wire value in the field indicated by Kind.
type Item struct {
	Kind   ItemKind
	Number uint64
	Word   string
	String []byte
	List   []Item
}

// Number constructs a protocol number item.
func Number(value uint64) Item { return Item{Kind: NumberKind, Number: value} }

// Word constructs a protocol word item.
func Word(value string) Item { return Item{Kind: WordKind, Word: value} }

// String constructs a protocol string item.
func String(value []byte) Item {
	if value == nil {
		value = []byte{}
	}
	return Item{Kind: StringKind, String: value}
}

// List constructs a protocol list item.
func List(values ...Item) Item { return Item{Kind: ListKind, List: values} }

func parseItemRevnum(item Item) (svn.Revnum, error) {
	if item.Kind != NumberKind {
		return svn.InvalidRevnum, malformed("expected revision number")
	}
	num := item.Number
	if num > math.MaxInt64 {
		return svn.InvalidRevnum, malformed("revision number %d exceeds maximum", num)
	}
	return svn.Revnum(num), nil
}

func parseItemInt64(item Item) (int64, error) {
	if item.Kind != NumberKind {
		return 0, malformed("expected integer")
	}
	num := item.Number
	if num > math.MaxInt64 {
		return 0, malformed("integer %d exceeds maximum", num)
	}
	return int64(num), nil
}

// Decoder reads successive items from a buffered ra_svn stream.
type Decoder struct {
	reader               *bufio.Reader
	limited              *io.LimitedReader
	limit                int64
	itemsLeft, bytesLeft int
}

// Reader is the protocol reader name for Decoder.
type Reader = Decoder

// NewReader creates a reader with the standard item limits.
func NewReader(reader io.Reader) *Reader { return NewDecoder(reader) }

// NewDecoder buffers reader for decoding successive items.
func NewDecoder(reader io.Reader) *Decoder {
	return &Decoder{reader: bufio.NewReader(reader)}
}

// NewLimitedReader bounds the wire bytes per item, including nested lists.
func NewLimitedReader(r io.Reader, limit int64) *Reader {
	if limit <= 0 {
		return NewReader(r)
	}
	lr := &io.LimitedReader{R: r}
	return &Decoder{reader: bufio.NewReader(lr), limited: lr, limit: limit}
}

// Decode reads one item and returns io.EOF at a clean end of stream.
func (decoder *Decoder) Decode() (Item, error) {
	return decoder.DecodeLimited(-1, -1)
}

func (decoder *Decoder) resetLimit() {
	if decoder.limited != nil {
		decoder.limited.N = decoder.limit - int64(decoder.reader.Buffered())
	}
}

func (decoder *Decoder) mapLimitEOF(err error) error {
	if decoder.limited != nil && decoder.limited.N == 0 && errors.Is(err, io.EOF) {
		return svn.ErrRASvnRequestSize
	}
	return err
}

// DecodeLimited bounds the total item count (including lists) and aggregate
// string payload of one Decode. Negative limits disable the respective budget.
func (decoder *Decoder) DecodeLimited(items, stringBytes int) (Item, error) {
	if decoder == nil || decoder.reader == nil {
		return Item{}, svn.ErrIncorrectParams
	}
	decoder.resetLimit()
	decoder.itemsLeft, decoder.bytesLeft = items, stringBytes
	first, err := decoder.readNonWhitespace()
	var item Item
	if err == nil {
		item, err = decoder.decode(first, 0)
	}
	// A LimitedReader synthesizes EOF at its boundary, even mid-token.
	if err = decoder.mapLimitEOF(err); err != nil {
		return Item{}, err
	}
	return item, nil
}

// decodeResponse reads a ( status ( payload... ) ) command response, arming
// failureItems/failureBytes limits as soon as a non-success status is seen so
// a peer cannot pack millions of tiny failure tuples into the byte budget.
func (decoder *Decoder) decodeResponse(failureItems, failureBytes int) (_ string, _ []Item, resultErr error) {
	if decoder == nil || decoder.reader == nil {
		return "", nil, svn.ErrIncorrectParams
	}
	decoder.resetLimit()
	defer func() {
		decoder.itemsLeft, decoder.bytesLeft = -1, -1
		resultErr = decoder.mapLimitEOF(resultErr)
	}()
	decoder.itemsLeft, decoder.bytesLeft = -1, -1

	first, err := decoder.readNonWhitespace()
	if err != nil {
		return "", nil, err
	}
	if first != '(' {
		return "", nil, malformed("invalid command response")
	}
	return decoder.decodeResponseBody(failureItems, failureBytes)
}

// decodeResponseOrDone reads either the bare word "done" or a
// ( status ( payload... ) ) response tuple, applying failureItems/failureBytes
// only to non-success payloads so large success replies keep the wire limit.
func (decoder *Decoder) decodeResponseOrDone(failureItems, failureBytes int) (_ string, _ []Item, _ bool, resultErr error) {
	if decoder == nil || decoder.reader == nil {
		return "", nil, false, svn.ErrIncorrectParams
	}
	decoder.resetLimit()
	defer func() {
		decoder.itemsLeft, decoder.bytesLeft = -1, -1
		resultErr = decoder.mapLimitEOF(resultErr)
	}()
	decoder.itemsLeft, decoder.bytesLeft = -1, -1

	first, err := decoder.readNonWhitespace()
	if err != nil {
		return "", nil, false, err
	}
	if isAlpha(first) {
		word, wordErr := decoder.decodeWord(first)
		if wordErr != nil {
			return "", nil, false, wordErr
		}
		if word.Word != "done" {
			return "", nil, false, malformed("invalid command response")
		}
		return "", nil, true, nil
	}
	if first != '(' {
		return "", nil, false, malformed("invalid command response")
	}
	status, payload, err := decoder.decodeResponseBody(failureItems, failureBytes)
	return status, payload, false, err
}

func (decoder *Decoder) decodeResponseBody(failureItems, failureBytes int) (string, []Item, error) {
	statusFirst, err := decoder.readNonWhitespace()
	if err != nil {
		return "", nil, malformedCause(err, "unterminated list")
	}
	if !isAlpha(statusFirst) {
		return "", nil, malformed("invalid command response")
	}
	statusItem, err := decoder.decodeWord(statusFirst)
	if err != nil {
		return "", nil, err
	}
	if statusItem.Word != wireStatusSuccess {
		decoder.itemsLeft, decoder.bytesLeft = failureItems, failureBytes
	}
	payloadFirst, err := decoder.readNonWhitespace()
	if err != nil {
		return "", nil, malformedCause(err, "unterminated list")
	}
	if payloadFirst != '(' {
		return "", nil, malformed("invalid command response")
	}
	payloadItem, err := decoder.decode(payloadFirst, 1)
	if err != nil {
		return "", nil, err
	}
	end, err := decoder.readNonWhitespace()
	if err != nil {
		return "", nil, malformedCause(err, "unterminated list")
	}
	if end != ')' {
		return "", nil, malformed("invalid command response")
	}
	if err = decoder.requireWhitespace(); err != nil {
		return "", nil, err
	}
	return statusItem.Word, payloadItem.List, nil
}

func (decoder *Decoder) decode(first byte, depth int) (Item, error) {
	if decoder.itemsLeft == 0 {
		return Item{}, malformed("too many items")
	}
	if decoder.itemsLeft > 0 {
		decoder.itemsLeft--
	}
	if depth >= MaxNestingDepth {
		return Item{}, malformed("items are nested too deeply")
	}
	switch {
	case first >= '0' && first <= '9':
		return decoder.decodeNumberOrString(first)
	case isAlpha(first):
		return decoder.decodeWord(first)
	case first == '(':
		return decoder.decodeList(depth)
	default:
		return Item{}, malformed("unexpected byte %q", first)
	}
}

func (decoder *Decoder) decodeNumberOrString(first byte) (Item, error) {
	number := uint64(first - '0')
	digits := 1
	for {
		value, err := decoder.reader.ReadByte()
		if err != nil {
			return Item{}, malformedCause(err, "unterminated number")
		}
		if value >= '0' && value <= '9' {
			digit := uint64(value - '0')
			if digits == maxUint64Digits || number > (math.MaxUint64-digit)/10 {
				return Item{}, malformed("number is larger than maximum")
			}
			number = number*10 + digit
			digits++
			continue
		}
		if value == ':' {
			return decoder.decodeString(number)
		}
		if !isWhitespace(value) {
			return Item{}, malformed("number is not followed by whitespace")
		}
		return Number(number), nil
	}
}

func (decoder *Decoder) decodeString(number uint64) (Item, error) {
	// Guard against signed-to-unsigned wrap when Buffered() exceeds limit.
	if decoder.limited != nil {
		remaining := decoder.limited.N + int64(decoder.reader.Buffered())
		if remaining < 0 || number > uint64(remaining) {
			return Item{}, svn.ErrRASvnRequestSize
		}
	}
	if number > MaxStringLength {
		return Item{}, malformed("string length %d exceeds limit %d", number, MaxStringLength)
	}
	length := int(number)
	if decoder.bytesLeft >= 0 {
		if length > decoder.bytesLeft {
			return Item{}, malformed("string payload exceeds limit")
		}
		decoder.bytesLeft -= length
	}
	// marshal.c: read_string grows only as payload arrives.
	data := make([]byte, 0, min(length, stringReadChunkBytes))
	for len(data) < length {
		start := len(data)
		step := min(length-start, stringReadChunkBytes)
		data = slices.Grow(data, step)[:start+step]
		if _, err := io.ReadFull(decoder.reader, data[start:]); err != nil {
			return Item{}, malformedCause(err, "short string")
		}
	}
	if err := decoder.requireWhitespace(); err != nil {
		return Item{}, err
	}
	return String(data), nil
}

func (decoder *Decoder) decodeWord(first byte) (Item, error) {
	var buf [maxWordLength]byte
	buf[0] = first
	length := 1
	for {
		value, err := decoder.reader.ReadByte()
		if err != nil {
			return Item{}, malformedCause(err, "unterminated word")
		}
		if isAlpha(value) || value >= '0' && value <= '9' || value == '-' {
			if length == maxWordLength {
				return Item{}, malformed("word is too long")
			}
			buf[length] = value
			length++
			continue
		}
		if !isWhitespace(value) {
			return Item{}, malformed("word is not followed by whitespace")
		}
		return Word(string(buf[:length])), nil
	}
}

func (decoder *Decoder) decodeList(depth int) (Item, error) {
	values := make([]Item, 0)
	for {
		first, err := decoder.readNonWhitespace()
		if err != nil {
			return Item{}, malformedCause(err, "unterminated list")
		}
		if first == ')' {
			if err = decoder.requireWhitespace(); err != nil {
				return Item{}, err
			}
			return List(values...), nil
		}
		value, err := decoder.decode(first, depth+1)
		if err != nil {
			return Item{}, err
		}
		values = append(values, value)
	}
}

func (decoder *Decoder) readNonWhitespace() (byte, error) {
	for {
		value, err := decoder.reader.ReadByte()
		if err != nil {
			return 0, err
		}
		if !isWhitespace(value) {
			return value, nil
		}
	}
}

func (decoder *Decoder) requireWhitespace() error {
	value, err := decoder.reader.ReadByte()
	if err != nil {
		return malformedCause(err, "item has no trailing whitespace")
	}
	if !isWhitespace(value) {
		return malformed("item has no trailing whitespace")
	}
	return nil
}

// Encoder buffers ra_svn items until Flush or the buffer fills.
type Encoder struct {
	dst    io.Writer
	writer *bufio.Writer
}

// Writer is the protocol writer name for Encoder.
type Writer = Encoder

// NewWriter creates a buffered protocol writer.
func NewWriter(writer io.Writer) *Writer { return NewEncoder(writer) }

// NewEncoder prepares writer to receive encoded items.
func NewEncoder(writer io.Writer) *Encoder {
	if isNilInterface(writer) {
		return &Encoder{}
	}
	return &Encoder{dst: writer, writer: bufio.NewWriter(writer)}
}

// scrubBuffer zeroes the entire buffered staging area, including any unflushed
// bytes left behind by a failed write or Flush.
func (encoder *Encoder) scrubBuffer() {
	if encoder == nil || encoder.writer == nil {
		return
	}
	if encoder.writer.Buffered() > 0 {
		dst := encoder.dst
		if dst == nil {
			dst = io.Discard
		}
		encoder.writer.Reset(dst)
	}
	buf := encoder.writer.AvailableBuffer()
	clear(buf[:cap(buf)])
}

// Encode writes one item with its trailing separator, without flushing.
func (encoder *Encoder) Encode(item Item) error {
	if encoder == nil || encoder.writer == nil {
		return svn.ErrIncorrectParams
	}
	return encoder.encode(item, 0)
}

// Flush sends all buffered items to the underlying writer.
func (encoder *Encoder) Flush() error {
	if encoder == nil || encoder.writer == nil {
		return svn.ErrIncorrectParams
	}
	return encoder.writer.Flush()
}

func (encoder *Encoder) write(item Item) error {
	if err := encoder.Encode(item); err != nil {
		return err
	}
	return encoder.Flush()
}

// WriteTuple encodes values as a list. A leading ! suppresses the outer list.
func (encoder *Encoder) WriteTuple(pattern string, values ...any) error {
	if encoder == nil || encoder.writer == nil {
		return svn.ErrIncorrectParams
	}
	items, wrapped, err := buildTuple(pattern, values)
	if err != nil {
		return err
	}
	if wrapped {
		return encoder.Encode(List(items...))
	}
	for _, item := range items {
		if err := encoder.Encode(item); err != nil {
			return err
		}
	}
	return nil
}

func (encoder *Encoder) encode(item Item, depth int) error {
	if depth >= MaxNestingDepth {
		return malformed("items are nested too deeply")
	}
	switch item.Kind {
	case NumberKind:
		buf := strconv.AppendUint(encoder.writer.AvailableBuffer(), item.Number, decimalBase)
		buf = append(buf, ' ')
		if _, err := encoder.writer.Write(buf); err != nil {
			return fmt.Errorf("encode rasvn number: %w", err)
		}
		return nil
	case WordKind:
		if !validWord(item.Word) {
			return malformed("invalid word %q", item.Word)
		}
		if _, err := encoder.writer.WriteString(item.Word); err != nil {
			return fmt.Errorf("encode rasvn word: %w", err)
		}
		if err := encoder.writer.WriteByte(' '); err != nil {
			return fmt.Errorf("encode rasvn word terminator: %w", err)
		}
		return nil
	case StringKind:
		return encoder.encodeString(item.String)
	case ListKind:
		return encoder.encodeList(item.List, depth)
	default:
		return malformed("unknown item kind %d", item.Kind)
	}
}

func (encoder *Encoder) encodeString(data []byte) error {
	if len(data) > MaxStringLength {
		return malformed("string length %d exceeds limit %d", len(data), MaxStringLength)
	}
	prefix := strconv.AppendInt(encoder.writer.AvailableBuffer(), int64(len(data)), decimalBase)
	prefix = append(prefix, ':')
	if _, err := encoder.writer.Write(prefix); err != nil {
		return fmt.Errorf("encode rasvn string prefix: %w", err)
	}
	if _, err := encoder.writer.Write(data); err != nil {
		return fmt.Errorf("encode rasvn string payload: %w", err)
	}
	if err := encoder.writer.WriteByte(' '); err != nil {
		return fmt.Errorf("encode rasvn string terminator: %w", err)
	}
	return nil
}

func (encoder *Encoder) encodeList(items []Item, depth int) error {
	if _, err := encoder.writer.WriteString("( "); err != nil {
		return fmt.Errorf("encode rasvn list start: %w", err)
	}
	for _, value := range items {
		if err := encoder.encode(value, depth+1); err != nil {
			return err
		}
	}
	if _, err := encoder.writer.WriteString(") "); err != nil {
		return fmt.Errorf("encode rasvn list end: %w", err)
	}
	return nil
}

func validWord(word string) bool {
	if len(word) == 0 || len(word) > maxWordLength || !isAlpha(word[0]) {
		return false
	}
	for index := 1; index < len(word); index++ {
		value := word[index]
		if !isAlpha(value) && (value < '0' || value > '9') && value != '-' {
			return false
		}
	}
	return true
}

func isAlpha(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func isWhitespace(value byte) bool { return value == ' ' || value == '\n' }

func malformed(format string, args ...any) error {
	return &ProtocolError{Message: fmt.Sprintf(format, args...)}
}

func malformedCause(cause error, message string) error {
	return &ProtocolError{Message: message, Cause: cause}
}

// UnspecifiedNumber represents a missing optional numeric tuple field.
const UnspecifiedNumber = ^uint64(0)

// TriState distinguishes an omitted tuple boolean from false.
type TriState int8

// The three possible states of an optional boolean.
const (
	TriStateUnknown TriState = iota
	TriStateFalse
	TriStateTrue
)

// ParseTuple fills destinations from items. Parentheses delimit sublists and ? marks optional fields.
func ParseTuple(items []Item, pattern string, values ...any) error {
	cursor := tupleCursor{pattern: strings.TrimPrefix(pattern, "!"), values: values}
	if err := cursor.parse(items, false); err != nil {
		return err
	}
	if cursor.index != len(values) {
		return malformed("tuple pattern consumed %d of %d destinations", cursor.index, len(values))
	}
	return nil
}

type tupleCursor struct {
	pattern string
	values  []any
	index   int
}

// next consumes the next code and reports the end of the current group.
func (cursor *tupleCursor) next(nested bool) (byte, bool, error) {
	if len(cursor.pattern) == 0 {
		if nested {
			return 0, true, malformed("unterminated tuple group")
		}
		return 0, true, nil
	}
	code := cursor.pattern[0]
	cursor.pattern = cursor.pattern[1:]
	switch code {
	case ')':
		if !nested {
			return 0, true, malformed("unmatched tuple close")
		}
		return code, true, nil
	case '!':
		if len(cursor.pattern) != 0 {
			return 0, true, malformed("invalid ! in tuple pattern")
		}
		return code, true, nil
	}
	return code, false, nil
}

func (cursor *tupleCursor) parse(items []Item, nested bool) error {
	index := 0
	optional := false
	for {
		code, done, err := cursor.next(nested)
		if done {
			return err
		}
		if code == '?' {
			optional = true
			continue
		}
		switch {
		case index < len(items):
			err = cursor.parseItem(items[index], code, index)
			index++
			optional = optional && code != '('
		case optional:
			err = cursor.setMissing(code)
		default:
			return malformed("tuple ended before required %c item", code)
		}
		if err != nil {
			return err
		}
	}
}

func (cursor *tupleCursor) parseItem(item Item, code byte, index int) error {
	if code == '(' {
		if item.Kind != ListKind {
			return malformed("tuple item %d is not a list", index)
		}
		return cursor.parse(item.List, true)
	}
	if cursor.index >= len(cursor.values) {
		return malformed("missing destination for tuple item %c", code)
	}
	destination := cursor.values[cursor.index]
	cursor.index++
	if isNilTupleDest(destination) {
		return malformed("nil destination for tuple item %c", code)
	}
	return assignTupleValue(item, code, destination)
}

func assignTupleValue(item Item, code byte, destination any) error {
	switch code {
	case 'c', 's':
		return assignTupleString(item, code, destination)
	case 'w':
		if item.Kind != WordKind {
			return malformed("tuple item is not a word")
		}
		return setTupleValue(code, destination, item.Word)
	case 'r':
		if item.Kind != NumberKind || item.Number > math.MaxInt64 {
			return malformed("tuple item is not a valid revision")
		}
		return setTupleValue(code, destination, svn.Revnum(item.Number))
	case 'n':
		if item.Kind != NumberKind {
			return malformed("tuple item is not a number")
		}
		return setTupleValue(code, destination, item.Number)
	case 'b', 'B', '3':
		return assignTupleBool(item, code, destination)
	case 'l':
		if item.Kind != ListKind {
			return malformed("tuple item is not a list")
		}
		return setTupleValue(code, destination, item.List)
	default:
		return malformed("unknown tuple pattern %c", code)
	}
}

func setTupleValue[T any](code byte, destination any, value T) error {
	pointer, ok := destination.(*T)
	if !ok {
		return malformed("destination for %c is %T", code, destination)
	}
	*pointer = value
	return nil
}

func assignTupleString(item Item, code byte, destination any) error {
	if item.Kind != StringKind {
		return malformed("tuple item is not a string")
	}
	if code == 'c' {
		pointer, ok := destination.(*string)
		if !ok {
			return malformed("destination for c is %T", destination)
		}
		*pointer = string(item.String)
		return nil
	}
	pointer, ok := destination.(*[]byte)
	if !ok {
		return malformed("destination for s is %T", destination)
	}
	// Preserve non-nil []byte{} for present 0-length wire strings so callers can
	// distinguish an empty value from an omitted ?s optional string (nil).
	if *pointer == nil {
		*pointer = []byte{}
	}
	*pointer = append((*pointer)[:0], item.String...)
	return nil
}

func assignTupleBool(item Item, code byte, destination any) error {
	if item.Kind != WordKind || item.Word != "true" && item.Word != "false" {
		return malformed("tuple item is not a boolean")
	}
	value := item.Word == "true"
	switch code {
	case 'b':
		return setTupleValue(code, destination, value)
	case 'B':
		var n uint64
		if value {
			n = 1
		}
		return setTupleValue(code, destination, n)
	default:
		state := TriStateFalse
		if value {
			state = TriStateTrue
		}
		return setTupleValue(code, destination, state)
	}
}

func (cursor *tupleCursor) setMissing(code byte) error {
	if code == '(' {
		depth := 1
		for len(cursor.pattern) > 0 && depth > 0 {
			nestedCode := cursor.pattern[0]
			cursor.pattern = cursor.pattern[1:]
			switch nestedCode {
			case '(':
				depth++
			case ')':
				depth--
			case '?':
				continue
			case '!':
				return malformed("invalid ! in tuple pattern")
			default:
				if err := cursor.setMissingValue(nestedCode); err != nil {
					return err
				}
			}
		}
		if depth > 0 {
			return malformed("unterminated tuple group")
		}
		return nil
	}
	return cursor.setMissingValue(code)
}

func (cursor *tupleCursor) setMissingValue(code byte) error {
	if cursor.index >= len(cursor.values) {
		return malformed("missing destination for optional tuple item %c", code)
	}
	destination := cursor.values[cursor.index]
	cursor.index++
	if isNilTupleDest(destination) {
		return malformed("nil destination for optional tuple item %c", code)
	}
	switch pointer := destination.(type) {
	case *string:
		*pointer = ""
	case *[]byte:
		*pointer = nil
	case *svn.Revnum:
		*pointer = svn.InvalidRevnum
	case *uint64:
		*pointer = UnspecifiedNumber
	case *bool:
		*pointer = false
	case *TriState:
		*pointer = TriStateUnknown
	case *[]Item:
		*pointer = nil
	default:
		return malformed("unsupported optional destination %T", destination)
	}
	return nil
}

// isNilTupleDest detects both untyped nil and typed-nil pointer destinations
// before ParseTuple dereferences them.
func isNilTupleDest(destination any) bool {
	switch p := destination.(type) {
	case nil:
		return true
	case *string:
		return p == nil
	case *[]byte:
		return p == nil
	case *svn.Revnum:
		return p == nil
	case *uint64:
		return p == nil
	case *bool:
		return p == nil
	case *TriState:
		return p == nil
	case *[]Item:
		return p == nil
	default:
		return false
	}
}

func buildTuple(pattern string, values []any) ([]Item, bool, error) {
	pattern, unwrapped := strings.CutPrefix(pattern, "!")
	cursor := tupleCursor{pattern: pattern, values: values}
	items, _, err := cursor.build(false)
	if err != nil {
		return nil, false, err
	}
	if cursor.index != len(values) {
		return nil, false, malformed("tuple pattern consumed %d of %d values", cursor.index, len(values))
	}
	return items, !unwrapped, nil
}

func (cursor *tupleCursor) build(nested bool) ([]Item, bool, error) {
	var items []Item
	optional := false
	for {
		code, done, err := cursor.next(nested)
		if done {
			return items, code != '!', err
		}
		if code == '?' {
			optional = true
			continue
		}
		item, present, err := cursor.buildItem(code, optional)
		if err != nil {
			return nil, false, err
		}
		if present {
			items = append(items, item)
		}
		optional = optional && code != '('
	}
}

func (cursor *tupleCursor) buildItem(code byte, optional bool) (Item, bool, error) {
	if code == '(' {
		items, present, err := cursor.build(true)
		return List(items...), present || !optional, err
	}
	if cursor.index >= len(cursor.values) {
		return Item{}, false, malformed("missing value for tuple item %c", code)
	}
	value := cursor.values[cursor.index]
	cursor.index++
	item, present, err := tupleItem(code, value)
	if err == nil && !present && !optional {
		return Item{}, false, malformed("required tuple item %c is absent", code)
	}
	return item, present, err
}

func tupleItem(code byte, value any) (Item, bool, error) {
	switch code {
	case 'c':
		return optionalTupleItem(code, value, func(s string) Item { return String([]byte(s)) })
	case 's':
		return optionalTupleItem(code, value, String)
	case 'l':
		return optionalTupleItem(code, value, func(items []Item) Item { return List(items...) })
	case 'w':
		if word, ok := value.(string); ok {
			return Word(word), true, nil
		}
	case 'r':
		if revision, ok := value.(svn.Revnum); ok {
			if revision == svn.InvalidRevnum {
				return Item{}, false, nil
			}
			if revision < 0 {
				return Item{}, false, malformed("negative revision %d", revision)
			}
			return Number(uint64(revision)), true, nil
		}
	case 'n':
		if number, ok := value.(uint64); ok {
			return Number(number), true, nil
		}
	case 'b':
		if boolean, ok := value.(bool); ok {
			return Word(boolWord(boolean)), true, nil
		}
	}
	return Item{}, false, malformed("value %T does not match tuple pattern %c", value, code)
}

func optionalTupleItem[T any](code byte, value any, encode func(T) Item) (Item, bool, error) {
	switch v := value.(type) {
	case *T:
		if v == nil {
			return Item{}, false, nil
		}
		return encode(*v), true, nil
	case T:
		return encode(v), true, nil
	default:
		return Item{}, false, malformed("value %T does not match tuple pattern %c", value, code)
	}
}

// ProtocolError reports malformed ra_svn data and retains the underlying read error.
type ProtocolError struct {
	Message string
	Cause   error
}

func (err *ProtocolError) Error() string {
	if err == nil {
		return "ra_svn: malformed data"
	}
	if err.Cause == nil {
		return "ra_svn: " + err.Message
	}
	return "ra_svn: " + err.Message + ": " + err.Cause.Error()
}

func (err *ProtocolError) Unwrap() error {
	if err == nil {
		return errCodeMalformed
	}
	if err.Cause != nil {
		return errors.Join(err.Cause, errCodeMalformed)
	}
	return errCodeMalformed
}
