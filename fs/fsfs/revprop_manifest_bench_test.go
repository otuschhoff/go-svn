package fsfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func setupPackedRevpropsShardRepo(b *testing.B, shardSize int) *FS {
	b.Helper()
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: int64(shardSize)})
	if err != nil {
		b.Fatal(err)
	}
	for i := 1; i < shardSize; i++ {
		tx, txErr := fsys.BeginTxn(ctx, svn.Revnum(i-1))
		if txErr != nil {
			b.Fatal(txErr)
		}
		if propErr := tx.ChangeProperty(ctx, "svn:log", []byte("commit message "+strconv.Itoa(i))); propErr != nil {
			b.Fatal(propErr)
		}
		tr, rootErr := tx.Root(ctx)
		if rootErr != nil {
			b.Fatal(rootErr)
		}
		if mkErr := tr.MakeDir(ctx, "/d"+strconv.Itoa(i)); mkErr != nil {
			b.Fatal(mkErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			b.Fatal(cErr)
		}
	}
	_ = fsys.Close()

	// Pack shard 0's revprops (r1..r{shardSize-1}) into db/revprops/0.pack/{1.0,manifest}
	// and advance db/min-unpacked-rev to shardSize.
	values := make([][]byte, 0, shardSize-1)
	manifestLines := make([]string, 0, shardSize-1)
	for rev := 1; rev < shardSize; rev++ {
		var raw bytes.Buffer
		if err = hashfile.Write(&raw, svn.Props{
			"svn:author": []byte("alice"),
			"svn:date":   []byte("2026-12-29T12:00:00.000000Z"),
			"svn:log":    []byte("commit message " + strconv.Itoa(rev)),
		}); err != nil {
			b.Fatal(err)
		}
		values = append(values, raw.Bytes())
		manifestLines = append(manifestLines, "1.0")
	}
	packBytes, err := encodeRevpropPack(1, values, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		b.Fatal(err)
	}
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o755); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), packBytes, 0o444); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte(strings.Join(manifestLines, "\n")+"\n"), 0o444); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte(strconv.Itoa(shardSize)+"\n"), 0o600); err != nil {
		b.Fatal(err)
	}

	reopened, err := OpenWithCache(ctx, dir, NewCache(CacheConfig{Size: 16, RevProps: true}))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = reopened.Close() })
	return reopened
}

func BenchmarkRevisionPropsPackedShard64(b *testing.B) {
	const shardSize = 64
	fsys := setupPackedRevpropsShardRepo(b, shardSize)
	ctx := b.Context()
	// Warm pack cache once.
	if _, err := fsys.RevisionProps(ctx, 1); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		for rev := range svn.Revnum(shardSize) {
			props, err := fsys.RevisionProps(ctx, rev)
			if err != nil || len(props) == 0 {
				b.Fatalf("RevisionProps(%d) = (%d, %v)", rev, len(props), err)
			}
		}
	}
}

func BenchmarkReadRevpropManifestShard1000(b *testing.B) {
	manifestPath := filepath.Join(b.TempDir(), "manifest")
	content := strings.Repeat("1.0\n", 999)
	if err := os.WriteFile(manifestPath, []byte(content), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		files, _, _, err := readRevpropManifestFromDisk(manifestPath)
		if err != nil || len(files) != 999 {
			b.Fatalf("readRevpropManifestFromDisk = (%d, %v)", len(files), err)
		}
	}
}
