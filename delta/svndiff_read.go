package delta

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/lz4"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// MaxWindowSize limits each uncompressed source or target view in bytes.
	MaxWindowSize             = 100 * 1024
	maxInstructionSectionSize = MaxWindowSize * 21
	// Apache svndiff.c allows SVN__MAX_ENCODED_UINT_LEN bytes for the original length.
	maxEncodedVarintLen = 10
)

//nolint:gochecknoglobals // process-wide sync.Pool reusing zlib decompressors across svndiff1 windows
var zlibReaderPool = sync.Pool{}

// Decoder reads and validates successive windows of an svndiff stream.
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

// NewDecoder reads the stream header and accepts svndiff versions 0, 1 and 2.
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

// NewSvndiffReader opens an svndiff stream as a WindowReader.
func NewSvndiffReader(input io.Reader) (WindowReader, error) {
	return NewDecoder(input)
}

// Version returns the svndiff version from the stream header.
func (decoder *Decoder) Version() int { return int(decoder.version) }

// NextWindow decodes one window or returns io.EOF at a clean window boundary.
func (decoder *Decoder) NextWindow() (*Window, error) {
	if _, err := decoder.reader.Peek(1); errors.Is(err, io.EOF) {
		return nil, io.EOF
	} else if err != nil {
		return nil, errctx.Wrap("peek svndiff window header", err)
	}
	var header [5]uint64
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
	sourceOffset := int64(header[0]) //nolint:gosec // bounded by math.MaxInt64 check above
	if decoder.started && sourceOffset < decoder.lastSourceOffset {
		return nil, fmt.Errorf("%w: source view moved from %d to %d", svn.ErrSvndiffBackwardView, decoder.lastSourceOffset, sourceOffset)
	}
	decoder.started = true
	decoder.lastSourceOffset = sourceOffset

	instructions, err := readSection(decoder.reader, int(header[3]), decoder.version, maxInstructionSectionSize) //nolint:gosec // bounded by maxInstructionSectionSize check above
	if err != nil {
		return nil, err
	}
	newData, err := readSection(decoder.reader, int(header[4]), decoder.version, MaxWindowSize) //nolint:gosec // bounded by MaxWindowSize+maxEncodedVarintLen check above
	if err != nil {
		return nil, err
	}
	operations, err := decodeInstructions(instructions, len(newData))
	if err != nil {
		return nil, err
	}
	window := &Window{
		SourceOffset: sourceOffset,
		SourceLength: int(header[1]), //nolint:gosec // bounded by MaxWindowSize check above
		TargetLength: int(header[2]), //nolint:gosec // bounded by MaxWindowSize check above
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
	if err != nil || limit < 0 || originalLength > uint64(limit) {
		return nil, fmt.Errorf("%w: invalid original section size", svn.ErrSvndiffInvalidCompressedData)
	}
	origLen := int(originalLength) //nolint:gosec // bounded by limit check above
	payload := encoded[position:]
	if len(payload) == origLen {
		return payload, nil
	}
	if version == 2 {
		decoded, err := lz4.DecodeBlock(payload, origLen)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, err)
		}
		return decoded, nil
	}
	return decodeZlibPayload(payload, origLen)
}

func decodeZlibPayload(payload []byte, origLen int) ([]byte, error) {
	payloadReader := bytes.NewReader(payload)
	zlibReader, err := acquireZlibReader(payloadReader)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(err))
	}
	decoded := make([]byte, origLen)
	_, readErr := io.ReadFull(zlibReader, decoded)
	var extra [1]byte
	extraN, extraErr := zlibReader.Read(extra[:])
	closeErr := zlibReader.Close()
	zlibReaderPool.Put(zlibReader)

	if readErr != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(readErr))
	}
	if extraN > 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
		if extraN > 0 {
			return nil, fmt.Errorf("%w: decoded section exceeds %d bytes", svn.ErrSvndiffInvalidCompressedData, origLen)
		}
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(extraErr))
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrSvndiffInvalidCompressedData, normalizeEOF(closeErr))
	}
	if payloadReader.Len() != 0 {
		return nil, fmt.Errorf("%w: trailing compressed data", svn.ErrSvndiffInvalidCompressedData)
	}
	return decoded, nil
}

func acquireZlibReader(r io.Reader) (io.ReadCloser, error) {
	if pooled, ok := zlibReaderPool.Get().(io.ReadCloser); ok && pooled != nil {
		if resetter, ok := pooled.(zlib.Resetter); ok {
			if err := resetter.Reset(r, nil); err != nil {
				zlibReaderPool.Put(pooled)
				return nil, fmt.Errorf("reset zlib reader: %w", err)
			}
			return pooled, nil
		}
	}
	zr, err := zlib.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("open zlib reader: %w", err)
	}
	return zr, nil
}

func decodeInstructions(data []byte, newLength int) ([]Op, error) {
	operations := make([]Op, 0, min(len(data)/2+1, 1024))
	position := 0
	newPosition := 0
	for position < len(data) {
		op, err := decodeInstruction(data, &position, newPosition)
		if err != nil {
			return nil, err
		}
		if op.Kind == OpNew {
			newPosition += op.Length
		}
		operations = append(operations, op)
	}
	if newPosition != newLength {
		return nil, invalidOps("instructions consume %d new bytes, section contains %d", newPosition, newLength)
	}
	return operations, nil
}

func decodeInstruction(data []byte, position *int, newPosition int) (Op, error) {
	instruction := data[*position]
	*position++
	kind := OpKind(instruction >> 6)
	if kind > OpNew {
		return Op{}, invalidOps("invalid instruction selector")
	}
	length := uint64(instruction & 0x3f)
	if length == 0 {
		var err error
		length, err = consumeVarint(data, position)
		if err != nil {
			return Op{}, invalidOps("cannot decode instruction length")
		}
	}
	if length == 0 || length > math.MaxInt {
		return Op{}, invalidOps("invalid instruction length")
	}
	op := Op{Kind: kind, Offset: newPosition, Length: int(length)}
	if kind != OpNew {
		offset, err := consumeVarint(data, position)
		if err != nil || offset > math.MaxInt {
			return Op{}, invalidOps("cannot decode instruction offset")
		}
		op.Offset = int(offset)
	}
	return op, nil
}
