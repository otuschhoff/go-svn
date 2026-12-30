package fsfs

import (
	"bytes"
	"context"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
)

func legacyBottomUpInheritedMergeinfo(ctx context.Context, root *Root, targetFS string) (mergeinfo.Mergeinfo, error) {
	for cur := targetFS; ; cur = path.Dir(cur) {
		p, err := root.NodeProps(ctx, cur)
		if err != nil {
			return nil, err
		}
		if raw, ok := p[props.Mergeinfo]; ok {
			parsed, parseErr := mergeinfo.Parse(string(raw))
			if parseErr != nil {
				return nil, parseErr
			}
			if cur != targetFS {
				suffix := strings.TrimPrefix(strings.TrimPrefix(targetFS, cur), "/")
				parsed = projectInheritedMergeinfo(parsed, suffix)
			}
			return parsed, nil
		}
		if cur == "/" {
			return nil, nil
		}
	}
}

func setupDeepInheritedMergeinfoRepo(b *testing.B, rootMergeinfo bool) (*FS, *Root, string) {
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
	txRoot, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	cur := "/branch"
	if err = txRoot.MakeDir(ctx, cur); err != nil {
		b.Fatal(err)
	}
	if rootMergeinfo {
		if err = txRoot.ChangeNodeProp(ctx, cur, props.Mergeinfo, []byte("/trunk:1-5,6*\n")); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 16 {
		cur += "/d" + strconv.Itoa(i)
		if err = txRoot.MakeDir(ctx, cur); err != nil {
			b.Fatal(err)
		}
		if err = txRoot.ChangeNodeProp(ctx, cur, "svn:ignore", []byte("*.o\n")); err != nil {
			b.Fatal(err)
		}
	}
	leaf := cur + "/file.go"
	if err = txRoot.MakeFile(ctx, leaf); err != nil {
		b.Fatal(err)
	}
	if err = txRoot.ApplyText(ctx, leaf, bytes.NewReader([]byte("package p\n"))); err != nil {
		b.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}
	snap, err := fsys.revisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	return fsys, snap, leaf
}

func BenchmarkInheritedMergeinfoDepth16BottomUp(b *testing.B) {
	ctx := b.Context()
	fsys, root, leaf := setupDeepInheritedMergeinfoRepo(b, true)
	b.Cleanup(func() { _ = fsys.Close() })
	b.ReportAllocs()
	for b.Loop() {
		m, err := legacyBottomUpInheritedMergeinfo(ctx, root, leaf)
		if err != nil || len(m) != 1 {
			b.Fatalf("legacyBottomUpInheritedMergeinfo = (%v, %v)", m, err)
		}
	}
}

func BenchmarkInheritedMergeinfoDepth16SinglePass(b *testing.B) {
	ctx := b.Context()
	fsys, root, leaf := setupDeepInheritedMergeinfoRepo(b, true)
	b.Cleanup(func() { _ = fsys.Close() })
	paths := []string{leaf}
	b.ReportAllocs()
	for b.Loop() {
		cat, err := root.MergeinfoForPaths(ctx, paths, mergeinfo.InheritanceInherited, false, true)
		if err != nil || len(cat) != 1 {
			b.Fatalf("MergeinfoForPaths = (%v, %v)", cat, err)
		}
	}
}
