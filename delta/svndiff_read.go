package delta

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/otuschhoff/go-svn/internal/lz4"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	MaxWindowSize             = 100 * 1024
	maxInstructionSectionSize = MaxWindowSize * 21
	// Apache svndiff.c allows SVN__MAX_ENCODED_UINT_LEN bytes for the original length.
	maxEncodedVarintLen = 10
)

type Decoder struct {
	reader           *bufio.Reader
	version          byte
	lastSourceOffset int64
	started          bool
}

func normalizeEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func NewDecoder(input io.Reader) (*Decoder, error) {
	reader := bufio.NewReaderSize(input, 512)
	header := make([]byte, 4)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidHeader, normalizeEOF(err))
	}
	if !bytes.Equal(header[:3], []byte("SVN")) || header[3] > 2 {
		return nil, fmt.Errorf("%w: %q", svn.ErrSvndiffInvalidHeader, header)
	}
	return &Decoder{reader: reader, version: header[3]}, nil
}

func NewSvndiffReader(input io.Reader) (WindowReader, error) {
	return NewDecoder(input)
}

func (decoder *Decoder) Version() int { return int(decoder.version) }

func (decoder *Decoder) NextWindow() (*Window, error) {
	if _, err := decoder.reader.Peek(1); errors.Is(err, io.EOF) {
		return nil, io.EOF
	} else if err != nil {
		return nil, err
	}
	header := make([]uint64, 5)
	for index := range header {
		value, err := readVarint(decoder.reader)
		if err != nil {
			return nil, fmt.Errorf("%w: window header: %w", svn.ErrSvndiffUnexpectedEnd, normalizeEOF(err))
		}
		header[index] = value
	}
	if header[0] > math.MaxInt64 || header[1] > MaxWindowSize || header[2] > MaxWindowSize || header[3] > maxInstructionSectionSize || header[4] > MaxWindowSize+maxEncodedVarintLen {
		return nil, fmt.Errorf("%w: window sizes exceed limits", svn.ErrSvndiffCorruptWindow)
	}
	sourceOffset := int64(header[0])
	if decoder.started && sourceOffset < decoder.lastSourceOffset {
		return nil, fmt.Errorf("%w: source view moved from %d to %d", svn.ErrSvndiffBackwardView, decoder.lastSourceOffset, sourceOffset)
	}
	decoder.started = true
	decoder.lastSourceOffset = sourceOffset

	instructions, err := readSection(decoder.reader, int(header[3]), decoder.version, maxInstructionSectionSize)
	if err != nil {
		return nil, err
	}
	newData, err := readSection(decoder.reader, int(header[4]), decoder.version, MaxWindowSize)
	if err != nil {
		return nil, err
	}
	operations, err := decodeInstructions(instructions, len(newData))
	if err != nil {
		return nil, err
	}
	window := &Window{
		SourceOffset: sourceOffset,
		SourceLength: int(header[1]),
		TargetLength: int(header[2]),
		Ops:          operations,
		NewData:      newData,
	}
	if err := window.Validate(); err != nil {
		return nil, err
	}
	return window, nil
}

func readSection(reader io.Reader, encodedLength int, version byte, limit int) ([]byte, error) {
	encoded := make([]byte, encodedLength)
	if _, err := io.ReadFull(reader, encoded); err != nil {
		return nil, fmt.Errorf("%w: section: %w", svn.ErrSvndiffUnexpectedEnd, normalizeEOF(err))
	}
	if version == 0 {
		return encoded, nil
	}
	position := 0
	originalLength, err := consumeVarint(encoded, &position)
	if err != nil || originalLength > uint64(limit) {
		return nil, fmt.Errorf("%w: invalid original section size", svn.ErrSvndiffInvalidCompressedData)
	}
	payload := encoded[position:]
	if uint64(len(payload)) == originalLength {
		return payload, nil
	}
	if version == 2 {
		decoded, err := lz4.DecodeBlock(payload, int(originalLength))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, err)
		}
		return decoded, nil
	}
	payloadReader := bytes.NewReader(payload)
	zlibReader, err := zlib.NewReader(payloadReader)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(err))
	}
	decoded, readErr := io.ReadAll(io.LimitReader(zlibReader, int64(originalLength)+1))
	closeErr := zlibReader.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(readErr))
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(closeErr))
	}
	if payloadReader.Len() != 0 {
		return nil, fmt.Errorf("%w: trailing compressed data", svn.ErrSvndiffInvalidCompressedData)
	}
	if uint64(len(decoded)) != originalLength {
		return nil, fmt.Errorf("%w: decoded section has %d bytes, want %d", svn.ErrSvndiffInvalidCompressedData, len(decoded), originalLength)
	}
	return decoded, nil
}

func decodeInstructions(data []byte, newLength int) ([]Op, error) {
	operations := make([]Op, 0)
	position := 0
	newPosition := 0
	for position < len(data) {
		instruction := data[position]
		position++
		kind := OpKind(instruction >> 6)
		if kind > OpNew {
			return nil, invalidOps("invalid instruction selector")
		}
		length := uint64(instruction & 0x3f)
		var err error
		if length == 0 {
			length, err = consumeVarint(data, &position)
			if err != nil {
				return nil, invalidOps("cannot decode instruction length")
			}
		}
		if length == 0 || length > math.MaxInt {
			return nil, invalidOps("invalid instruction length")
		}
		offset := uint64(newPosition)
		if kind != OpNew {
			offset, err = consumeVarint(data, &position)
			if err != nil || offset > math.MaxInt {
				return nil, invalidOps("cannot decode instruction offset")
			}
		} else {
			newPosition += int(length)
		}
		operations = append(operations, Op{Kind: kind, Offset: int(offset), Length: int(length)})
	}
	if newPosition != newLength {
		return nil, invalidOps("instructions consume %d new bytes, section contains %d", newPosition, newLength)
	}
	return operations, nil
}
