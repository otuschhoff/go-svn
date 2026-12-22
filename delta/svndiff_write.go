package delta

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/otuschhoff/go-svn/internal/lz4"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minZlibCompressSize = 512
	maxPooledZlibBufCap = MaxWindowSize * 2
	zlibLevelCount      = zlib.BestCompression - zlib.HuffmanOnly + 1
)

var errSvndiffEncoderClosed = errors.New("svndiff encoder is closed")

//nolint:gochecknoglobals // process-wide sync.Pools for reusable zlib writers by compression level
var zlibWriterPools [zlibLevelCount]sync.Pool

//nolint:gochecknoglobals // process-wide sync.Pool for temporary svndiff1 compression buffers
var zlibBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 16<<10))
	},
}

// Encoder writes delta windows to an svndiff stream.
type Encoder struct {
	writer      io.Writer
	version     byte
	compression int
	closed      bool
}

// NewEncoder writes the svndiff header for version 0, 1 or 2 and uses
// the default zlib compression level for version 1.
func NewEncoder(output io.Writer, version int) (*Encoder, error) {
	if version < 0 || version > 2 {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("unsupported svndiff version %d", version))
	}
	if _, err := output.Write([]byte{'S', 'V', 'N', byte(version)}); err != nil {
		return nil, fmt.Errorf("write svndiff header: %w", err)
	}
	return &Encoder{writer: output, version: byte(version), compression: zlib.DefaultCompression}, nil
}

// NewSvndiffWriter creates a window handler with the requested compression
// level. Initialization failures are reported by Window and Close.
func NewSvndiffWriter(output io.Writer, version int, compression int) WindowHandler {
	encoder, err := newEncoder(output, version, compression)
	if err != nil {
		return &errorWindowHandler{err: err}
	}
	return encoder
}

func newEncoder(output io.Writer, version, compression int) (*Encoder, error) {
	if compression < zlib.HuffmanOnly || compression > zlib.BestCompression {
		return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid compression level %d", compression))
	}
	encoder, err := NewEncoder(output, version)
	if err != nil {
		return nil, err
	}
	encoder.compression = compression
	return encoder, nil
}

type errorWindowHandler struct{ err error }

func (handler *errorWindowHandler) Window(*Window) error { return handler.err }
func (handler *errorWindowHandler) Close() error         { return handler.err }

// WriteWindow validates and encodes a single window.
func (encoder *Encoder) WriteWindow(window Window) error {
	if encoder.closed {
		return errSvndiffEncoderClosed
	}
	if err := window.Validate(); err != nil {
		return err
	}
	instructions := encodeInstructions(window.Ops)
	newData := window.NewData
	switch encoder.version {
	case 1:
		var err error
		instructions, err = encodeZlibSection(instructions, encoder.compression)
		if err != nil {
			return err
		}
		newData, err = encodeZlibSection(newData, encoder.compression)
		if err != nil {
			return err
		}
	case 2:
		instructions = encodeLZ4Section(instructions)
		newData = encodeLZ4Section(newData)
	}
	var headerBuf [50]byte
	header := headerBuf[:0]
	header = appendVarint(header, uint64(window.SourceOffset)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(window.SourceLength)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(window.TargetLength)) //nolint:gosec // validated non-negative by window.Validate()
	header = appendVarint(header, uint64(len(instructions)))
	header = appendVarint(header, uint64(len(newData)))
	if _, err := encoder.writer.Write(header); err != nil {
		return fmt.Errorf("write svndiff window: %w", err)
	}
	if _, err := encoder.writer.Write(instructions); err != nil {
		return fmt.Errorf("write svndiff window: %w", err)
	}
	if _, err := encoder.writer.Write(newData); err != nil {
		return fmt.Errorf("write svndiff window: %w", err)
	}
	return nil
}

// Window writes a window or closes the encoder if window is nil.
func (encoder *Encoder) Window(window *Window) error {
	if window == nil {
		return encoder.Close()
	}
	return encoder.WriteWindow(*window)
}

func encodeLZ4Section(data []byte) []byte {
	compressed := lz4.EncodeBlock(data)
	payload := data
	if len(compressed) < len(data) {
		payload = compressed
	}
	result := appendVarint(make([]byte, 0, maxEncodedVarintLen+len(payload)), uint64(len(data)))
	return append(result, payload...)
}

// Close stops further writes and flushes output if it supports Flush.
// It does not close the underlying writer.
func (encoder *Encoder) Close() error {
	encoder.closed = true
	if closer, ok := encoder.writer.(interface{ Flush() error }); ok {
		if err := closer.Flush(); err != nil {
			return fmt.Errorf("flush svndiff output: %w", err)
		}
	}
	return nil
}

func encodeInstructions(operations []Op) []byte {
	encoded := make([]byte, 0, len(operations)*2)
	for _, operation := range operations {
		first := byte(operation.Kind) << 6
		if operation.Length >= 0 && operation.Length < 64 {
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

func encodeZlibSection(data []byte, compression int) ([]byte, error) {
	result := appendVarint(make([]byte, 0, maxEncodedVarintLen+len(data)), uint64(len(data)))
	if len(data) < minZlibCompressSize {
		return append(result, data...), nil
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
	if compressed.Len() >= len(data) {
		return append(result, data...), nil
	}
	return append(result, compressed.Bytes()...), nil
}
