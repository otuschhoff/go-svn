package fsfs

import (
	"context"
	"testing"
)

func BenchmarkRevisionRoot(b *testing.B) {
	filesystem, err := Create(context.Background(), b.TempDir()+"/repository", CreateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := filesystem.RevisionRoot(context.Background(), 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseNodeRevision(b *testing.B) {
	raw := []byte("id: 1-1.0.r5/128\ntype: file\npred: 1-1.0.r4/64\ncount: 3\ntext: 5 0 64 128 0123456789abcdef0123456789abcdef 0123456789abcdef0123456789abcdef01234567 5-5/_2\nprops: 5 64 32 48 fedcba9876543210fedcba9876543210 - -\ncpath: /trunk/pkg/handler.go\ncopyroot: 0 /\nminfo-cnt: 1\nminfo-here: true\n\n")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := parseNodeRevision(raw); err != nil {
			b.Fatal(err)
		}
	}
}
