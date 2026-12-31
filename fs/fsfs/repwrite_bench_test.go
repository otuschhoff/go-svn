package fsfs

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkEncodeRepDirPlain(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })
	fsys.config.EnableDirDeltification = false

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tx := txIface.(*Transaction)
	node := &txnNode{kind: 2, newNode: true}
	payload := []byte(strings.Repeat("K 8\nfile.txt\nV 12\nfile 1.0.r1/4\n", 16) + "END\n")
	var src bytes.Reader
	b.ReportAllocs()
	for b.Loop() {
		src.Reset(payload)
		if _, err := tx.encodeRep(ctx, node, p2lDirRepresentation, &src, io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeRepFilePlain(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })
	fsys.config.EnablePropsDeltification = false

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tx := txIface.(*Transaction)
	node := &txnNode{kind: 1, newNode: true}
	payload := []byte(strings.Repeat("K 12\nsvn:keywords\nV 2\nId\n", 8) + "END\n")
	var src bytes.Reader
	b.ReportAllocs()
	for b.Loop() {
		src.Reset(payload)
		if _, err := tx.encodeRep(ctx, node, p2lFileProperties, &src, io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLookupRepCacheMiss(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	fsys.keepRepCacheOpen = true
	b.Cleanup(func() { _ = fsys.Close() })

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tx := txIface.(*Transaction)
	const missingSHA1 = "0123456789abcdef0123456789abcdef01234567"
	b.ReportAllocs()
	for b.Loop() {
		if cand, err := tx.lookupRepCache(ctx, missingSHA1, false); err != nil || cand.rep != nil {
			b.Fatalf("lookupRepCache = (%+v, %v)", cand, err)
		}
	}
}
