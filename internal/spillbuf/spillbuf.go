// Package spillbuf stages payloads in pooled memory before spilling to disk.
package spillbuf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

const (
	// MaxInMemoryBytes is the maximum payload kept in pooled memory before
	// spilling to a temporary file on disk.
	MaxInMemoryBytes = 256 << 10
	minPooledBytes   = 16 << 10
	maxPooledCap     = MaxInMemoryBytes + 1
	defaultPattern   = "gosvn-spill-*"
)

// ErrMaxBytesExceeded indicates ReadFromLimit observed more than maxBytes.
var ErrMaxBytesExceeded = errors.New("spillbuf: payload exceeds maximum size")

//nolint:gochecknoglobals // process-wide sync.Pool for <=256 KiB+1 staging slices
var slicePool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, minPooledBytes)
		return &buf
	},
}

func acquireSlice() *[]byte {
	if bufPtr, ok := slicePool.Get().(*[]byte); ok && bufPtr != nil {
		*bufPtr = (*bufPtr)[:0]
		return bufPtr
	}
	buf := make([]byte, 0, minPooledBytes)
	return &buf
}

func releaseSlice(bufPtr *[]byte) {
	if bufPtr == nil || cap(*bufPtr) == 0 || cap(*bufPtr) > maxPooledCap {
		return
	}
	*bufPtr = (*bufPtr)[:0]
	slicePool.Put(bufPtr)
}

// Buffer stages payloads up to MaxInMemoryBytes in a pooled slice and spills
// larger payloads to a temporary file that is removed on Close.
type Buffer struct {
	Pattern string
	buf     *[]byte
	file    *os.File
	size    int64
}

// New returns a Buffer configured with the given os.CreateTemp pattern.
func New(pattern string) *Buffer {
	return &Buffer{Pattern: pattern}
}

// Write appends p to the in-memory slice or spills to disk if MaxInMemoryBytes
// would be exceeded.
func (b *Buffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.file != nil {
		n, err := b.file.Write(p)
		b.size += int64(n)
		if err != nil {
			return n, fmt.Errorf("write spilled buffer: %w", err)
		}
		return n, nil
	}
	curLen := 0
	if b.buf != nil {
		curLen = len(*b.buf)
	}
	if curLen+len(p) <= MaxInMemoryBytes {
		if b.buf == nil {
			b.buf = acquireSlice()
		}
		slice := *b.buf
		if len(slice)+len(p) > cap(slice) {
			nextCap := min(max(2*cap(slice), len(slice)+len(p), minPooledBytes), MaxInMemoryBytes)
			grown := make([]byte, len(slice), nextCap)
			copy(grown, slice)
			slice = grown
		}
		slice = append(slice, p...)
		*b.buf = slice
		b.size = int64(len(slice))
		return len(p), nil
	}
	return b.spillAndWrite(p)
}

func (b *Buffer) spillAndWrite(p []byte) (int, error) {
	f, err := b.openTemp()
	if err != nil {
		return 0, err
	}
	b.file = f
	if b.buf != nil {
		written, writeErr := f.Write(*b.buf)
		releaseSlice(b.buf)
		b.buf = nil
		if writeErr != nil {
			b.size = int64(written)
			return 0, fmt.Errorf("spill memory buffer: %w", writeErr)
		}
	}
	n, err := f.Write(p)
	b.size += int64(n)
	if err != nil {
		return n, fmt.Errorf("write spilled buffer: %w", err)
	}
	return n, nil
}

// ReadFromLimit reads r into b, keeping payloads up to MaxInMemoryBytes in
// pooled memory with zero intermediate copy buffers, and spilling larger
// payloads to disk up to maxBytes (unlimited when maxBytes <= 0).
func (b *Buffer) ReadFromLimit(r io.Reader, contentLength, maxBytes int64) error {
	if b.file != nil || b.size != 0 {
		return b.copyRemaining(r, maxBytes)
	}
	bufPtr := acquireSlice()
	if err := readHead(r, contentLength, bufPtr); err != nil {
		releaseSlice(bufPtr)
		return err
	}
	headLen := int64(len(*bufPtr))
	if maxBytes > 0 && headLen > maxBytes {
		releaseSlice(bufPtr)
		return fmt.Errorf("%w: %d bytes", ErrMaxBytesExceeded, maxBytes)
	}
	if len(*bufPtr) <= MaxInMemoryBytes {
		b.buf = bufPtr
		b.size = headLen
		return nil
	}
	f, err := b.openTemp()
	if err != nil {
		releaseSlice(bufPtr)
		return err
	}
	b.file = f
	written, writeErr := f.Write(*bufPtr)
	releaseSlice(bufPtr)
	b.size = int64(written)
	if writeErr != nil {
		_ = b.Close()
		return fmt.Errorf("write spilled head: %w", writeErr)
	}
	if err := b.copyRemaining(r, maxBytes); err != nil {
		_ = b.Close()
		return err
	}
	return nil
}

