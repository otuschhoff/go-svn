package dav

import (
	"bufio"
	"bytes"
	"io"
	"sync"
)

const (
	maxPooledBufferBytes = 64 << 10
	reportWriterBufBytes = 32 << 10
)

//nolint:gochecknoglobals // process-wide sync.Pool for short-lived DAV XML response buffers
var responseBuffers = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB streaming REPORT writers
var reportWriters = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, reportWriterBufBytes) },
}

func acquireBuffer() *bytes.Buffer {
	if buf, ok := responseBuffers.Get().(*bytes.Buffer); ok {
		buf.Reset()
		return buf
	}
	return new(bytes.Buffer)
}

func releaseBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledBufferBytes {
		return
	}
	buf.Reset()
	responseBuffers.Put(buf)
}

func acquireReportWriter(w io.Writer) *bufio.Writer {
	if bw, ok := reportWriters.Get().(*bufio.Writer); ok && bw != nil {
		bw.Reset(w)
		return bw
	}
	return bufio.NewWriterSize(w, reportWriterBufBytes)
}

func releaseReportWriter(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(io.Discard)
	reportWriters.Put(bw)
}
