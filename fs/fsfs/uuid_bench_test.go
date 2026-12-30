package fsfs

import (
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkRandomUUID(b *testing.B) {
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = randomUUID()
	}
	_ = sink
}

func BenchmarkWriteHashAtomic(b *testing.B) {
	target := filepath.Join(b.TempDir(), "revprop")
	props := svn.Props{
		"svn:author": []byte("alice"),
		"svn:date":   []byte("2026-12-30T04:00:00.000000Z"),
		"svn:log":    []byte("Benchmark atomic hashfile write with pooled buffer and monotonic staging"),
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := writeHashAtomic(target, props); err != nil {
			b.Fatal(err)
		}
	}
}
