package fsfs

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestPathsChangedCacheIsolationLegacyResolutionAndNodeHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 repository: cached PathsChanged isolates caller map mutations,
	// coalesces concurrent readers, and powers NodeHistory across copies without
	// allocating intermediate PathChange maps on warm cache hits.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	tx1, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/trunk/app.go"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/trunk/app.go", bytes.NewReader([]byte("v1\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := f8.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/trunk", "/branch"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r2Iface, err := f8.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r2 := r2Iface.(*Root)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, pErr := r2.PathsChanged(ctx)
			if pErr != nil {
				t.Errorf("PathsChanged(r2) = %v", pErr)
				return
			}
			ch, ok := got["/branch"]
			if !ok || ch.CopyFromPath != "/trunk" || ch.CopyFromRev != 1 {
				t.Errorf("unexpected /branch PathChange: %+v (ok=%v)", ch, ok)
				return
			}
			// Mutate caller's returned map to verify cached slice is never aliased.
			delete(got, "/branch")
			got["/injected"] = fsapi.PathChange{Path: "/injected", Kind: fsapi.ChangeAdd}
		})
	}
	wg.Wait()

	after, err := r2.PathsChanged(ctx)
	if err != nil || len(after) != 1 || after["/branch"].CopyFromPath != "/trunk" {
		t.Fatalf("PathsChanged after caller map mutations = (%v, %v)", after, err)
	}
	if f8.changes.entryCount() == 0 {
		t.Fatal("expected Cache.changes to retain r2 changed-paths slice")
	}

	hist, err := r2.NodeHistory(ctx, "/branch/app.go", true)
	if err != nil || len(hist) != 2 || hist[0].Path != "/branch/app.go" || hist[1].Path != "/trunk/app.go" {
		t.Fatalf("NodeHistory(/branch/app.go, crossCopies=true) = (%v, %v)", hist, err)
	}

	// SortDirEntries on a file returns ErrFSNotDirectory including the target path.
	if sErr := r2.SortDirEntries(ctx, "/branch/app.go", []string{"b", "a"}); !errors.Is(sErr, svn.ErrFSNotDirectory) {
		t.Fatalf("SortDirEntries(file) = %v, want ErrFSNotDirectory", sErr)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := r2.PathsChanged(canceledCtx); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("PathsChanged(canceled) = %v, want context.Canceled", cErr)
	}

	// 2. Legacy format 2 repository (where on-disk changes omit node-kind suffixes):
	// cached PathsChanged preserves resolved NodeDir/NodeFile kinds across hits.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	ltx1, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr1, err := ltx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = lr1.MakeFile(ctx, "/dir/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = lr1.ApplyText(ctx, "/dir/f.txt", bytes.NewReader([]byte("legacy\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	ltx2, err := f2.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	lr2, err := ltx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr2.Delete(ctx, "/dir/f.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	f2R1, err := f2.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	f2R2, err := f2.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c1, err1 := f2R1.PathsChanged(ctx)
		if err1 != nil || c1["/dir"].NodeKind != svn.NodeDir || c1["/dir/f.txt"].NodeKind != svn.NodeFile {
			t.Fatalf("legacy r1 PathsChanged = (%v, %v)", c1, err1)
		}
		c2, err2 := f2R2.PathsChanged(ctx)
		if err2 != nil || c2["/dir/f.txt"].NodeKind != svn.NodeFile || c2["/dir/f.txt"].Kind != fsapi.ChangeDelete {
			t.Fatalf("legacy r2 PathsChanged = (%v, %v)", c2, err2)
		}
	}
}
