// Package hashfile reads and writes Subversion length-prefixed property hashes
// (svn_hash_read2 / svn_hash_write2 in libsvn_subr/hash.c).
//
// # Wire Format and Incremental Streams
//
// Each complete hash consists of sorted "K <len>\n<key>\nV <len>\n<val>\n"
// pairs terminated by "END\n" (CRLF record terminators are also accepted on
// input). [ReadIncremental] additionally accepts "D <len>\n<key>\n" deletion
// records layered onto a deep copy of a base [svn.Props] map. When the caller
// passes a [*bufio.Reader] with at least 128 bytes of buffer capacity, [Read]
// and [ReadIncremental] consume directly from that reader without over-reading
// past "END\n" so back-to-back hash blocks on one stream remain aligned.
//
// # Defensive Bounds and Pooling
//
// Both [Read]/[ReadIncremental] and [Write] cap individual keys and values at
// 64 MiB. On decode, [Read] and [ReadIncremental] additionally cap record
// counts at 1,000,000 and aggregate payload bytes at 256 MiB per stream, and
// bound each header line to the active [*bufio.Reader] buffer size (128 bytes
// with the default internal pooled reader, or the caller-supplied buffer size
// when reusing a [*bufio.Reader] of at least 128 bytes); [Write] does not
// enforce the entry-count or aggregate-payload limits. Internal reader and
// writer buffers are pooled via [sync.Pool] and detached before return so
// caller streams are never retained.
package hashfile

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxRecordSize = 64 << 20
	// maxRecordHeaderBytes bounds a single "K <len>\r\n" header line via
	// bufio.Reader.ReadSlice so oversized headers fail with bufio.ErrBufferFull.
	maxRecordHeaderBytes = 128
	// maxHashRecords and maxHashBytes cap aggregate entries and payload bytes
	// per hashfile stream so corrupt or untrusted inputs cannot grow unboundedly.
	maxHashRecords = 1_000_000
	maxHashBytes   = 256 << 20

	minRecordHeaderLen = 3 // "<kind> <digit>"
	decimalBase        = 10
	stackKeySortSlots  = 16
	keyScratchBytes    = 128
	endRecordToken     = "END"
	endRecordLine      = "END\n"
)

//nolint:gochecknoglobals // immutable zero-length io.Reader used to detach pooled bufio.Reader references
var emptyReader = bytes.NewReader(nil)

//nolint:gochecknoglobals // process-wide sync.Pool for 128-byte hashfile header readers
var hashReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(emptyReader, maxRecordHeaderBytes) },
}

//nolint:gochecknoglobals // process-wide sync.Pool for hashfile buffered writers
var hashWriterPool = sync.Pool{
	New: func() any { return bufio.NewWriter(io.Discard) },
}

