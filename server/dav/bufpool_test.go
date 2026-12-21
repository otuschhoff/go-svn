package dav

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestXMLBufPoolDropsOversizedAndTypedNil(t *testing.T) {
	// Typed-nil in pool must not panic and cold/fallback buffers start pre-sized.
	responseBuffers.Put((*bytes.Buffer)(nil))
	b := acquireBuffer()
	if b.Cap() < initialResponseBufferBytes {
		t.Fatalf("expected pre-sized cap >= %d, got %d", initialResponseBufferBytes, b.Cap())
	}
	b.Grow(maxPooledBufferBytes + 1024)
	releaseBuffer(b)
	// Zero-cap buffer is also ignored cleanly.
	releaseBuffer(&bytes.Buffer{})
	next := acquireBuffer()
	if next.Len() != 0 {
		t.Fatalf("expected empty buffer, got len=%d", next.Len())
	}
	releaseBuffer(next)
}

func TestReportWriterPoolSafePropTagEscapeAndPutPool(t *testing.T) {
	// Nil writer must not panic on Flush, and oversized bufio.Writers are dropped.
	nilWriter := acquireReportWriter(nil)
	_, _ = nilWriter.WriteString("discarded")
	if err := nilWriter.Flush(); err != nil {
		t.Fatal(err)
	}
	releaseReportWriter(nilWriter)
	releaseReportWriter(bufio.NewWriterSize(io.Discard, reportWriterBufBytes*2))

	var first, second bytes.Buffer
	bw := acquireReportWriter(&first)
	_, _ = bw.WriteString("hello")
	_ = bw.Flush()
	releaseReportWriter(bw)

	bw2 := acquireReportWriter(&second)
	_, _ = bw2.WriteString("world")
	_ = bw2.Flush()
	releaseReportWriter(bw2)

	if first.String() != "hello" || second.String() != "world" {
		t.Fatalf("pooled report writers leaked across targets: %q / %q", first.String(), second.String())
	}

	for _, valid := range []string{"eol-style", "custom:prop:sub", "_under-score.1", "über"} {
		if !safePropTag(valid) {
			t.Fatalf("expected safePropTag(%q) = true", valid)
		}
	}
	for _, invalid := range []string{"", "1leading-digit", "-leading-dash", "bad<tag>", "bad space", "a/b"} {
		if safePropTag(invalid) {
			t.Fatalf("expected safePropTag(%q) = false", invalid)
		}
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if !safePropTag("svn:mergeinfo") {
			t.Fatal("unexpected false")
		}
		if got := escape("trunk/pkg/main.go"); got != "trunk/pkg/main.go" {
			t.Fatal(got)
		}
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs/op for ASCII safePropTag + escape, got %v", allocs)
	}

	for _, sample := range []string{"plain/path", "a&b<c>d'e\"f", "line1\nline2\t\r", "ctrl\x01char", "über & <tag>"} {
		var std bytes.Buffer
		_ = xml.EscapeText(&std, []byte(sample))
		if got := escape(sample); got != std.String() {
			t.Fatalf("escape(%q) = %q, want %q", sample, got, std.String())
		}
	}

	if got := svn.Tristate(99).String(); got != "unknown" {
		t.Fatalf("out-of-range Tristate.String() = %q, want unknown", got)
	}

	// Exact 256 KiB PUT stays in pooled memory at <= maxInMemPutBytes cap; >256 KiB spills and frees s.buf immediately.
	chunk := []byte(strings.Repeat("x", 32<<10))
	var sb spillBuffer
	for range maxInMemPutBytes / len(chunk) {
		if _, err := sb.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if sb.file != nil || sb.buf == nil || cap(*sb.buf) != maxInMemPutBytes {
		t.Fatalf("256 KiB spillBuffer state: file=%v bufNil=%v", sb.file, sb.buf == nil)
	}
	if _, err := sb.Write([]byte("!")); err != nil {
		t.Fatal(err)
	}
	if sb.file == nil || sb.buf != nil {
		t.Fatalf("expected spillBuffer to spill to disk and release s.buf immediately, got file=%v buf=%v", sb.file, sb.buf)
	}
	r, err := sb.reader()
	if err != nil {
		t.Fatal(err)
	}
	spilledData, err := io.ReadAll(r)
	if err != nil || len(spilledData) != maxInMemPutBytes+1 {
		t.Fatalf("spilled len=%d err=%v", len(spilledData), err)
	}
	sb.close()
}

func BenchmarkXMLBufPool(b *testing.B) {
	const sample = `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/repo/trunk</D:href></D:response></D:multistatus>`
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			buf := acquireBuffer()
			buf.WriteString(sample)
			if buf.Len() != len(sample) {
				b.Fatalf("unexpected len %d", buf.Len())
			}
			releaseBuffer(buf)
		}
	})
}
