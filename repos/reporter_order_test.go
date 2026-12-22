package repos

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/testutil"
)

func physicalReport(b testing.TB) *Report {
	ctx := b.Context()
	store, err := fsfs.Create(ctx, filepath.Join(b.TempDir(), "repo"), fsfs.CreateOptions{Format: 6})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { testutil.Close(b, store) })
	tx, err := store.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 127 {
		if err = root.MakeFile(ctx, fmt.Sprintf("/file%d", i)); err != nil {
			b.Fatal(err)
		}
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		b.Fatal(err)
	}
	tx, err = store.BeginTxn(ctx, rev)
	if err != nil {
		b.Fatal(err)
	}
	root, err = tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/z"); err != nil {
		b.Fatal(err)
	}
	rev, err = tx.Commit(ctx, nil, false)
	if err != nil {
		b.Fatal(err)
	}
	r, err := store.RevisionRoot(ctx, rev)
	if err != nil {
		b.Fatal(err)
	}
	return &Report{root: r, repo: &Repository{fs: store}}
}

func TestPhysicalReportOrder(t *testing.T) {
	report := physicalReport(t)
	entries, err := reportEntries(t.Context(), report.root, "/")
	if err != nil {
		t.Fatal(err)
	}
	delete(entries, "file0")
	names, err := report.optimalOrder(t.Context(), "/", entries)
	if err != nil || len(names) != 127 || names[0] != "z" || names[1] != "file1" {
		t.Fatal(names, err)
	}
}

func BenchmarkPhysicalReportOrder(b *testing.B) {
	ctx := b.Context()
	report := physicalReport(b)
	entries, err := reportEntries(ctx, report.root, "/")
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		names, err := report.optimalOrder(ctx, "/", entries)
		if err != nil || len(names) != 128 {
			b.Fatal(names, err)
		}
	}
}
