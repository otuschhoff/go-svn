package fsfs

import (
	"fmt"
	"testing"
)

func BenchmarkReadCacheParallel(b *testing.B) {
	const numKeys = 1024
	keys := make([]string, numKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("rep/%04d/0", i)
	}
	cache := &readCache[string, []byte]{budget: 16 << 20}
	payload := make([]byte, 512)
	for _, k := range keys {
		cache.put(k, payload, 192+len(payload))
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, ok := cache.get(keys[i%numKeys]); !ok {
				b.Fatalf("cache miss for %s", keys[i%numKeys])
			}
			i++
		}
	})
}