func isNilStream(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func acquireHashReader(r io.Reader) (*bufio.Reader, bool) {
	// Preserve caller stream position when r is already a sufficiently sized
	// *bufio.Reader (matching stdlib bufio.NewReaderSize, e.g. FSFS txn props
	// where incremental records immediately follow END\n on the same reader).
	if br, ok := r.(*bufio.Reader); ok && br != nil && br.Size() >= maxRecordHeaderBytes {
		return br, false
	}
	if br, ok := hashReaderPool.Get().(*bufio.Reader); ok && br != nil {
		br.Reset(r)
		return br, true
	}
	return bufio.NewReaderSize(r, maxRecordHeaderBytes), true
}

func releaseHashReader(br *bufio.Reader, pooled bool) {
	if !pooled || br == nil {
		return
	}
	br.Reset(emptyReader)
	hashReaderPool.Put(br)
}

func acquireHashWriter(w io.Writer) (*bufio.Writer, bool) {
	if bw, ok := w.(*bufio.Writer); ok && bw != nil {
		return bw, false
	}
	if bw, ok := hashWriterPool.Get().(*bufio.Writer); ok && bw != nil {
		bw.Reset(w)
		return bw, true
	}
	return bufio.NewWriter(w), true
}

func releaseHashWriter(bw *bufio.Writer, pooled bool) {
	if !pooled || bw == nil {
		return
	}
	bw.Reset(io.Discard)
	hashWriterPool.Put(bw)
}

// Read decodes a complete property hash terminated by END.
func Read(reader io.Reader) (svn.Props, error) {
	return read(reader, nil, false)
}

// ReadIncremental applies updates and deletions to a deep copy of base.
func ReadIncremental(reader io.Reader, base svn.Props) (svn.Props, error) {
	return read(reader, base, true)
}

// Write emits properties in key order followed by an END record.
func Write(writer io.Writer, properties svn.Props) error {
	if isNilStream(writer) {
		return svn.ErrIncorrectParams
	}
	buffered, pooled := acquireHashWriter(writer)
	defer releaseHashWriter(buffered, pooled)
	var keyStack [stackKeySortSlots]string
	keys := keyStack[:0]
	if len(properties) > len(keyStack) {
		keys = make([]string, 0, len(properties))
	}
	for key := range properties {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value := properties[key]
		if len(key) > maxRecordSize || len(value) > maxRecordSize {
			return malformed("record exceeds %d bytes", maxRecordSize)
		}
		if err := writeKeyRecord(buffered, key); err != nil {
			return err
		}
		if err := writeRecord(buffered, 'V', value); err != nil {
			return err
		}
	}
	if _, err := buffered.WriteString(endRecordLine); err != nil {
		return err
	}
	return buffered.Flush()
}

func read(reader io.Reader, base svn.Props, incremental bool) (svn.Props, error) {
	if isNilStream(reader) {
		return nil, svn.ErrIncorrectParams
	}
	properties := base.Clone()
	if properties == nil {
		properties = make(svn.Props)
	}
	buffered, pooled := acquireHashReader(reader)
	defer releaseHashReader(buffered, pooled)
	records := 0
	var totalBytes int64
	var keyScratch [keyScratchBytes]byte
	for {
		done, err := readEntry(buffered, properties, incremental, &records, &totalBytes, keyScratch[:])
		if err != nil {
			return nil, err
		}
		if done {
			return properties, nil
		}
	}
}

func internPropKey(raw []byte) string {
	switch string(raw) {
	case "svn:author":
		return "svn:author"
	case "svn:date":
		return "svn:date"
	case "svn:log":
		return "svn:log"
	case "svn:mergeinfo":
		return "svn:mergeinfo"
	case "svn:eol-style":
		return "svn:eol-style"
	case "svn:mime-type":
		return "svn:mime-type"
	case "svn:executable":
		return "svn:executable"
	case "svn:keywords":
		return "svn:keywords"
	case "svn:special":
		return "svn:special"
	case "svn:ignore":
		return "svn:ignore"
	case "svn:externals":
		return "svn:externals"
	case "svn:needs-lock":
		return "svn:needs-lock"
	default:
		return string(raw)
	}
}

func readEntry(buffered *bufio.Reader, properties svn.Props, incremental bool, records *int, totalBytes *int64, keyScratch []byte) (bool, error) {
	kind, payload, err := readRecord(buffered, maxHashBytes-*totalBytes, keyScratch)
	if err != nil {
		return false, err
	}
	if kind == 'E' {
		return true, nil
	}
	*records++
	*totalBytes += int64(len(payload))
	if *records > maxHashRecords || *totalBytes > maxHashBytes {
		return false, malformed("hashfile exceeds maximum size")
	}
	switch kind {
	case 'D':
		if !incremental {
			return false, malformed("delete record in non-incremental hash")
		}
		delete(properties, string(payload))
		return false, nil
	case 'K':
		key := internPropKey(payload)
		valueKind, value, valErr := readRecord(buffered, maxHashBytes-*totalBytes, nil)
		if valErr != nil {
			return false, valErr
		}
		if valueKind != 'V' {
			return false, malformed("key record is not followed by a value record")
		}
		*totalBytes += int64(len(value))
		if *totalBytes > maxHashBytes {
			return false, malformed("hashfile exceeds maximum size")
		}
		properties[key] = value
		return false, nil
	default:
		return false, malformed("unexpected record type %q", kind)
	}
}

func readRecord(reader *bufio.Reader, remainingBytes int64, keyScratch []byte) (byte, []byte, error) {
	header, err := reader.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return 0, nil, malformed("record header is too long")
		}
		if errors.Is(err, io.EOF) {
			return 0, nil, &svn.Error{Code: svn.ErrIncompleteData, Message: "hash file ended before END"}
		}
		return 0, nil, svn.Wrap(svn.ErrMalformedFile, "read hash record header", err)
	}
	header = bytes.TrimSuffix(header[:len(header)-1], []byte{'\r'})
	if string(header) == endRecordToken {
		return 'E', nil, nil
	}
	kind, length, err := parseRecordHeader(header)
	if err != nil {
		return 0, nil, err
	}
	if int64(length) > remainingBytes {
		return 0, nil, malformed("hashfile exceeds maximum size")
	}
	var payload []byte
	if (kind == 'K' || kind == 'D') && length <= len(keyScratch) {
		payload = keyScratch[:length]
	} else {
		payload = make([]byte, length)
	}
	if _, readFullErr := io.ReadFull(reader, payload); readFullErr != nil {
		return 0, nil, svn.Wrap(svn.ErrIncompleteData, "hash record data is truncated", readFullErr)
	}
	terminator, err := reader.ReadByte()
	if err != nil {
		return 0, nil, svn.Wrap(svn.ErrIncompleteData, "hash record terminator is missing", err)
	}
	if terminator == '\r' {
		terminator, err = reader.ReadByte()
		if err != nil {
			return 0, nil, svn.Wrap(svn.ErrIncompleteData, "hash record terminator is missing", err)
		}
	}
	if terminator != '\n' {
		return 0, nil, malformed("hash record is not newline terminated")
	}
	return kind, payload, nil
}

