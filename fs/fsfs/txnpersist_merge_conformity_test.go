package fsfs

import (
	"bytes"
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestNodeRecordRoundTripAndCorruptPredecessorCountBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txnHandle, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txn := txnHandle.(*Transaction)
	defer func() { _ = txn.Abort(ctx) }()

	// 1. Modified existing file node with copyroot, mergeinfo, 7-field text rep, and wildcard props rep.
	modifiedNode := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/pkg/file.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:                ID{Node: "2a", Copy: "0", Revision: 5, Item: 11},
			Kind:              svn.NodeFile,
			Count:             9,
			CopyRootRev:       3,
			CopyRootPath:      "/trunk",
			MergeinfoCount:    4,
			MergeinfoHere:     true,
			HasMergeinfoCount: true,
		},
	}
	textRep := &Representation{
		Revision:     5,
		Item:         10,
		Length:       120,
		ExpandedSize: 300,
		MD5:          "098f6bcd4621d373cade4e832627b4f6",
		SHA1:         "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		Uniquifier:   "5-a/_2",
	}
	wildcardProps := &Representation{
		Revision:     4,
		Item:         7,
		Length:       20,
		ExpandedSize: 20,
		MD5:          "", // normalized wildcard MD5 must serialize as 32 zeros
	}
	rawModified := txn.nodeRecord(modifiedNode, textRep, wildcardProps)
	parsedModified, err := readNodeRevision(rawModified, txn.name)
	if err != nil {
		t.Fatalf("readNodeRevision(modifiedNode) = %v\nraw:\n%s", err, rawModified)
	}
	if parsedModified.Count != 10 || !parsedModified.MergeinfoHere || parsedModified.MergeinfoCount != 4 {
		t.Fatalf("parsedModified = %+v", parsedModified)
	}
	if parsedModified.CopyRootRev != 3 || parsedModified.CopyRootPath != "/trunk" {
		t.Fatalf("parsedModified copyroot = (%d, %q)", parsedModified.CopyRootRev, parsedModified.CopyRootPath)
	}
	if parsedModified.Properties == nil || parsedModified.Properties.MD5 != "" {
		t.Fatalf("expected wildcard props MD5 to round-trip to empty, got %+v", parsedModified.Properties)
	}

	// 2. Copied directory node with copyfrom and mutable children/props (-1).
	copiedNode := &txnNode{
		kind:          svn.NodeDir,
		createdPath:   "/branches/b1",
		newNode:       true,
		temporaryID:   "_3",
		mutableCopy:   "_1",
		childrenReady: true,
		propsModified: true,
		copyFromRev:   5,
		copyFromPath:  "/trunk",
	}
	rawCopied := txn.nodeRecord(copiedNode, nil, &Representation{Revision: -1})
	parsedCopied, err := readNodeRevision(rawCopied, txn.name)
	if err != nil {
		t.Fatalf("readNodeRevision(copiedNode) = %v\nraw:\n%s", err, rawCopied)
	}
	if parsedCopied.CopyFromRev != 5 || parsedCopied.CopyFromPath != "/trunk" || parsedCopied.Count != 0 {
		t.Fatalf("parsedCopied = %+v", parsedCopied)
	}

	// 3. Corrupt MaxInt64 or negative baseNode.Count is rejected before +1 overflow.
	for _, badCount := range []int64{math.MaxInt64, -1, math.MinInt64} {
		corrupt := &txnNode{
			kind:        svn.NodeFile,
			createdPath: "/corrupt.txt",
			copyFromRev: svn.InvalidRevnum,
			baseNode: NodeRevision{
				ID:    ID{Node: "1", Copy: "0", Revision: 0, Item: 2},
				Kind:  svn.NodeFile,
				Count: badCount,
			},
		}
		if _, baseErr := txn.deltaBase(ctx, corrupt, false); !errors.Is(baseErr, svn.ErrFSCorrupt) {
			t.Fatalf("deltaBase(count=%d) = %v, want ErrFSCorrupt", badCount, baseErr)
		}
		if putErr := txn.putNode(corrupt, false); !errors.Is(putErr, svn.ErrFSCorrupt) {
			t.Fatalf("putNode(count=%d) = %v, want ErrFSCorrupt", badCount, putErr)
		}
	}
}

func TestMergeYoungestMultiRevisionAutoMergeAndConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /shared/a.txt and /shared/b.txt (using CompressionNone to exercise
	// pooled plain writeRepPayload).
	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/shared"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/shared/a.txt", "/shared/b.txt"} {
		if mkErr := r1.MakeFile(ctx, p); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := r1.ApplyText(ctx, p, bytes.NewReader([]byte("seed\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Open long-lived txnA based on r1, while 4 upstream commits (r2..r5) land
	// non-conflicting files and directory properties.
	txnA, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rootA, err := txnA.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rootA.ApplyText(ctx, "/shared/a.txt", bytes.NewReader([]byte("from-txnA\n"))); err != nil {
		t.Fatal(err)
	}

	for step := range 4 {
		head, yErr := fsys.YoungestRevision(ctx)
		if yErr != nil {
			t.Fatal(yErr)
		}
		tu, uErr := fsys.BeginTxn(ctx, head)
		if uErr != nil {
			t.Fatal(uErr)
		}
		ru, rErr := tu.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		upPath := "/shared/up" + strconv.Itoa(step) + ".txt"
		if err = ru.MakeFile(ctx, upPath); err != nil {
			t.Fatal(err)
		}
		if err = ru.ApplyText(ctx, upPath, bytes.NewReader([]byte("upstream\n"))); err != nil {
			t.Fatal(err)
		}
		if step == 2 {
			// Property modification on /shared/a.txt does NOT conflict with txnA's text-only edit.
			if err = ru.ChangeNodeProp(ctx, "/shared/a.txt", "svn:eol-style", []byte("native")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tu.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	revA, err := txnA.Commit(ctx, nil, false)
	if err != nil || revA != 6 {
		t.Fatalf("auto-merged txnA Commit = (%d, %v), want (6, nil)", revA, err)
	}

	// Conflicting concurrent text edit on /shared/b.txt returns ErrFSConflict.
	txnConflict, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnConflict.Abort(ctx) }()
	rc, err := txnConflict.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rc.ApplyText(ctx, "/shared/b.txt", bytes.NewReader([]byte("local\n"))); err != nil {
		t.Fatal(err)
	}
	tu2, err := fsys.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	ru2, err := tu2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = ru2.ApplyText(ctx, "/shared/b.txt", bytes.NewReader([]byte("upstream\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tu2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = txnConflict.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) {
		t.Fatalf("conflicting Commit = %v, want ErrFSConflict", err)
	}
}
