package dav

import (
	"bufio"
	"bytes"
	"io"
	"sync"
)

const (
	initialResponseBufferBytes = 1024
	maxPooledBufferBytes       = 64 << 10
	reportWriterBufBytes       = 32 << 10
	minPooledPutBytes          = 16 << 10
	maxInMemPutBytes           = 256 << 10
)

func newResponseBuffer() *bytes.Buffer {
	return bytes.NewBuffer(make([]byte, 0, initialResponseBufferBytes))
}

//nolint:gochecknoglobals // process-wide sync.Pool for short-lived DAV XML response buffers
var responseBuffers = sync.Pool{
	New: func() any { return newResponseBuffer() },
}

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB streaming REPORT writers
var reportWriters = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, reportWriterBufBytes) },
}

//nolint:gochecknoglobals // process-wide sync.Pool for <=256 KiB PUT staging slices
var putBuffers = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, minPooledPutBytes)
		return &buf
	},
}

func acquireBuffer() *bytes.Buffer {
	if buf, ok := responseBuffers.Get().(*bytes.Buffer); ok && buf != nil {
		buf.Reset()
		return buf
	}
	return newResponseBuffer()
}

func releaseBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() == 0 || buf.Cap() > maxPooledBufferBytes {
		return
	}
	buf.Reset()
	responseBuffers.Put(buf)
}

func acquireReportWriter(w io.Writer) *bufio.Writer {
	if w == nil {
		w = io.Discard
	}
	if bw, ok := reportWriters.Get().(*bufio.Writer); ok && bw != nil {
		bw.Reset(w)
		return bw
	}
	return bufio.NewWriterSize(w, reportWriterBufBytes)
}

func releaseReportWriter(bw *bufio.Writer) {
	if bw == nil || bw.Size() != reportWriterBufBytes {
		return
	}
	bw.Reset(io.Discard)
	reportWriters.Put(bw)
}

func acquirePutBuffer() *[]byte {
	if bufPtr, ok := putBuffers.Get().(*[]byte); ok && bufPtr != nil {
		*bufPtr = (*bufPtr)[:0]
		return bufPtr
	}
	buf := make([]byte, 0, minPooledPutBytes)
	return &buf
}

func releasePutBuffer(bufPtr *[]byte) {
	if bufPtr == nil || cap(*bufPtr) == 0 || cap(*bufPtr) > maxInMemPutBytes {
		return
	}
	*bufPtr = (*bufPtr)[:0]
	putBuffers.Put(bufPtr)
}
