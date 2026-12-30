package fsfs

import (
	"bytes"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/props"
)

func buildMergeinfoBenchRepo(b *testing.B, withMergeinfo bool) *FS {
	b.Helper()
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	for _, top := range []string{"/trunk", "/branches", "/tags"} {
		if mkErr := root.MakeDir(ctx, top); mkErr != nil {
			b.Fatal(mkErr)
		}
	}
	for d := range 16 {
		subDir := "/trunk/pkg" + strconv.Itoa(d)
		if mkErr := root.MakeDir(ctx, subDir); mkErr != nil {
			b.Fatal(mkErr)
		}
		if pErr := root.ChangeNodeProp(ctx, subDir, "svn:ignore", []byte("*.tmp\n")); pErr != nil {
			b.Fatal(pErr)
		}
		for f := range 8 {
			fp := subDir + "/file" + strconv.Itoa(f) + ".go"
			if mkErr := root.MakeFile(ctx, fp); mkErr != nil {
				b.Fatal(mkErr)
			}
			if aErr := root.ApplyText(ctx, fp, bytes.NewReader([]byte("package pkg\n"))); aErr != nil {
				b.Fatal(aErr)
			}
		}
	}
	if mkErr := root.MakeDir(ctx, "/branches/release-1"); mkErr != nil {
		b.Fatal(mkErr)
	}
	if withMergeinfo {
		if pErr := root.ChangeNodeProp(ctx, "/branches/release-1", props.Mergeinfo, []byte("/trunk:1\n")); pErr != nil {
			b.Fatal(pErr)
		}
	}
	if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
		b.Fatal(cErr)
	}
	return fsys
}

func BenchmarkRootMergeinfoEmptyTree(b *testing.B) {
	ctx := b.Context()
	fsys := buildMergeinfoBenchRepo(b, false)
	b.Cleanup(func() { _ = fsys.Close() })
	root, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, mErr := root.Mergeinfo(ctx, "/", true); mErr != nil {
			b.Fatal(mErr)
		}
	}
}

func BenchmarkRootMergeinfoSparseBranch(b *testing.B) {
	ctx := b.Context()
	fsys := buildMergeinfoBenchRepo(b, true)
	b.Cleanup(func() { _ = fsys.Close() })
	root, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		m, mErr := root.Mergeinfo(ctx, "/", true)
		if mErr != nil || len(m) != 1 {
			b.Fatalf("Mergeinfo = (%v, %v)", m, mErr)
		}
	}
}

func BenchmarkParseDirectoryEntries64(b *testing.B) {
	var raw bytes.Buffer
	for i := range 64 {
		name := "entry-" + strconv.Itoa(i) + ".go"
		val := "file " + strconv.Itoa(i) + "-1.0.r1/" + strconv.Itoa(i+3)
		raw.WriteString("K " + strconv.Itoa(len(name)) + "\n" + name + "\nV " + strconv.Itoa(len(val)) + "\n" + val + "\n")
	}
	raw.WriteString("END\n")
	payload := raw.Bytes()
	b.ReportAllocs()
	for b.Loop() {
		entries, err := parseDirectoryEntries(payload)
		if err != nil || len(entries) != 64 {
			b.Fatalf("parseDirectoryEntries = (%d, %v)", len(entries), err)
		}
	}
}
