package delta

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/otuschhoff/go-svn/internal/lz4"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// MaxWindowSize limits each uncompressed source or target view in bytes.
	MaxWindowSize             = 100 * 1024
	maxBytesPerInstruction    = 21
	maxInstructionSectionSize = MaxWindowSize * maxBytesPerInstruction
	// Apache svndiff.c allows SVN__MAX_ENCODED_UINT_LEN bytes for the original length.
	maxEncodedVarintLen       = 10
	svndiffHeaderPrefix       = "SVN"
	svndiffHeaderLen          = 4
	svndiffMaxVersion         = 2
	svndiffReaderBufSize      = 512
	maxInitialDecodedOps      = 1024
	svndiffOpKindShift        = 6
	svndiffInlineLengthMax    = 0x3f
	maxEagerSectionAlloc      = 64 << 10
	maxRetainedDecoderScratch = MaxWindowSize
)

// emptyZlibStream is an 8-byte valid empty zlib stream used to detach pooled
// readers from window byte slices before returning them to zlibReaderPool.
//
//nolint:gochecknoglobals // immutable zero-payload zlib stream for sync.Pool reset
var emptyZlibStream = []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01}

type pooledZlibReader struct {
	zr io.ReadCloser
	br bytes.Reader
}

//nolint:gochecknoglobals // process-wide sync.Pool reusing zlib decompressors across svndiff1 windows
var zlibReaderPool = sync.Pool{}

type svndiffInput interface {
	io.Reader
	io.ByteScanner
}

// Decoder reads and validates successive windows of an svndiff stream.
type Decoder struct {
	reader           svndiffInput
	version          byte
	lastSourceOffset int64
	lastSourceLength int
	instrRaw         []byte
	instrDecoded     []byte
}

func normalizeEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// NewDecoder reads the stream header and accepts svndiff versions 0, 1 and 2.
// Callers passing a *bytes.Reader, *bytes.Buffer, *strings.Reader, or
// *bufio.Reader avoid an extra bufio.Reader allocation.
func NewDecoder(input io.Reader) (*Decoder, error) {
	if input == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil svndiff input reader")
	}
	reader, ok := input.(svndiffInput)
	if !ok {
		reader = bufio.NewReaderSize(input, svndiffReaderBufSize)
	}
	var header [svndiffHeaderLen]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, svn.Wrap(svn.ErrSvndiffInvalidHeader, "", normalizeEOF(err))
	}
	if string(header[:len(svndiffHeaderPrefix)]) != svndiffHeaderPrefix || header[3] > svndiffMaxVersion {
		return nil, svn.NewError(svn.ErrSvndiffInvalidHeader, fmt.Sprintf("%q", header[:]))
	}
	return &Decoder{reader: reader, version: header[3]}, nil
}

// NewSvndiffReader opens an svndiff stream as a WindowReader.
func NewSvndiffReader(input io.Reader) (WindowReader, error) {
	return NewDecoder(input)
}

// Version returns the svndiff version from the stream header.
func (decoder *Decoder) Version() int {
	if decoder == nil {
		return 0
	}
	return int(decoder.version)
}