func parseRecordHeader(header []byte) (byte, int, error) {
	if len(header) < minRecordHeaderLen || header[1] != ' ' {
		return 0, 0, malformed("invalid record header %q", header)
	}
	kind := header[0]
	if kind != 'K' && kind != 'V' && kind != 'D' {
		return 0, 0, malformed("invalid record type %q", kind)
	}
	digits := header[2:]
	var length uint64
	for _, b := range digits {
		if b < '0' || b > '9' {
			return 0, 0, malformed("invalid record length %q", digits)
		}
		length = length*decimalBase + uint64(b-'0')
		if length > maxRecordSize {
			return 0, 0, malformed("invalid record length %q", digits)
		}
	}
	return kind, int(length), nil
}

func writeRecordHeader(writer *bufio.Writer, kind byte, length int) error {
	hdr := writer.AvailableBuffer()
	hdr = append(hdr, kind, ' ')
	hdr = strconv.AppendInt(hdr, int64(length), decimalBase)
	hdr = append(hdr, '\n')
	_, err := writer.Write(hdr)
	return err
}

func writeKeyRecord(writer *bufio.Writer, key string) error {
	if err := writeRecordHeader(writer, 'K', len(key)); err != nil {
		return err
	}
	if _, err := writer.WriteString(key); err != nil {
		return err
	}
	return writer.WriteByte('\n')
}

func writeRecord(writer *bufio.Writer, kind byte, value []byte) error {
	if err := writeRecordHeader(writer, kind, len(value)); err != nil {
		return err
	}
	if _, err := writer.Write(value); err != nil {
		return err
	}
	return writer.WriteByte('\n')
}

func malformed(format string, arguments ...any) error {
	return &svn.Error{Code: svn.ErrMalformedFile, Message: fmt.Sprintf(format, arguments...)}
}
