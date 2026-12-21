package dav

import "testing"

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
