package fsfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func checkoutRepo(t testing.TB, files int) *FS {
	t.Helper()
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	random := rand.NewChaCha8([32]byte{1})
	data := make([]byte, 64<<10)
	for i := range files {
		name := fmt.Sprintf("/file%d", i)
		if err := root.MakeFile(ctx, name); err != nil {
			t.Fatal(err)
		}
		if _, err := random.Read(data); err != nil {
			t.Fatal(err)
		}
		if err := root.ApplyText(ctx, name, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	return f
}

func checkoutTree(t testing.TB, f *FS) {
	ctx := t.Context()
	root, err := f.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := root.DirEntries(ctx, "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("empty checkout")
	}
	for _, entry := range entries {
		if err := root.FileContents(ctx, "/"+entry.Name, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkCheckout(b *testing.B) {
	if testing.Short() {
		b.Skip("generated repository")
	}
	f := checkoutRepo(b, 128)
	b.SetBytes(128 * 64 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		checkoutTree(b, f)
	}
}

func TestSharedReadCaches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := DefaultCacheConfig()
	cfg.BlockRead = true
	cfg.Size = 8
	cache := NewCache(cfg)
	f := checkoutRepo(t, 1)
	txn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.ChangeNodeProp(ctx, "/file0", "empty", []byte{}); err != nil {
		t.Fatal(err)
	}
	if err := tr.ChangeNodeProp(ctx, "/file0", "prop", []byte("value")); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	var first bytes.Buffer
	for i := range 2 {
		other, err := OpenWithCache(ctx, f.path, cache)
		if err != nil {
			t.Fatal(err)
		}
		if other.Cache != cache {
			t.Fatal("per-open caches")
		}
		r, err := other.RevisionRoot(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		n, err := r.(*Root).NodeRevisionAt(ctx, "/file0")
		if err != nil {
			t.Fatal(err)
		}
		if n.Text.Length == 0 {
			t.Fatal("cached node was modified")
		}
		n.Text.Length = 0
		p, err := r.NodeProps(ctx, "/file0")
		if err != nil || string(p["prop"]) != "value" || p["empty"] == nil {
			t.Fatalf("props: %v %v", p, err)
		}
		p["prop"][0] = 'x'
		var data bytes.Buffer
		if err := r.FileContents(ctx, "/file0", &data); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = data
		} else if !bytes.Equal(first.Bytes(), data.Bytes()) {
			t.Fatal("fulltext changed")
		}
	}
	if cache.texts.usedBytes() == 0 || cache.nodes.usedBytes() == 0 || cache.props.usedBytes() == 0 || cache.blocks.usedBytes() == 0 {
		t.Fatal("expected cache fills")
	}
	c := cache
	total := c.headers.budget + c.pages.budget + c.directories.budget + c.nodes.budget + c.props.budget + c.texts.budget + c.blocks.budget + c.deltas.budget + c.revprops.budget
	if total != cfg.Size<<20 || c.revprops.budget != 0 {
		t.Fatalf("budget: %d", total)
	}
}

func TestCheckoutReusesIndex(t *testing.T) {
	f := checkoutRepo(t, 48)
	// This revision fits in one L2P page. Both header and decoded offsets
	// must survive the entire walk, including independent RevisionRoots.
	file, err := f.openRevision(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.close() }()
	if _, err := file.itemOffset(t.Context(), 1, 2); err != nil {
		t.Fatal(err)
	}
	key := pageKey{file.index.generation, file.index.revisions[0][0].offset}
	before, ok := f.pages.get(key)
	if !ok {
		t.Fatal("root page not cached")
	}
	checkoutTree(t, f)
	t.Run("concurrent", func(t *testing.T) {
		for range 3 {
			t.Run("reader", func(t *testing.T) {
				t.Parallel()
				checkoutTree(t, f)
			})
		}
	})
	after, ok := f.pages.get(key)
	if !ok || &before[0] != &after[0] {
		t.Fatal("reparsed L2P during checkout")
	}
	h, ok := f.headers.get(headerCacheKey{repo: f.cachePrefix, path: file.reader.Name()})
	if !ok || h != file.index {
		t.Fatal("reparsed header during checkout")
	}
}

func TestReadRangeTruncatedRevision(t *testing.T) {
	t.Parallel()
	f := checkoutRepo(t, 1)
	file, _, err := f.openRevisionData(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer file.reader.Close()
	file.size++ // Simulate a file shortened by one byte after Stat.
	start := file.size - 2
	_, err = file.readRange(t.Context(), start, file.size)
	if !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), fmt.Sprintf("offset %d", start)) {
		t.Fatalf("readRange at %d: %v", start, err)
	}
}

func TestReplacedRevisionInvalidatesIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.RevisionRoot(ctx, 0); err != nil {
		t.Fatal(err)
	}
	path := f.unpackedRevisionPath(0)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data := testutil.ReadFile(t, path)
	// Same path, size and timestamp, different file identity and broken footer.
	data[len(data)-1] = 0
	replacement := path + ".new"
	if err := os.WriteFile(replacement, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := svnio.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("stale index: %v", err)
	}
	if err := f.Verify(ctx, 0, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyItemAgainstSVNAdmin(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip(err)
	}
	f := checkoutRepo(t, 1)
	ctx := t.Context()
	verify := func(corrupt bool) {
		t.Helper()
		err := f.Verify(ctx, 0, 1)
		if corrupt && (!errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "item checksum")) || !corrupt && err != nil {
			t.Fatalf("corrupt=%v: Verify: %v", corrupt, err)
		}
		cmd, err := testutil.SVNCommand(ctx, "svnadmin", "verify", f.path)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		if (err != nil) != corrupt {
			t.Fatalf("corrupt=%v: svnadmin verify: %v %s", corrupt, err, out)
		}
	}
	verify(false)
	checkoutTree(t, f)
	name := f.unpackedRevisionPath(1)
	data := testutil.ReadFile(t, name)
	data[100] ^= 1 // first file representation, not the root or either index
	if err := os.Chmod(name, 0o600); err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(name, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, err := f.RevisionRoot(ctx, 1); err != nil {
		t.Fatalf("root lookup verified unrelated data: %v", err)
	}
	verify(true)
}
