package delta

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/otuschhoff/go-svn/internal/lz4"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// CompressionLevelNone disables secondary zlib compression in svndiff1
	// streams (Apache Subversion 1.15.0 SVN_DELTA_COMPRESSION_LEVEL_NONE).
	CompressionLevelNone = 0
	// CompressionLevelDefault is Subversion's standard svndiff1 zlib level
	// (Apache Subversion 1.15.0 SVN_DELTA_COMPRESSION_LEVEL_DEFAULT).
	CompressionLevelDefault = 5
	// CompressionLevelMax is the maximum svndiff1 zlib compression level
	// (Apache Subversion 1.15.0 SVN_DELTA_COMPRESSION_LEVEL_MAX).
	CompressionLevelMax = 9

	minZlibCompressSize      = 512
	initialPooledZlibBufCap  = 16 << 10
	maxPooledZlibBufCap      = MaxWindowSize * 2
	maxRetainedEncoderBufCap = MaxWindowSize * 3
	zlibLevelCount           = zlib.BestCompression - zlib.HuffmanOnly + 1
	svndiffWindowHeaderCap   = 5 * maxEncodedVarintLen
)

var errSvndiffEncoderClosed = errors.New("svndiff encoder is closed")

//nolint:gochecknoglobals // process-wide sync.Pools for reusable zlib writers by compression level
var zlibWriterPools [zlibLevelCount]sync.Pool

//nolint:gochecknoglobals // process-wide sync.Pool for temporary svndiff1 compression buffers
var zlibBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, initialPooledZlibBufCap))
	},
}

// Encoder writes delta windows to an svndiff stream, reusing per-stream
// scratch buffers across windows and coalescing each window into a single
// Write call so framed transports (e.g. ra_svn textdelta-chunk) avoid
// 3-4x wire frames and socket writes per window.
type Encoder struct {
	writer       io.Writer
	version      byte
	compression  int
	wroteHeader  bool
	closed       bool
	instructions []byte
	encodedInstr []byte
	encodedNew   []byte
	windowBuf    []byte
}

// NewEncoder writes the svndiff header for version 0, 1 or 2 and uses
// the default zlib compression level for version 1.
func NewEncoder(output io.Writer, version int) (*Encoder, error) {
	if output == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil svndiff output writer")
	}
	if version < 0 || version > svndiffMaxVersion {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unsupported svndiff version %d", version))
	}
	header := [svndiffHeaderLen]byte{svndiffHeaderPrefix[0], svndiffHeaderPrefix[1], svndiffHeaderPrefix[2], byte(version)}
	if _, err := output.Write(header[:]); err != nil {
		return nil, fmt.Errorf("write svndiff header: %w", err)
	}
	return &Encoder{writer: output, version: byte(version), compression: zlib.DefaultCompression, wroteHeader: true}, nil
}

// NewSvndiffWriter creates a window handler with the requested compression
// level. Initialization failures are reported by Window and Close, and the
// 4-byte stream header is coalesced into the first window write (or Close).
func NewSvndiffWriter(output io.Writer, version int, compression int) WindowHandler {
	encoder, err := newDeferredEncoder(output, version, compression)
	if err != nil {
		return &errorWindowHandler{err: err}
	}
	return encoder
}

func newDeferredEncoder(output io.Writer, version, compression int) (*Encoder, error) {
	if output == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil svndiff output writer")
	}
	if version < 0 || version > svndiffMaxVersion {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unsupported svndiff version %d", version))
	}
	if compression < zlib.HuffmanOnly || compression > zlib.BestCompression {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid compression level %d", compression))
	}
	return &Encoder{writer: output, version: byte(version), compression: compression}, nil
}

type errorWindowHandler struct{ err error }

func (handler *errorWindowHandler) Window(*Window) error { return handler.err }
func (handler *errorWindowHandler) Close() error         { return handler.err }

