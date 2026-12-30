package fsfs

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func setupPathsChangedBenchRepo(b *testing.B) (*FS, *Root) {
	b.Helper()
	ctx := b.Context()
	f, err := Create(ctx, filepath.Join(b.TempDir(), "repo"), CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	tx, err := f.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/trunk"); err != nil {
		b.Fatal(err)
	}
	for i := range 32 {
		p := fmt.Sprintf("/trunk/file-%02d.txt", i)
		if err = tr.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		if err = tr.ApplyText(ctx, p, bytes.NewReader([]byte("payload\n"))); err != nil {
			b.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}
	r1Iface, err := f.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	return f, r1Iface.(*Root)
}

func BenchmarkPathsChangedUncachedRead(b *testing.B) {
	_, r1 := setupPathsChangedBenchRepo(b)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m, err := r1.readChangedPaths(ctx)
		if err != nil || len(m) != 33 {
			b.Fatalf("readChangedPaths = (%d, %v)", len(m), err)
		}
	}
}

func BenchmarkPathsChangedCached(b *testing.B) {
	_, r1 := setupPathsChangedBenchRepo(b)
	ctx := b.Context()
	if _, err := r1.PathsChanged(ctx); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m, err := r1.PathsChanged(ctx)
		if err != nil || len(m) != 33 {
			b.Fatalf("PathsChanged = (%d, %v)", len(m), err)
		}
	}
}

func BenchmarkCheckPathDepth16Cached(b *testing.B) {
	ctx := b.Context()
	f, err := Create(ctx, filepath.Join(b.TempDir(), "deep"), CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	tx, err := f.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	segs := make([]string, 0, 16)
	for i := range 16 {
		segs = append(segs, "d"+strconv.Itoa(i))
		if err = tr.MakeDir(ctx, "/"+strings.Join(segs, "/")); err != nil {
			b.Fatal(err)
		}
	}
	leaf := "/" + strings.Join(segs, "/") + "/leaf.txt"
	if err = tr.MakeFile(ctx, leaf); err != nil {
		b.Fatal(err)
	}
	if err = tr.ApplyText(ctx, leaf, bytes.NewReader([]byte("x\n"))); err != nil {
		b.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}
	r1, err := f.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	if _, err = r1.CheckPath(ctx, leaf); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		k, checkErr := r1.CheckPath(ctx, leaf)
		if checkErr != nil || k != svn.NodeFile {
			b.Fatalf("CheckPath = (%v, %v)", k, checkErr)
		}
	}
}
