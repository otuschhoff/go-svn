package dav

import (
	"bytes"
	"sync"
)

const maxPooledBufferBytes = 64 << 10

//nolint:gochecknoglobals // process-wide sync.Pool for short-lived DAV XML response buffers
var responseBuffers = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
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
