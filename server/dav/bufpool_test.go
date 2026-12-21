package dav

import (
	"bytes"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestXMLBufPoolDropsOversized(t *testing.T) {
	b := acquireBuffer()
	b.Grow(maxPooledBufferBytes + 1024)
	releaseBuffer(b)
	// Subsequent borrow should not panic and should return an empty buffer.
	next := acquireBuffer()
	if next.Len() != 0 {
		t.Fatalf("expected empty buffer, got len=%d", next.Len())
	}
	releaseBuffer(next)
}

func TestReportWriterPoolSafePropTagAndTristate(t *testing.T) {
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
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs/op for ASCII safePropTag, got %v", allocs)
	}

	if got := svn.Tristate(99).String(); got != "unknown" {
		t.Fatalf("out-of-range Tristate.String() = %q, want unknown", got)
	}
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
