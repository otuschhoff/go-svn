package fsfs

import (
	"bytes"
	"io"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func BenchmarkExpandDirectoryRepresentationMD5Only(b *testing.B) {
	ctx := b.Context()
	// Disable directory cache so every iteration expands + verifies the directory rep.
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
	for i := range 64 {
		p := "/entry-" + strconv.Itoa(i) + ".txt"
		if err = tr.MakeFile(ctx, p); err != nil {
			b.Fatal(err)
		}
		if err = tr.ApplyText(ctx, p, bytes.NewReader([]byte("x\n"))); err != nil {
			b.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}
	r1, err := f.RevisionRoot(ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	rootNR, err := r1.(*Root).NodeRevisionAt(ctx, "/")
	if err != nil || rootNR.Text == nil || rootNR.Text.SHA1 != "" {
		b.Fatalf("unexpected root dir rep: (%+v, %v)", rootNR.Text, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if wErr := f.writeRepresentation(ctx, rootNR.Text, io.Discard); wErr != nil {
			b.Fatal(wErr)
		}
	}
}
