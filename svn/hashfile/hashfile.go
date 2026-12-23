// Package hashfile reads and writes Subversion length-prefixed property hashes.
package hashfile

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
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

func acquireHashReader(r io.Reader) (*bufio.Reader, bool) {
	// Preserve caller stream position when r is already a sufficiently sized
	// *bufio.Reader (matching stdlib bufio.NewReaderSize, e.g. FSFS txn props
	// where incremental records immediately follow END\n on the same reader).
	if br, ok := r.(*bufio.Reader); ok && br.Size() >= maxRecordHeaderBytes {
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
	if bw, ok := w.(*bufio.Writer); ok {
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
	buffered, pooled := acquireHashWriter(writer)
	defer releaseHashWriter(buffered, pooled)
	keys := make([]string, 0, len(properties))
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
	if _, err := buffered.WriteString("END\n"); err != nil {
		return err
	}
	return buffered.Flush()
}

func read(reader io.Reader, base svn.Props, incremental bool) (svn.Props, error) {
	properties := base.Clone()
	if properties == nil {
		properties = make(svn.Props)
	}
	buffered, pooled := acquireHashReader(reader)
	defer releaseHashReader(buffered, pooled)
	records := 0
	var totalBytes int64
	for {
		kind, payload, err := readRecord(buffered)
		if err != nil {
			return nil, err
		}
		if kind == 'E' {
			return properties, nil
		}
		records++
		totalBytes += int64(len(payload))
		if records > maxHashRecords || totalBytes > maxHashBytes {
			return nil, malformed("hashfile exceeds maximum size")
		}
		size, err := applyRecord(buffered, properties, kind, payload, incremental)
		if err != nil {
			return nil, err
		}
		totalBytes += int64(size)
		if totalBytes > maxHashBytes {
			return nil, malformed("hashfile exceeds maximum size")
		}
	}
}

// applyRecord stores or deletes one property and returns the size of its value.
func applyRecord(reader *bufio.Reader, properties svn.Props, kind byte, name []byte, incremental bool) (int, error) {
	switch kind {
	case 'D':
		if !incremental {
			return 0, malformed("delete record in non-incremental hash")
		}
		delete(properties, string(name))
		return 0, nil
	case 'K':
		value, err := readValue(reader)
		if err != nil {
			return 0, err
		}
		properties[string(name)] = value
		return len(value), nil
	default:
		return 0, malformed("unexpected record type %q", kind)
	}
}

// readValue reads the value record that must follow a key record.
func readValue(reader *bufio.Reader) ([]byte, error) {
	kind, value, err := readRecord(reader)
	if err != nil {
		return nil, err
	}
	if kind != 'V' {
		return nil, malformed("key record is not followed by a value record")
	}
	return value, nil
}

func readRecord(reader *bufio.Reader) (byte, []byte, error) {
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
	header = bytes.TrimSuffix(header, []byte{'\n'})
	header = bytes.TrimSuffix(header, []byte{'\r'})
	if string(header) == "END" {
		return 'E', nil, nil
	}
	kind, length, err := parseRecordHeader(header)
	if err != nil {
		return 0, nil, err
	}
	payload := make([]byte, length)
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
	if len(header) < 3 || header[1] != ' ' {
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
		length = length*10 + uint64(b-'0')
		if length > maxRecordSize {
			return 0, 0, malformed("invalid record length %q", digits)
		}
	}
	return kind, int(length), nil
}

func writeRecordHeader(writer *bufio.Writer, kind byte, length int) error {
	hdr := writer.AvailableBuffer()
	hdr = append(hdr, kind, ' ')
	hdr = strconv.AppendInt(hdr, int64(length), 10)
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