// WriteWindow validates and encodes a single window.
func (encoder *Encoder) WriteWindow(window Window) error {
	if encoder == nil || encoder.writer == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil svndiff encoder")
	}
	if encoder.closed {
		return errSvndiffEncoderClosed
	}
	if err := window.Validate(); err != nil {
		return err
	}
	if err := validateSvndiffNewOps(window); err != nil {
		return err
	}
	encoder.instructions = appendInstructions(encoder.instructions[:0], window.Ops)
	instructions := encoder.instructions
	newData := window.NewData
	switch encoder.version {
	case 1:
		var err error
		encoder.encodedInstr, err = appendZlibSection(encoder.encodedInstr[:0], instructions, encoder.compression)
		if err != nil {
			return err
		}
		encoder.encodedNew, err = appendZlibSection(encoder.encodedNew[:0], newData, encoder.compression)
		if err != nil {
			return err
		}
		instructions, newData = encoder.encodedInstr, encoder.encodedNew
	case 2:
		encoder.encodedInstr = appendLZ4Section(encoder.encodedInstr[:0], instructions)
		encoder.encodedNew = appendLZ4Section(encoder.encodedNew[:0], newData)
		instructions, newData = encoder.encodedInstr, encoder.encodedNew
	}
	var headerBuf [svndiffWindowHeaderCap]byte
	header := headerBuf[:0]
	header = appendVarint(header, uint64(window.SourceOffset)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(window.SourceLength)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(window.TargetLength)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(len(instructions)))
	header = appendVarint(header, uint64(len(newData)))

	prefixLen := 0
	if !encoder.wroteHeader {
		prefixLen = svndiffHeaderLen
	}
	frame := slices.Grow(encoder.windowBuf[:0], prefixLen+len(header)+len(instructions)+len(newData))
	if !encoder.wroteHeader {
		frame = append(frame, svndiffHeaderPrefix...)
		frame = append(frame, encoder.version)
		encoder.wroteHeader = true
	}
	frame = append(frame, header...)
	frame = append(frame, instructions...)
	frame = append(frame, newData...)
	encoder.windowBuf = frame
	_, writeErr := encoder.writer.Write(frame)
	encoder.trimScratchBuffers()
	if writeErr != nil {
		return fmt.Errorf("write svndiff window: %w", writeErr)
	}
	return nil
}

// validateSvndiffNewOps enforces the svndiff wire requirement (notes/svndiff,
// svn_delta.h:198-200) that OpNew instructions consume NewData contiguously in
// ascending order with no gaps, overlaps, or trailing unused bytes.
func validateSvndiffNewOps(window Window) error {
	expectedOffset := 0
	for index, op := range window.Ops {
		if op.Kind != OpNew {
			continue
		}
		if op.Offset != expectedOffset {
			return svn.NewError(
				svn.ErrSvndiffInvalidOps,
				fmt.Sprintf("new-data operation %d offset is %d, want %d", index, op.Offset, expectedOffset),
			)
		}
		expectedOffset += op.Length
	}
	if expectedOffset != len(window.NewData) {
		return svn.NewError(
			svn.ErrSvndiffInvalidOps,
			fmt.Sprintf("instructions consume %d new bytes, window has %d", expectedOffset, len(window.NewData)),
		)
	}
	return nil
}

func (encoder *Encoder) trimScratchBuffers() {
	if cap(encoder.instructions) > maxRetainedEncoderBufCap {
		encoder.instructions = nil
	}
	if cap(encoder.encodedInstr) > maxRetainedEncoderBufCap {
		encoder.encodedInstr = nil
	}
	if cap(encoder.encodedNew) > maxRetainedEncoderBufCap {
		encoder.encodedNew = nil
	}
	if cap(encoder.windowBuf) > maxRetainedEncoderBufCap {
		encoder.windowBuf = nil
	}
}

// Window writes a window or closes the encoder if window is nil.
func (encoder *Encoder) Window(window *Window) error {
	if window == nil {
		return encoder.Close()
	}
	return encoder.WriteWindow(*window)
}

func appendLZ4Section(dst, data []byte) []byte {
	compressed := lz4.EncodeBlock(data)
	payload := data
	if len(compressed) < len(data) {
		payload = compressed
	}
	dst = slices.Grow(dst[:0], maxEncodedVarintLen+len(payload))
	dst = appendVarint(dst, uint64(len(data)))
	return append(dst, payload...)
}