// NextWindow decodes one window or returns io.EOF at a clean window boundary.
func (decoder *Decoder) NextWindow() (*Window, error) {
	if decoder == nil || decoder.reader == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil svndiff decoder")
	}
	if _, err := decoder.reader.ReadByte(); errors.Is(err, io.EOF) {
		return nil, io.EOF
	} else if err != nil {
		return nil, err
	}
	if err := decoder.reader.UnreadByte(); err != nil {
		return nil, fmt.Errorf("unread svndiff window header byte: %w", err)
	}
	var header [5]uint64
	for index := range header {
		value, err := readVarint(decoder.reader)
		if err != nil {
			return nil, svn.Wrap(svn.ErrSvndiffUnexpectedEnd, "window header", normalizeEOF(err))
		}
		header[index] = value
	}
	if header[1] > MaxWindowSize || header[2] > MaxWindowSize || header[0] > uint64(math.MaxInt64)-header[1] || header[3] > maxInstructionSectionSize || header[4] > MaxWindowSize+maxEncodedVarintLen {
		return nil, svn.NewError(svn.ErrSvndiffCorruptWindow, "window sizes exceed limits")
	}
	sourceOffset := int64(header[0]) //nolint:gosec // bounded by math.MaxInt64 check above
	sourceLength := int(header[1])   //nolint:gosec // bounded by MaxWindowSize check above
	// Apache Subversion 1.15.0 subversion/libsvn_delta/svndiff.c:663-669 and
	// notes/svndiff: non-empty source views must advance monotonically in both
	// start and end offset, while sview_len == 0 windows (pure literals/target
	// copies) do not reference the source stream and may carry sview_offset == 0.
	if sourceLength > 0 {
		lastEnd := decoder.lastSourceOffset + int64(decoder.lastSourceLength)
		if sourceOffset < decoder.lastSourceOffset || sourceOffset+int64(sourceLength) < lastEnd {
			return nil, svn.NewError(
				svn.ErrSvndiffBackwardView,
				fmt.Sprintf(
					"source view [%d,%d) slides backward from [%d,%d)",
					sourceOffset,
					sourceOffset+int64(sourceLength),
					decoder.lastSourceOffset,
					lastEnd,
				),
			)
		}
	}

	instructions, nextRaw, nextDecoded, err := decodeSection(
		decoder.instrRaw,
		decoder.instrDecoded,
		decoder.reader,
		int(header[3]), //nolint:gosec // bounded by maxInstructionSectionSize check above
		decoder.version,
		maxInstructionSectionSize,
		false,
	)
	decoder.instrRaw = boundDecoderScratch(nextRaw)
	decoder.instrDecoded = boundDecoderScratch(nextDecoded)
	if err != nil {
		return nil, err
	}
	newData, _, _, err := decodeSection(
		nil,
		nil,
		decoder.reader,
		int(header[4]), //nolint:gosec // bounded by MaxWindowSize+maxEncodedVarintLen check above
		decoder.version,
		MaxWindowSize,
		true,
	)
	if err != nil {
		return nil, err
	}
	operations, err := decodeInstructions(instructions, len(newData))
	if err != nil {
		return nil, err
	}
	window := &Window{
		SourceOffset: sourceOffset,
		SourceLength: sourceLength,
		TargetLength: int(header[2]), //nolint:gosec // bounded by MaxWindowSize check above
		Ops:          operations,
		NewData:      newData,
	}
	if err := window.Validate(); err != nil {
		return nil, err
	}
	if sourceLength > 0 {
		decoder.lastSourceOffset = sourceOffset
		decoder.lastSourceLength = sourceLength
	}
	return window, nil
}

func boundDecoderScratch(buf []byte) []byte {
	if cap(buf) > maxRetainedDecoderScratch {
		return nil
	}
	return buf[:0]
}

// readEncodedSectionInto reads encodedLength bytes into dst, growing large
// untrusted sections (> maxEagerSectionAlloc) incrementally as bytes arrive so
// truncated headers claiming megabytes cannot trigger large upfront allocations.
func readEncodedSectionInto(dst []byte, reader io.Reader, encodedLength int) ([]byte, error) {
	if encodedLength < 0 {
		return nil, svn.NewError(svn.ErrSvndiffCorruptWindow, "negative section length")
	}
	if encodedLength == 0 {
		return dst[:0], nil
	}
	if encodedLength <= maxEagerSectionAlloc {
		if cap(dst) < encodedLength {
			dst = make([]byte, encodedLength)
		} else {
			dst = dst[:encodedLength]
		}
		if _, err := io.ReadFull(reader, dst); err != nil {
			return nil, svn.Wrap(svn.ErrSvndiffUnexpectedEnd, "section", normalizeEOF(err))
		}
		return dst, nil
	}
	buf := dst[:0]
	if cap(buf) < maxEagerSectionAlloc {
		buf = make([]byte, 0, maxEagerSectionAlloc)
	}
	for len(buf) < encodedLength {
		step := min(max(cap(buf)-len(buf), maxEagerSectionAlloc), encodedLength-len(buf))
		buf = slices.Grow(buf, step)
		chunk := buf[len(buf) : len(buf)+step]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return nil, svn.Wrap(svn.ErrSvndiffUnexpectedEnd, "section", normalizeEOF(err))
		}
		buf = buf[:len(buf)+step]
	}
	return buf, nil
}

