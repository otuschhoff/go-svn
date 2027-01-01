package fsfs

import "testing"

func BenchmarkCleanPathCanonical(b *testing.B) {
	const target = "/trunk/subversion/libsvn_fs_fs/cached_data.c"
	b.ReportAllocs()
	for b.Loop() {
		cleaned, err := cleanPath(target)
		if err != nil || len(cleaned) == 0 {
			b.Fatalf("cleanPath = (%q, %v)", cleaned, err)
		}
	}
}
