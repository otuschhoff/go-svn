package fsfs

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func BenchmarkVerifyIndexesStreamingP2L(b *testing.B) {
	ctx := b.Context()
	repoDir := filepath.Join(b.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, f) })

	// Configure 1 KiB P2L pages so a single revision spans dozens of P2L pages.
	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte("[io]\np2l-page-size = 1\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	reopened, err := Open(ctx, repoDir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, reopened) })

	tx, err := reopened.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("bench-p2l-stream\n"), 64)
	for i := range 64 {
		p := fmt.Sprintf("/f-%02d.txt", i)
		if err = tr.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		if err = tr.ApplyText(ctx, p, bytes.NewReader(payload)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	revFile, _, err := reopened.openRevisionData(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = revFile.reader.Close() })
	footer, err := readFooter(revFile.reader, revFile.size)
	if err != nil {
		b.Fatal(err)
	}
	p2lLen := footer.endOffset - footer.p2lOffset

	b.Run("StreamSection", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sec := io.NewSectionReader(revFile.reader, footer.p2lOffset, p2lLen)
			entries, parseErr := parseP2LSection(ctx, sec, p2lLen, footer.l2pOffset, 1)
			if parseErr != nil || len(entries) == 0 {
				b.Fatalf("parseP2LSection = (%d, %v)", len(entries), parseErr)
			}
		}
	})

	b.Run("VerifyIndexesFull", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if vErr := verifyIndexes(ctx, revFile.reader, revFile.size, 1, 1); vErr != nil {
				b.Fatal(vErr)
			}
		}
	})
}