func (b *Buffer) copyRemaining(r io.Reader, maxBytes int64) error {
	if maxBytes <= 0 {
		if _, err := io.Copy(b, r); err != nil {
			return fmt.Errorf("copy spilled payload: %w", err)
		}
		return nil
	}
	remaining := maxBytes - b.size
	if remaining < 0 {
		return fmt.Errorf("%w: %d bytes", ErrMaxBytesExceeded, maxBytes)
	}
	written, err := io.Copy(b, io.LimitReader(r, remaining+1))
	if err != nil {
		return fmt.Errorf("copy spilled payload: %w", err)
	}
	if written > remaining {
		return fmt.Errorf("%w: %d bytes", ErrMaxBytesExceeded, maxBytes)
	}
	return nil
}

func readHead(r io.Reader, contentLength int64, bufPtr *[]byte) error {
	slice := (*bufPtr)[:0]
	if contentLength > 0 {
		if want := int(min(contentLength+1, int64(maxPooledCap))); cap(slice) < want {
			slice = make([]byte, 0, want)
		}
	}
	for len(slice) < maxPooledCap {
		if len(slice) == cap(slice) {
			nextCap := min(max(2*cap(slice), minPooledBytes), maxPooledCap)
			grown := make([]byte, len(slice), nextCap)
			copy(grown, slice)
			slice = grown
		}
		n, err := r.Read(slice[len(slice):min(cap(slice), maxPooledCap)])
		slice = slice[:len(slice)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			*bufPtr = slice
			return fmt.Errorf("read payload head: %w", err)
		}
	}
	*bufPtr = slice
	return nil
}

func (b *Buffer) openTemp() (*os.File, error) {
	pattern := b.Pattern
	if pattern == "" {
		pattern = defaultPattern
	}
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, fmt.Errorf("create spill temp file: %w", err)
	}
	return f, nil
}

// Size returns the number of bytes written to the buffer.
func (b *Buffer) Size() int64 { return b.size }

// Spilled reports whether the payload has spilled to a temporary file.
func (b *Buffer) Spilled() bool { return b.file != nil }

// TempName returns the path of the backing temporary file when Spilled(), or
// the empty string when buffered in memory.
func (b *Buffer) TempName() string {
	if b.file == nil {
		return ""
	}
	return b.file.Name()
}

// Cap returns the current capacity of the in-memory slice, or 0 when spilled
// or empty.
func (b *Buffer) Cap() int {
	if b.buf == nil {
		return 0
	}
	return cap(*b.buf)
}

// Bytes returns the in-memory payload when !Spilled(), or nil otherwise.
func (b *Buffer) Bytes() []byte {
	if b.file != nil || b.buf == nil {
		return nil
	}
	return *b.buf
}

// Reader returns an independent io.ReadSeeker positioned at byte 0. Multiple
// callers may read concurrently without mutating a shared file offset.
func (b *Buffer) Reader() (io.ReadSeeker, error) {
	if b.file == nil {
		return bytes.NewReader(b.Bytes()), nil
	}
	return io.NewSectionReader(b.file, 0, b.size), nil
}

// OpenReader returns an independent io.ReadCloser positioned at byte 0,
// suitable for http.Request.GetBody retries while b remains open.
func (b *Buffer) OpenReader() (io.ReadCloser, error) {
	r, err := b.Reader()
	if err != nil {
		return nil, err
	}
	return io.NopCloser(r), nil
}

// Close returns any in-memory buffer to the pool and closes/removes any
// spilled temporary file.
func (b *Buffer) Close() error {
	if b.buf != nil {
		releaseSlice(b.buf)
		b.buf = nil
	}
	b.size = 0
	if b.file == nil {
		return nil
	}
	f := b.file
	b.file = nil
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return fmt.Errorf("close spill temp file: %w", closeErr)
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("remove spill temp file: %w", removeErr)
	}
	return nil
}
