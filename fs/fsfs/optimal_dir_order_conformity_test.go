package fsfs

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOptimalDirOrderPhysicalVsLogicalAndGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver, nil/canceled context, path validation, missing/file target.
	var nilRoot *Root
	if err := nilRoot.OptimalDirOrder(ctx, "/", []string{"b", "a"}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.OptimalDirOrder = %v, want ErrIncorrectParams", err)
	}

	// 2. Physical addressing (format 6): newer revisions come first, and within
	// the same revision entries sort by ascending byte offset (compare_dir_entries_format6).
	physDir := filepath.Join(t.TempDir(), "phys")
	physFS, err := Create(ctx, physDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, physFS) })

	tx1, err := physFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/dir", "/dir/zeta", "/dir/alpha"} {
		if name == "/dir" {
			err = r1Tx.MakeDir(ctx, name)
		} else {
			err = r1Tx.MakeFile(ctx, name)
			if err == nil {
				err = r1Tx.ApplyText(ctx, name, bytes.NewReader([]byte(name)))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := physFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.MakeFile(ctx, "/dir/middle"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.ApplyText(ctx, "/dir/middle", bytes.NewReader([]byte("r2"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	physR2Iface, err := physFS.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	physR2 := physR2Iface.(*Root)

	// Determine exact physical Item order for alpha vs zeta in r1, while middle (r2) must come first.
	nAlpha, err := physR2.NodeRevisionAt(ctx, "/dir/alpha")
	if err != nil {
		t.Fatal(err)
	}
	nZeta, err := physR2.NodeRevisionAt(ctx, "/dir/zeta")
	if err != nil {
		t.Fatal(err)
	}
	wantR1First, wantR1Second := "alpha", "zeta"
	if nZeta.ID.Item < nAlpha.ID.Item {
		wantR1First, wantR1Second = "zeta", "alpha"
	}

	physNames := []string{"zeta", "alpha", "middle"}
	var nilCtx context.Context
	if err = physR2.OptimalDirOrder(nilCtx, "/dir", physNames); err != nil {
		t.Fatal(err)
	}
	if want := []string{"middle", wantR1First, wantR1Second}; !slices.Equal(physNames, want) {
		t.Fatalf("physical OptimalDirOrder = %v, want %v", physNames, want)
	}

	// Tie-break on absent names is deterministic (lexicographical).
	unknowns := []string{"ghost-b", "ghost-a"}
	if err = physR2.OptimalDirOrder(ctx, "/dir", unknowns); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(unknowns, []string{"ghost-a", "ghost-b"}) {
		t.Fatalf("unknown tie-break = %v, want [ghost-a ghost-b]", unknowns)
	}

	// File and missing path validation holds even when len(names) <= 1.
	if err = physR2.OptimalDirOrder(ctx, "/dir/middle", []string{"only"}); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("OptimalDirOrder(file) = %v, want ErrFSNotDirectory", err)
	}
	if err = physR2.OptimalDirOrder(ctx, "/missing", nil); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OptimalDirOrder(missing) = %v, want ErrFSNotFound", err)
	}
	if err = physR2.OptimalDirOrder(ctx, "/../escape", []string{"a", "b"}); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("OptimalDirOrder(escape) = %v, want ErrFSPathSyntax", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err = physR2.OptimalDirOrder(canceledCtx, "/dir", []string{"b", "a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OptimalDirOrder(canceled) = %v, want context.Canceled", err)
	}

	// 3. Logical addressing (format 8): OptimalDirOrder sorts lexicographically
	// (compare_dir_entries_format7) regardless of creation revision, and
	// NodeRevisionAt("/") still defensively clones cached root pointers.
	logDir := filepath.Join(t.TempDir(), "log")
	logFS, err := Create(ctx, logDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, logFS) })

	for rev, p := range []string{"/zeta", "/alpha", "/middle"} {
		tx, bErr := logFS.BeginTxn(ctx, svn.Revnum(rev))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err = tr.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	logR3Iface, err := logFS.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	logR3 := logR3Iface.(*Root)
	logNames := []string{"zeta", "middle", "alpha"}
	if err = logR3.OptimalDirOrder(ctx, "/", logNames); err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "middle", "zeta"}; !slices.Equal(logNames, want) {
		t.Fatalf("logical OptimalDirOrder = %v, want %v", logNames, want)
	}

	rootNR, err := logR3.NodeRevisionAt(ctx, "/")
	if err != nil || rootNR.Text == nil {
		t.Fatalf("NodeRevisionAt(/) = (%+v, %v)", rootNR, err)
	}
	origMD5 := rootNR.Text.MD5
	rootNR.Text.MD5 = "mutated"
	logR3Again, err := logFS.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	freshRootNR, err := logR3Again.(*Root).NodeRevisionAt(ctx, "/")
	if err != nil || freshRootNR.Text.MD5 != origMD5 {
		t.Fatalf("cached root NodeRevision leaked caller mutation: got %q, want %q (err=%v)", freshRootNR.Text.MD5, origMD5, err)
	}
}
