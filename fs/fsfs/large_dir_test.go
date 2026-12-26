package fsfs

import (
	"strconv"
	"testing"
)

// A listing that exceeds the shard budget must still be cached and coexist with
// ancestor directory listings so repeated lookups beneath it do not re-parse.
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
	if err = root.MakeDir(ctx, "/large"); err != nil {
		t.Fatal(err)
	}
	const files = 2000
	for i := range files {
		if err = root.MakeFile(ctx, "/large/new"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	cache := NewCache(CacheConfig{Size: 1})
	if _, budget := cache.directories.shardSpec(); files*dirEntryCost <= budget {
		t.Fatalf("the directory fits in %d bytes", budget)
	}
	other, err := OpenWithCache(ctx, f.path, cache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := other.Close(); closeErr != nil {
			t.Errorf("close reopened FS: %v", closeErr)
		}
	})
	r, err := other.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/large/new7", "/large/new42", "/large/new1999"} {
		if _, err = r.CheckPath(ctx, target); err != nil {
			t.Fatalf("CheckPath(%s): %v", target, err)
		}
	}
	if n := cache.directories.entryCount(); n != 1 {
		t.Fatalf("%d cached ordinary directories (want 1 for ancestor '/')", n)
	}
	if n := cache.largeDirs.Len(); n != 1 {
		t.Fatalf("%d cached oversized directories, want 1", n)
	}
	if used := cache.directories.usedBytes(); used > cache.directories.budget {
		t.Fatalf("cache charge %d exceeds the budget %d", used, cache.directories.budget)
	}
}
