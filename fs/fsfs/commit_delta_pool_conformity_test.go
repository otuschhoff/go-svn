package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestCommitChangesPhysicalLogicalDeltaPoolAndConcurrentTxnPropsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Both physical (format 6) and logical (format 8) repositories commit
	// multi-path changes (add, modify via multi-window ApplyTextDelta with
	// overlapping source views, copy, delete) and pass native svnadmin verify.
	for _, format := range []int{2, 6, 8} {
		dir := filepath.Join(t.TempDir(), "f"+strconv.Itoa(format))
		f, err := Create(ctx, dir, CreateOptions{Format: format})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { testutil.Close(t, f) })

		tx1, err := f.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		r1Tx, err := tx1.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = r1Tx.MakeDir(ctx, "/dir"); err != nil {
			t.Fatal(err)
		}
		baseText := []byte("0123456789abcdefghij\n")
		for _, name := range []string{"/dir/keep.txt", "/dir/drop.txt"} {
			if err = r1Tx.MakeFile(ctx, name); err != nil {
				t.Fatal(err)
			}
			if err = r1Tx.ApplyText(ctx, name, bytes.NewReader(baseText)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx1.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}

		tx2, err := f.BeginTxn(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		r2Tx, err := tx2.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = r2Tx.Delete(ctx, "/dir/drop.txt"); err != nil {
			t.Fatal(err)
		}
		if err = r2Tx.Copy(ctx, 1, "/dir/keep.txt", "/dir/copied.txt"); err != nil {
			t.Fatal(err)
		}

		// Two-window overlapping source-view ApplyTextDelta exercising pooled buffers + source-* staging.
		h, err := r2Tx.ApplyTextDelta(ctx, "/dir/keep.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.Window(&delta.Window{
			SourceOffset: 0,
			SourceLength: 10,
			TargetLength: 10,
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 10}},
		}); err != nil {
			t.Fatal(err)
		}
		if err = h.Window(&delta.Window{
			SourceOffset: 5,
			SourceLength: 16,
			TargetLength: 14,
			Ops: []delta.Op{
				{Kind: delta.OpSource, Offset: 5, Length: 11},
				{Kind: delta.OpNew, Offset: 0, Length: 3},
			},
			NewData: []byte("OK\n"),
		}); err != nil {
			t.Fatal(err)
		}
		if err = h.Window(nil); err != nil {
			t.Fatal(err)
		}
		if _, err = tx2.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}

		r2, err := f.RevisionRoot(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err = r2.FileContents(ctx, "/dir/keep.txt", &got); err != nil {
			t.Fatal(err)
		}
		if want := "0123456789abcdefghij\nOK\n"; got.String() != want {
			t.Fatalf("format %d /dir/keep.txt = %q, want %q", format, got.String(), want)
		}
		changes, err := r2.PathsChanged(ctx)
		if err != nil || len(changes) != 3 {
			t.Fatalf("format %d r2 PathsChanged = (%v, %v)", format, changes, err)
		}
		if format >= 6 {
			if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
				if out, vErr := svnCommand(t, svnadmin, "verify", "-q", dir).CombinedOutput(); vErr != nil {
					t.Fatalf("format %d svnadmin verify: %v\n%s", format, vErr, out)
				}
			}
		}
	}

	// 2. Concurrent Transaction.Properties + ChangeProperty calls are race-free,
	// no-op ChangeProperty calls leave .txn/props untouched on disk, and
	// non-regular .txn/props is rejected with ErrFSCorrupt.
	repoDir := filepath.Join(t.TempDir(), "props-repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()

	if err = txn.ChangeProperty(ctx, "svn:log", []byte("initial")); err != nil {
		t.Fatal(err)
	}
	propsPath := txn.(*Transaction).path("props")
	beforeInfo, err := os.Stat(propsPath)
	if err != nil {
		t.Fatal(err)
	}
	// No-op set and no-op delete leave .txn/props inode untouched.
	if err = txn.ChangeProperty(ctx, "svn:log", []byte("initial")); err != nil {
		t.Fatal(err)
	}
	if err = txn.ChangeProperty(ctx, "absent:key", nil); err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(propsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("expected no-op ChangeProperty to skip rewriting .txn/props")
	}

	// 2b. serializedPropsBytes matches hashfile.Write byte-for-byte, and exact
	// boundary updates (== limit) remain readable while limit+1 is rejected
	// BEFORE replacing .txn/props (tested with a small limit so parallel
	// TestStorageScale's process-wide HeapAlloc check is unaffected).
	sampleProps := svn.Props{"alpha": []byte("one"), "beta": []byte("0123456789")}
	var encodedSample bytes.Buffer
	if err = hashfile.Write(&encodedSample, sampleProps); err != nil {
		t.Fatal(err)
	}
	if got, want := serializedPropsBytes(sampleProps), int64(encodedSample.Len()); got != want {
		t.Fatalf("serializedPropsBytes = %d, want exact hashfile length %d", got, want)
	}

	rawTxn := txn.(*Transaction)
	curProps, err := txn.Properties(ctx)
	if err != nil {
		t.Fatal(err)
	}
	curProps["exact:fit"] = []byte("0123456789")
	exactLimit := serializedPropsBytes(curProps)
	rawTxn.maxTxnProps = exactLimit

	if err = txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789")); err != nil {
		t.Fatalf("ChangeProperty(exact limit=%d) = %v, want nil", exactLimit, err)
	}
	if readBack, rErr := txn.Properties(ctx); rErr != nil || string(readBack["exact:fit"]) != "0123456789" {
		t.Fatalf("Properties(at exact limit) = (%v, %v)", readBack, rErr)
	}
	if overErr := txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789X")); !errors.Is(overErr, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeProperty(exact limit + 1) = %v, want ErrIncorrectParams", overErr)
	}
	if err = txn.ChangeProperty(ctx, "exact:fit", nil); err != nil {
		t.Fatalf("expected deleting exact:fit after rejected limit+1 update to succeed: %v", err)
	}
	// Deleting svn:date still reserves its 27-byte post-commit slot so Commit
	// cannot write a revprop file exceeding the limit.
	if err = txn.ChangeProperty(ctx, "svn:date", nil); err != nil {
		t.Fatal(err)
	}
	if stealDateErr := txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789X")); !errors.Is(stealDateErr, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeProperty(consuming deleted svn:date reservation) = %v, want ErrIncorrectParams", stealDateErr)
	}
	if err = txn.ChangeProperty(ctx, "exact:fit", []byte("0123456789")); err != nil {
		t.Fatalf("ChangeProperty(within limit plus svn:date reservation) = %v, want nil", err)
	}
	rawTxn.maxTxnProps = 0

	// Canceled ctx aborts both readPropertiesUnlocked and buildChanges cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, rErr := rawTxn.readPropertiesUnlocked(canceledCtx); !errors.Is(rErr, context.Canceled) {
		t.Fatalf("readPropertiesUnlocked(canceled) = %v, want context.Canceled", rErr)
	}
	cb := &commitBuilder{
		transaction: rawTxn,
		revision:    1,
		nodes:       map[*txnNode]*commitNode{rawTxn.root.node: {id: ID{Node: "0", Copy: "0", Revision: 1, Item: 2}}},
	}
	rawTxn.changes["/nonexistent"] = fsapi.PathChange{Path: "/nonexistent", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile, CopyFromRev: svn.InvalidRevnum}
	if _, bErr := cb.buildChanges(canceledCtx); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("buildChanges(canceled) = %v, want context.Canceled", bErr)
	}
	delete(rawTxn.changes, "/nonexistent")

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for iter := range 10 {
				if g%2 == 0 {
					_ = txn.ChangeProperty(ctx, "custom:key", []byte(strconv.Itoa(iter)))
				} else if _, pErr := txn.Properties(ctx); pErr != nil {
					t.Errorf("concurrent Properties = %v", pErr)
				}
			}
		})
	}
	wg.Wait()

	// Replacing .txn/props with a directory triggers ErrFSCorrupt on Properties.
	if err = os.Remove(propsPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(propsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, pErr := txn.Properties(ctx); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("Properties(directory .txn/props) = %v, want ErrFSCorrupt", pErr)
	}
}