func decodeSection(
	rawScratch []byte,
	outScratch []byte,
	reader io.Reader,
	encodedLength int,
	version byte,
	limit int,
	ownOutput bool,
) ([]byte, []byte, []byte, error) {
	encoded, err := readEncodedSectionInto(rawScratch, reader, encodedLength)
	if err != nil {
		return nil, rawScratch, outScratch, err
	}
	if version == 0 {
		if ownOutput && len(encoded) == 0 {
			return nil, nil, outScratch, nil
		}
		return encoded, encoded, outScratch, nil
	}
	position := 0
	originalLength, err := consumeVarint(encoded, &position)
	if err != nil || limit < 0 || originalLength > uint64(limit) {
		return nil, encoded, outScratch, svn.NewError(svn.ErrSvndiffInvalidCompressedData, "invalid original section size")
	}
	origLen := int(originalLength) //nolint:gosec // bounded by limit check above
	payload := encoded[position:]
	if len(payload) == origLen {
		if ownOutput && origLen == 0 {
			return nil, nil, outScratch, nil
		}
		return payload, encoded, outScratch, nil
	}
	if version == 2 {
		decoded, decErr := lz4.DecodeBlock(payload, origLen)
		if decErr != nil {
			return nil, encoded, outScratch, svn.Wrap(svn.ErrSvndiffInvalidCompressedData, "", decErr)
		}
		return decoded, encoded, outScratch, nil
	}
	decoded, err := decodeZlibPayloadInto(outScratch, payload, origLen, ownOutput)
	if err != nil {
		return nil, encoded, outScratch, err
	}
	if !ownOutput {
		outScratch = decoded
	}
	return decoded, encoded, outScratch, nil
}

func decodeZlibPayloadInto(dst, payload []byte, origLen int, ownOutput bool) ([]byte, error) {
	entry, err := acquireZlibReader(payload)
	if err != nil {
		return nil, svn.Wrap(svn.ErrSvndiffInvalidCompressedData, "", normalizeEOF(err))
	}
	var decoded []byte
	if ownOutput || cap(dst) < origLen {
		decoded = make([]byte, origLen)
	} else {
		decoded = dst[:origLen]
	}
	_, readErr := io.ReadFull(entry.zr, decoded)
	var extra [1]byte
	extraN, extraErr := entry.zr.Read(extra[:])
	closeErr := entry.zr.Close()
	trailing := entry.br.Len() != 0
	// Detach entry.br from payload before returning entry to sync.Pool so idle
	// pool entries never pin up to 100 KiB compressed window slices.
	entry.br.Reset(emptyZlibStream)
	if readErr == nil && closeErr == nil && !trailing && extraN == 0 && errors.Is(extraErr, io.EOF) {
		zlibReaderPool.Put(entry)
	}

	if readErr != nil {
		return nil, svn.Wrap(svn.ErrSvndiffInvalidCompressedData, "", normalizeEOF(readErr))
	}
	if extraN > 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
		if extraN > 0 {
			return nil, svn.NewError(svn.ErrSvndiffInvalidCompressedData, fmt.Sprintf("decoded section exceeds %d bytes", origLen))
		}
		return nil, svn.Wrap(svn.ErrSvndiffInvalidCompressedData, "", normalizeEOF(extraErr))
	}
	if closeErr != nil {
		return nil, svn.Wrap(svn.ErrSvndiffInvalidCompressedData, "", normalizeEOF(closeErr))
	}
	if trailing {
		return nil, svn.NewError(svn.ErrSvndiffInvalidCompressedData, "trailing compressed data")
	}
	return decoded, nil
}

func acquireZlibReader(payload []byte) (*pooledZlibReader, error) {
	if pooled, ok := zlibReaderPool.Get().(*pooledZlibReader); ok && pooled != nil {
		if resetter, ok := pooled.zr.(zlib.Resetter); ok {
			pooled.br.Reset(payload)
			if err := resetter.Reset(&pooled.br, nil); err != nil {
				pooled.br.Reset(emptyZlibStream)
				return nil, fmt.Errorf("reset zlib reader: %w", err)
			}
			return pooled, nil
		}
	}
	entry := &pooledZlibReader{}
	entry.br.Reset(payload)
	zr, err := zlib.NewReader(&entry.br)
	if err != nil {
		entry.br.Reset(emptyZlibStream)
		return nil, fmt.Errorf("open zlib reader: %w", err)
	}
	entry.zr = zr
	return entry, nil
}

func decodeInstructions(data []byte, newLength int) ([]Op, error) {
	operations := make([]Op, 0, min(len(data)/2+1, maxInitialDecodedOps))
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
	kind := OpKind(instruction >> svndiffOpKindShift)
	if kind > OpNew {
		return Op{}, invalidOps("invalid instruction selector")
	}
	length := uint64(instruction & svndiffInlineLengthMax)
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