// Close stops further writes and flushes output if it supports Flush.
// It does not close the underlying writer.
func (encoder *Encoder) Close() error {
	if encoder == nil || encoder.writer == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil svndiff encoder")
	}
	if encoder.closed {
		return nil
	}
	encoder.closed = true
	encoder.instructions, encoder.encodedInstr, encoder.encodedNew, encoder.windowBuf = nil, nil, nil, nil
	if !encoder.wroteHeader {
		encoder.wroteHeader = true
		if _, err := encoder.writer.Write([]byte{svndiffHeaderPrefix[0], svndiffHeaderPrefix[1], svndiffHeaderPrefix[2], encoder.version}); err != nil {
			return fmt.Errorf("write svndiff header: %w", err)
		}
	}
	if closer, ok := encoder.writer.(interface{ Flush() error }); ok {
		if err := closer.Flush(); err != nil {
			return fmt.Errorf("flush svndiff output: %w", err)
		}
	}
	return nil
}

func appendInstructions(dst []byte, operations []Op) []byte {
	encoded := slices.Grow(dst[:0], len(operations)*2)
	for _, operation := range operations {
		first := byte(operation.Kind) << svndiffOpKindShift
		if operation.Length >= 0 && operation.Length <= svndiffInlineLengthMax {
			encoded = append(encoded, first|byte(operation.Length))
		} else {
			encoded = append(encoded, first)
			encoded = appendVarint(encoded, uint64(max(0, operation.Length)))
		}
		if operation.Kind != OpNew {
			encoded = appendVarint(encoded, uint64(max(0, operation.Offset)))
		}
	}
	return encoded
}

func appendZlibSection(dst, data []byte, compression int) ([]byte, error) {
	if compression < zlib.HuffmanOnly || compression > zlib.BestCompression {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid compression level %d", compression))
	}
	// Apache Subversion 1.15.0 subversion/libsvn_subr/compress_zlib.c:78:
	// skip zlib setup and framing both below MIN_COMPRESS_SIZE (512) and when
	// compression is disabled (SVN_DELTA_COMPRESSION_LEVEL_NONE == 0), where
	// stored DEFLATE blocks would always exceed len(data).
	if len(data) < minZlibCompressSize || compression == CompressionLevelNone {
		dst = slices.Grow(dst[:0], maxEncodedVarintLen+len(data))
		dst = appendVarint(dst, uint64(len(data)))
		return append(dst, data...), nil
	}
	compressed, ok := zlibBufferPool.Get().(*bytes.Buffer)
	if !ok || compressed == nil {
		compressed = bytes.NewBuffer(make([]byte, 0, len(data)))
	}
	compressed.Reset()
	defer func() {
		if compressed.Cap() <= maxPooledZlibBufCap {
			compressed.Reset()
			zlibBufferPool.Put(compressed)
		}
	}()

	poolIdx := compression - zlib.HuffmanOnly
	var writer *zlib.Writer
	if pooled, ok := zlibWriterPools[poolIdx].Get().(*zlib.Writer); ok && pooled != nil {
		writer = pooled
		writer.Reset(compressed)
	} else {
		var err error
		writer, err = zlib.NewWriterLevel(compressed, compression)
		if err != nil {
			return nil, fmt.Errorf("create zlib writer: %w", err)
		}
	}
	defer func() {
		writer.Reset(io.Discard)
		zlibWriterPools[poolIdx].Put(writer)
	}()

	if _, err := writer.Write(data); err != nil {
		return nil, fmt.Errorf("compress svndiff section: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("finish compressed svndiff section: %w", err)
	}
	payload := data
	if compressed.Len() < len(data) {
		payload = compressed.Bytes()
	}
	dst = slices.Grow(dst[:0], maxEncodedVarintLen+len(payload))
	dst = appendVarint(dst, uint64(len(data)))
	return append(dst, payload...), nil
}
