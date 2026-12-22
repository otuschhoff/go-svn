// Package hashfile reads and writes Subversion length-prefixed property hashes.
package hashfile

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

const maxRecordSize = 64 << 20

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
	buffered := bufio.NewWriter(writer)
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := properties[key]
		if len(key) > maxRecordSize || len(value) > maxRecordSize {
			return malformed("record exceeds %d bytes", maxRecordSize)
		}
		if err := writeRecord(buffered, 'K', []byte(key)); err != nil {
			return err
		}
		if err := writeRecord(buffered, 'V', value); err != nil {
			return err
		}
	}
	if _, err := buffered.WriteString("END\n"); err != nil {
		return errctx.Wrap("write hash terminator", err)
	}
	return errctx.Wrap("flush hash file", buffered.Flush())
}

func read(reader io.Reader, base svn.Props, incremental bool) (svn.Props, error) {
	properties := base.Clone()
	if properties == nil {
		properties = make(svn.Props)
	}
	buffered := bufio.NewReaderSize(reader, 128)
	for {
		kind, payload, err := readRecord(buffered)
		if err != nil {
			return nil, err
		}
		switch kind {
		case 'E':
			return properties, nil
		case 'D':
			if !incremental {
				return nil, malformed("delete record in non-incremental hash")
			}
			delete(properties, string(payload))
		case 'K':
			valueKind, value, err := readRecord(buffered)
			if err != nil {
				return nil, err
			}
			if valueKind != 'V' {
				return nil, malformed("key record is not followed by a value record")
			}
			properties[string(payload)] = value
		default:
			return nil, malformed("unexpected record type %q", kind)
		}
	}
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
	lengthText := string(header[2:])
	if lengthText == "" || lengthText[0] == '+' || lengthText[0] == '-' {
		return 0, 0, malformed("invalid record length %q", lengthText)
	}
	length, err := strconv.ParseUint(lengthText, 10, 64)
	if err != nil || length > maxRecordSize {
		return 0, 0, malformed("invalid record length %q", lengthText)
	}
	return kind, int(length), nil
}

func writeRecord(writer *bufio.Writer, kind byte, value []byte) error {
	if _, err := fmt.Fprintf(writer, "%c %d\n", kind, len(value)); err != nil {
		return errctx.Wrap("write hash record header", err)
	}
	if _, err := writer.Write(value); err != nil {
		return errctx.Wrap("write hash record payload", err)
	}
	return errctx.Wrap("write hash record terminator", writer.WriteByte('\n'))
}

func malformed(format string, arguments ...any) error {
	return &svn.Error{Code: svn.ErrMalformedFile, Message: fmt.Sprintf(format, arguments...)}
}
