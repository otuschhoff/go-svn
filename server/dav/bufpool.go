package dav

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"io"
	"sync"
)

const (
	initialResponseBufferBytes = 1024
	maxPooledBufferBytes       = 64 << 10
	reportWriterBufBytes       = 32 << 10
	maxPooledSeenProps         = 64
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

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB PUT staging chunks (pointer-free byte array)
var copyChunkBuffers = sync.Pool{
	New: func() any { return new([reportWriterBufBytes]byte) },
}

//nolint:gochecknoglobals // process-wide sync.Pool for PROPFIND per-entry collectors
var propCollectors = sync.Pool{
	New: func() any { return &propCollector{seen: make(map[xml.Name]bool)} },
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

func acquireCopyBuf() *[reportWriterBufBytes]byte {
	if buf, ok := copyChunkBuffers.Get().(*[reportWriterBufBytes]byte); ok && buf != nil {
		return buf
	}
	return new([reportWriterBufBytes]byte)
}

func releaseCopyBuf(buf *[reportWriterBufBytes]byte) {
	if buf != nil {
		copyChunkBuffers.Put(buf)
	}
}

func acquirePropCollector(f *find, hrefURI string, wantsLock bool) *propCollector {
	pc, ok := propCollectors.Get().(*propCollector)
	if !ok || pc == nil {
		pc = &propCollector{seen: make(map[xml.Name]bool)}
	} else if pc.seen == nil {
		pc.seen = make(map[xml.Name]bool)
	}
	pc.f = f
	pc.hrefURI = hrefURI
	pc.wantsLock = wantsLock
	return pc
}

func releasePropCollector(pc *propCollector) {
	if pc == nil || pc.ok.Cap() > maxPooledBufferBytes || pc.missing.Cap() > maxPooledBufferBytes {
		return
	}
	pc.f = nil
	pc.ok.Reset()
	pc.missing.Reset()
	pc.ordered = [len(liveOrder)]string{}
	if len(pc.seen) > maxPooledSeenProps {
		pc.seen = nil
	} else {
		clear(pc.seen)
	}
	pc.props = nil
	pc.children = nil
	pc.d = nil
	pc.hrefURI = ""
	pc.date = ""
	pc.author = ""
	pc.lockXML = ""
	pc.collection = false
	pc.wantsLock = false
	propCollectors.Put(pc)
}
