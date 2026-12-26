package fsfs

import (
	"strconv"
	"testing"
)

// A listing that exceeds the shard budget must still be cached: every lookup below it needs it.
func TestLargeDirectoryIsCached(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := checkoutRepo(t, 1)
	txn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const files = 2000
	for i := range files {
		if err = root.MakeFile(ctx, "/new"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	cache := NewCache(CacheConfig{Size: 1})
	if _, budget := cache.directories.shardSpec(); files*160 <= budget {
		t.Fatalf("the directory fits in %d bytes", budget)
	}
	other, err := OpenWithCache(ctx, f.path, cache)
	if err != nil {
		t.Fatal(err)
	}
	r, err := other.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.CheckPath(ctx, "/new7"); err != nil {
		t.Fatal(err)
	}
	if n := cache.directories.entryCount(); n != 1 {
		t.Fatalf("%d cached directories, want 1", n)
	}
	if used := cache.directories.usedBytes(); used > cache.directories.budget {
		t.Fatalf("cache charge %d exceeds the budget %d", used, cache.directories.budget)
	}
}
