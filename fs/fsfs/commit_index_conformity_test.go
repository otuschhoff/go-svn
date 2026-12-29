package fsfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitIndexBoundsZeroDataSizeAndOverflowGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. appendEncodedP2L with dataSize == 0 and pageSize == 1 must emit 1 page
	// (matching Apache index.c:2007) rather than underflowing (0-1)/1+1 == 0.
	var p2lZero bytes.Buffer
	if _, err := appendEncodedP2L(&p2lZero, 1, 0, nil, 1); err != nil {
		t.Fatalf("appendEncodedP2L(dataSize=0, pageSize=1) = %v", err)
	}
	raw := p2lZero.Bytes()
	if !bytes.HasPrefix(raw, []byte("P2L-INDEX\n")) {
		t.Fatalf("missing P2L-INDEX header: %q", raw)
	}
	r := bytes.NewReader(raw[len("P2L-INDEX\n"):])
	firstRev, _ := binary.ReadUvarint(r)
	fileSize, _ := binary.ReadUvarint(r)
	pSize, _ := binary.ReadUvarint(r)
	pageCount, err := binary.ReadUvarint(r)
	if err != nil || firstRev != 1 || fileSize != 0 || pSize != 1 || pageCount != 1 {
		t.Fatalf("zero-data P2L header = (rev=%d, size=%d, pageSize=%d, pages=%d, err=%v), want (1, 0, 1, 1, nil)",
			firstRev, fileSize, pSize, pageCount, err)
	}

	// 2. Invalid pageSize / dataSize and overflowing entry.item / entry.kind fail closed.
	var scratch bytes.Buffer
	if _, err = appendEncodedL2P(&scratch, 1, map[int64]int64{1: 0}, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedL2P(pageSize=0) = %v, want ErrFSCorrupt", err)
	}
	if _, err = appendEncodedP2L(&scratch, 1, -1, nil, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedP2L(dataSize=-1) = %v, want ErrFSCorrupt", err)
	}
	if _, err = appendEncodedP2L(&scratch, 1, 10, []p2lEntry{{
		offset: 0, size: 10, kind: p2lNodeRevision, item: (math.MaxInt64 >> p2lItemShift) + 1, revision: 1,
	}}, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("appendEncodedP2L(item overflow) = %v, want ErrFSCorrupt", err)
	}
	for _, badKind := range []uint64{p2lChanges + 1, 99} {
		if _, err = appendEncodedP2L(&scratch, 1, 10, []p2lEntry{{
			offset: 0, size: 10, kind: badKind, item: 1, revision: 1,
		}}, 1024); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("appendEncodedP2L(kind=%d) = %v, want ErrFSCorrupt", badKind, err)
		}
	}

	// 3. permanentIDPart guards invalid base-36 and uint64 addition overflow on legacy start != 0.
	builder := &commitBuilder{revision: 5}
	if got, pErr := builder.permanentIDPart("_a", 0); pErr != nil || got != "a-5" {
		t.Fatalf("permanentIDPart(modern) = (%q, %v), want ('a-5', nil)", got, pErr)
	}
	if _, pErr := builder.permanentIDPart("_5", math.MaxUint64-2); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("permanentIDPart(uint64 overflow) = %v, want ErrFSCorrupt", pErr)
	}
	if _, pErr := builder.permanentIDPart("_!bad", 10); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("permanentIDPart(invalid base-36) = %v, want ErrFSCorrupt", pErr)
	}

	// 4. commitBuilder.buildNode rejects corrupt MaxInt64 / negative predecessor counts,
	// and commitBuilder.nodeRecord round-trips cleanly via parseNodeRevision.
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txHandle, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txHandle.(*Transaction)
	defer func() { _ = tx.Abort(ctx) }()

	cb := &commitBuilder{transaction: tx, revision: 1, nodes: make(map[*txnNode]*commitNode)}
	for _, badCount := range []int64{math.MaxInt64, -1} {
		badNode := &txnNode{
			kind:        svn.NodeFile,
			createdPath: "/bad.txt",
			copyFromRev: svn.InvalidRevnum,
			baseNode:    NodeRevision{ID: ID{Node: "1", Copy: "0", Revision: 0, Item: 2}, Kind: svn.NodeFile, Count: badCount},
		}
		if bErr := cb.buildNode(ctx, badNode); !errors.Is(bErr, svn.ErrFSCorrupt) {
			t.Fatalf("buildNode(count=%d) = %v, want ErrFSCorrupt", badCount, bErr)
		}
	}

	validNode := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/a.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:           ID{Node: "1a", Copy: "0", Revision: 0, Item: 3},
			Kind:         svn.NodeFile,
			Count:        4,
			CopyRootRev:  0,
			CopyRootPath: "/trunk",
		},
	}
	validInfo := &commitNode{
		id: ID{Node: "1a", Copy: "0", Revision: 1, Item: 5},
		text: &Representation{
			Revision: 1, Item: 4, Length: 10, ExpandedSize: 10,
			MD5: "098f6bcd4621d373cade4e832627b4f6", SHA1: "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3", Uniquifier: "0-0/_1",
		},
		properties: &Representation{
			Revision: 1, Item: 6, Length: 4, ExpandedSize: 4,
			MD5: "098f6bcd4621d373cade4e832627b4f6", SHA1: "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		},
		mergeinfoCount: 1,
		mergeinfoHere:  true,
	}
	parsed, err := parseNodeRevision(cb.nodeRecord(validNode, validInfo))
	if err != nil {
		t.Fatalf("parseNodeRevision(commit nodeRecord) = %v", err)
	}
	// Format 8 strips SHA1 on property representations in nodeRecord.
	if parsed.ID != validInfo.id || parsed.Count != 5 || parsed.Properties == nil || parsed.Properties.SHA1 != "" {
		t.Fatalf("parsed commit nodeRecord = %+v, props=%+v", parsed, parsed.Properties)
	}
}
