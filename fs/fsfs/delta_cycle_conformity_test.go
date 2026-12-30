package fsfs

import (
	"bytes"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRepChainCycleFutureBaseWalkPredecessorsAndMergeinfoOverflowConformity(t *testing.T) {
	// Verify <= 8 step repChainTracker stays 0 heap allocations.
	allocs := testing.AllocsPerRun(100, func() {
		var tr repChainTracker
		for rev := svn.Revnum(8); rev >= 1; rev-- {
			if err := tr.visit(&Representation{Revision: rev, Item: int64(rev)}); err != nil {
				t.Fatal(err)
			}
		}
	})
	if allocs != 0 {
		t.Fatalf("repChainTracker(<=8) allocs/op = %v, want 0", allocs)
	}
	t.Parallel()
	ctx := t.Context()

	// 1. repChainTracker detects self-cycles, multi-step cycles (both inline and
	// spilled past inlineRepChainSlots), invalid negative revisions, and forward
	// delta base revisions immediately with ErrFSCorrupt.
	var tr repChainTracker
	if err := tr.visit(&Representation{Revision: -1, Item: 3}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("visit(invalid rev) = %v, want ErrFSCorrupt", err)
	}
	for step := range 12 {
		rev := svn.Revnum(20 - step)
		if err := tr.visit(&Representation{Revision: rev, Item: 3}); err != nil {
			t.Fatalf("visit(step %d): %v", step, err)
		}
	}
	// Duplicate after spilling to map -> ErrFSCorrupt.
	if err := tr.visit(&Representation{Revision: 9, Item: 3}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("visit(spilled cycle) = %v, want ErrFSCorrupt", err)
	}
	// Forward base revision (15 > lastRev 9) -> ErrFSCorrupt.
	if err := tr.visit(&Representation{Revision: 15, Item: 99}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("visit(forward base rev) = %v, want ErrFSCorrupt", err)
	}

	// 2. openStreamTracked and checkDeltaChain fail immediately on self-cycles
	// without opening 1,024 descriptors.
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txRoot, err := txIface.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = txRoot.ApplyText(ctx, "/f.txt", bytes.NewReader(bytes.Repeat([]byte("abcd"), 64))); err != nil {
		t.Fatal(err)
	}
	if _, err = txIface.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	selfRep := &Representation{Revision: 1, Item: 3, Length: 10, ExpandedSize: 256}
	closed := false
	var selfTracker repChainTracker
	if err = selfTracker.visit(selfRep); err != nil {
		t.Fatal(err)
	}
	_, streamErr := fsys.openStreamTracked(ctx, representationHeader{
		data:  bytes.NewReader([]byte("SVN\x00")),
		base:  selfRep,
		close: func() error { closed = true; return nil },
	}, &selfTracker)
	if !errors.Is(streamErr, svn.ErrFSCorrupt) || !closed {
		t.Fatalf("openStreamTracked(self-cycle) = (%v, closed=%v), want (ErrFSCorrupt, true)", streamErr, closed)
	}

	// Reader-level expand() rejects an r1 representation whose first DELTA edge
	// points forward to an r2 PLAIN base.
	var dst bytes.Buffer
	fwdClosed := false
	fwdErr := fsys.expand(ctx, &Representation{Revision: 1, Item: 3, Length: 10, ExpandedSize: 4}, representationHeader{
		data:  bytes.NewReader([]byte("SVN\x00")),
		base:  &Representation{Revision: 2, Item: 3, Length: 4, ExpandedSize: 4},
		close: func() error { fwdClosed = true; return nil },
	}, &dst)
	if !errors.Is(fwdErr, svn.ErrFSCorrupt) || !fwdClosed {
		t.Fatalf("expand(r1 -> r2 forward base) = (%v, closed=%v), want (ErrFSCorrupt, true)", fwdErr, fwdClosed)
	}

	// Seed repBases cache with a 2-step cycle (r2/3 -> r1/3 -> r1/3) and verify checkDeltaChain catches it.
	r2Rep := &Representation{Revision: 2, Item: 3, Length: 20, ExpandedSize: 256}
	r1Rep := &Representation{Revision: 1, Item: 3, Length: 20, ExpandedSize: 256}
	fsys.recordRepBase(r2Rep, r1Rep)
	fsys.recordRepBase(r1Rep, r1Rep)
	if _, chainErr := fsys.checkDeltaChain(ctx, r2Rep); !errors.Is(chainErr, svn.ErrFSCorrupt) {
		t.Fatalf("checkDeltaChain(cycle) = %v, want ErrFSCorrupt", chainErr)
	}

	// 3. walkPredecessors rejects self-revision or future-revision predecessors immediately.
	tx2Iface, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx2Iface.Abort(ctx) })
	tx2 := tx2Iface.(*Transaction)
	for _, badPredRev := range []svn.Revnum{-1, 1, 2} {
		pred := ID{Node: "0", Copy: "0", Revision: badPredRev, Item: 2}
		startNode := NodeRevision{ID: ID{Node: "0", Copy: "0", Revision: 1, Item: 2}, Predecessor: &pred}
		if _, _, wErr := tx2.walkPredecessors(ctx, startNode, 2); !errors.Is(wErr, svn.ErrFSCorrupt) {
			t.Fatalf("walkPredecessors(predRev=%d) = %v, want ErrFSCorrupt", badPredRev, wErr)
		}
	}

	// 4. countMergeinfo rejects negative and MaxInt64-overflowing counts cleanly.
	builder := &commitBuilder{
		transaction: tx2,
		revision:    2,
		nodes:       make(map[*txnNode]*commitNode),
	}
	negNode := &txnNode{kind: svn.NodeFile, baseNode: NodeRevision{MergeinfoCount: -1}}
	if cErr := builder.countMergeinfo(ctx, negNode, &commitNode{}); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("countMergeinfo(negative) = %v, want ErrFSCorrupt", cErr)
	}
	overflowNode := &txnNode{
		kind:          svn.NodeDir,
		propsModified: true,
		properties:    svn.Props{props.Mergeinfo: []byte("/trunk:1\n")},
		baseNode:      NodeRevision{MergeinfoCount: math.MaxInt64, MergeinfoHere: false},
	}
	if cErr := builder.countMergeinfo(ctx, overflowNode, &commitNode{}); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("countMergeinfo(MaxInt64+1) = %v, want ErrFSCorrupt", cErr)
	}
	if _, aErr := addCheckedMergeinfoCount(math.MaxInt64, 1); !errors.Is(aErr, svn.ErrFSCorrupt) {
		t.Fatalf("addCheckedMergeinfoCount(MaxInt64, 1) = %v, want ErrFSCorrupt", aErr)
	}
}
