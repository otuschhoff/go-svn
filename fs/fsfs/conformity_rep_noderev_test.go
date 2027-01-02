package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// --- delta_cycle_conformity_test.go ---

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
		properties:    svn.Props{svnprops.Mergeinfo: []byte("/trunk:1\n")},
		baseNode:      NodeRevision{MergeinfoCount: math.MaxInt64, MergeinfoHere: false},
	}
	if cErr := builder.countMergeinfo(ctx, overflowNode, &commitNode{}); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("countMergeinfo(MaxInt64+1) = %v, want ErrFSCorrupt", cErr)
	}
	if _, aErr := addCheckedMergeinfoCount(math.MaxInt64, 1); !errors.Is(aErr, svn.ErrFSCorrupt) {
		t.Fatalf("addCheckedMergeinfoCount(MaxInt64, 1) = %v, want ErrFSCorrupt", aErr)
	}
}

// --- lowlevel_conformity_test.go ---

type sliceTestWindowReader struct {
	windows []*delta.Window
	idx     int
}

func (r *sliceTestWindowReader) NextWindow() (*delta.Window, error) {
	if r.idx >= len(r.windows) {
		return nil, io.EOF
	}
	w := r.windows[r.idx]
	r.idx++
	return w, nil
}

func TestNodeRevisionFreshTxnRootNULAndHeaderBounds(t *testing.T) {
	t.Parallel()

	// Apache Subversion 1.15.0 libsvn_fs_fs/low_level.c:66,560:
	// "is-fresh-txn-root: y" is recognized without allocating unknown-header maps.
	freshRaw := []byte("id: 0.0.t1-a\ntype: dir\npred: 0.0.r0/2\ncount: 1\ntext: -1\ncpath: /\ncopyroot: 0 /\nis-fresh-txn-root: y\nminfo-here: \n\n")
	node, err := readNodeRevision(freshRaw, "1-a")
	if err != nil {
		t.Fatalf("readNodeRevision(is-fresh-txn-root) = %v", err)
	}
	if !node.IsFreshTxnRoot || !node.MergeinfoHere || node.CopyRootPath != "/" {
		t.Fatalf("parsed node = %+v", node)
	}

	// Duplicate headers (including empty-value minfo-here, is-fresh-txn-root,
	// count, or unknown headers) and NUL bytes must fail with ErrFSCorrupt.
	badInputs := []struct {
		name string
		raw  string
	}{
		{"dup_minfo_here", "id: 0.0.r1/2\ntype: dir\ncpath: /\nminfo-here: \nminfo-here: \n\n"},
		{"dup_fresh_txn_root", "id: 0.0.t1-a\ntype: dir\ncpath: /\nis-fresh-txn-root: y\nis-fresh-txn-root: y\n\n"},
		{"dup_empty_unknown", "id: 0.0.r1/2\ntype: dir\ncpath: /\nx-ext: \nx-ext: \n\n"},
		{"dup_empty_count", "id: 0.0.r1/2\ntype: dir\ncpath: /\ncount: \ncount: 0\n\n"},
		{"plus_prefixed_count", "id: 0.0.r1/2\ntype: dir\ncpath: /\ncount: +1\n\n"},
		{"nul_in_header", "id: 0.0.r1/2\ntype: dir\ncpath: /a\x00b\n\n"},
		{"empty_header_name", "id: 0.0.r1/2\ntype: dir\ncpath: /\n: val\n\n"},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, parseErr := readNodeRevision([]byte(tc.raw), "1-a"); !errors.Is(parseErr, svn.ErrFSCorrupt) {
				t.Fatalf("readNodeRevision(%s) = %v, want ErrFSCorrupt", tc.name, parseErr)
			}
		})
	}

	// Unknown headers beyond maxUnknownNodeRevHeaders (64) are rejected cleanly.
	var tooMany bytes.Buffer
	tooMany.WriteString("id: 0.0.r1/2\ntype: dir\ncpath: /\n")
	for i := range maxUnknownNodeRevHeaders + 1 {
		tooMany.WriteString("x-unknown-")
		tooMany.WriteString(strconv.Itoa(i))
		tooMany.WriteString(": v\n")
	}
	tooMany.WriteByte('\n')
	if _, err = parseNodeRevision(tooMany.Bytes()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("parseNodeRevision(>64 unknown headers) = %v, want ErrFSCorrupt", err)
	}
}

func TestWildcardZeroChecksumsAndRepStreamWindowBounds(t *testing.T) {
	t.Parallel()

	// Apache Subversion 1.15.0 libsvn_subr/checksum.c:218-246 treats all-zero
	// hex digests as wildcard/unknown checksums.
	const (
		zeroMD5  = "00000000000000000000000000000000"
		zeroSHA1 = "0000000000000000000000000000000000000000"
	)
	rep, err := readRepresentationBytes([]byte("1 2 5 5 "+zeroMD5+" "+zeroSHA1+" 1-0/_2"), false)
	if err != nil {
		t.Fatalf("readRepresentationBytes(all-zero digests) = %v", err)
	}
	if rep.MD5 != "" || rep.SHA1 != "" || rep.Uniquifier != "1-0/_2" {
		t.Fatalf("parsed wildcard rep = %+v, want empty MD5/SHA1 and uniquifier 1-0/_2", rep)
	}
	if formatted := formatRepresentation(rep); formatted != "1 2 5 5 "+zeroMD5+" - 1-0/_2" {
		t.Fatalf("formatRepresentation(wildcard rep) = %q", formatted)
	}

	// baseStream.Read succeeds both for normalized wildcard reps and directly
	// constructed reps carrying literal all-zero MD5/SHA1 digests.
	payload := []byte("hello")
	directZeroRep := *rep
	directZeroRep.MD5 = zeroMD5
	directZeroRep.SHA1 = zeroSHA1
	for _, r := range []*Representation{rep, &directZeroRep} {
		s := &baseStream{
			ctx: t.Context(),
			header: representationHeader{
				plain:  true,
				data:   bytes.NewReader(payload),
				close:  func() error { return nil },
				finish: func() error { return nil },
			},
		}
		s.verify(r)
		got, readErr := io.ReadAll(s)
		if readErr != nil || !bytes.Equal(got, payload) {
			t.Fatalf("ReadAll(wildcard rep=%+v) = (%q, %v), want (%q, nil)", r, got, readErr, payload)
		}
	}

	// Non-zero mismatched MD5 still fails with ErrChecksumMismatch.
	badRep := *rep
	badRep.MD5 = "10000000000000000000000000000000"
	sBad := &baseStream{
		ctx: t.Context(),
		header: representationHeader{
			plain:  true,
			data:   bytes.NewReader(payload),
			close:  func() error { return nil },
			finish: func() error { return nil },
		},
	}
	sBad.verify(&badRep)
	if _, err = io.ReadAll(sBad); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("ReadAll(non-zero bad MD5) = %v, want ErrChecksumMismatch", err)
	}

	// Malformed single-op Window from a custom WindowReader (including
	// Offset=math.MaxInt addition overflow) never panics on slice bounds in
	// baseStream.next; it falls through to ApplyWindowInto and returns
	// ErrSvndiffInvalidOps.
	for _, badWin := range []*delta.Window{
		{
			TargetLength: 4,
			Ops:          []delta.Op{{Kind: delta.OpNew, Offset: 2, Length: 4}},
			NewData:      []byte("abcd"),
		},
		{
			SourceLength: 4,
			TargetLength: 4,
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: 2, Length: 4}},
		},
		{
			TargetLength: 1,
			Ops:          []delta.Op{{Kind: delta.OpNew, Offset: math.MaxInt, Length: 1}},
			NewData:      []byte("a"),
		},
		{
			SourceLength: 4,
			TargetLength: 1,
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: math.MaxInt, Length: 1}},
		},
		{
			TargetLength: 0,
			Ops:          []delta.Op{{Kind: delta.OpNew, Offset: math.MaxInt, Length: 0}},
			NewData:      []byte("a"),
		},
		{
			SourceLength: 4,
			TargetLength: 0,
			Ops:          []delta.Op{{Kind: delta.OpSource, Offset: math.MaxInt, Length: 0}},
		},
	} {
		parent := &baseStream{
			ctx: t.Context(),
			header: representationHeader{
				plain:  true,
				data:   strings.NewReader("base"),
				close:  func() error { return nil },
				finish: func() error { return nil },
			},
		}
		top := &baseStream{
			ctx:     t.Context(),
			header:  representationHeader{close: func() error { return nil }, finish: func() error { return nil }},
			windows: &sliceTestWindowReader{windows: []*delta.Window{badWin}},
			parent:  parent,
		}
		if _, winErr := top.NextWindow(); !errors.Is(winErr, svn.ErrSvndiffInvalidOps) {
			t.Fatalf("NextWindow(out-of-bounds single op %+v) = %v, want ErrSvndiffInvalidOps", badWin.Ops[0], winErr)
		}
	}
}

func TestWildcardZeroChecksumsEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("wildcard-checksum-end-to-end-payload\n")
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	md5Hex := hex.EncodeToString(wantMD5[:])
	sha1Hex := hex.EncodeToString(wantSHA1[:])

	txn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/file.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/file.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, fsys)

	// Patch stored MD5 and SHA1 in r1 to Apache SVN all-zero wildcard digests
	// (same byte length, preserving physical addressing offsets).
	repoRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, repoRoot) })
	rawRev, err := repoRoot.ReadFile("db/revs/0/1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawRev, []byte(md5Hex)) || !bytes.Contains(rawRev, []byte(sha1Hex)) {
		t.Fatalf("expected r1 revision file to contain stored MD5 %s and SHA1 %s", md5Hex, sha1Hex)
	}
	patched := bytes.ReplaceAll(rawRev, []byte(md5Hex), []byte(zeroMD5Hex))
	patched = bytes.ReplaceAll(patched, []byte(sha1Hex), []byte("0000000000000000000000000000000000000000"))
	if err = repoRoot.Chmod("db/revs/0/1", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.WriteFile("db/revs/0/1", patched, 0o600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	root, err := reopened.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var gotData bytes.Buffer
	if err = root.FileContents(ctx, "/file.txt", &gotData); err != nil {
		t.Fatalf("FileContents(wildcard digests) = %v", err)
	}
	if !bytes.Equal(gotData.Bytes(), payload) {
		t.Fatalf("FileContents = %q, want %q", gotData.Bytes(), payload)
	}

	// Root.FileChecksum must compute real checksums rather than returning all-zero digests.
	gotMD5, err := root.FileChecksum(ctx, "/file.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("Root.FileChecksum(MD5) = (%v, %v), want %s", gotMD5, err, md5Hex)
	}
	gotSHA1, err := root.FileChecksum(ctx, "/file.txt", svn.ChecksumSHA1)
	if err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("Root.FileChecksum(SHA1) = (%v, %v), want %s", gotSHA1, err, sha1Hex)
	}

	// TxnRoot.FileChecksum must also compute real checksums on inherited wildcard reps,
	// and copying the node into a new commit must round-trip cleanly via formatRepresentation.
	txn2, err := reopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	tr2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, ok := tr2.(*TxnRoot)
	if !ok {
		t.Fatalf("txn2.Root type = %T, want *TxnRoot", tr2)
	}
	txnMD5, err := txnRoot.FileChecksum(ctx, "/file.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(txnMD5.Digest, wantMD5[:]) {
		t.Fatalf("TxnRoot.FileChecksum(MD5) = (%v, %v), want %s", txnMD5, err, md5Hex)
	}
	txnSHA1, err := txnRoot.FileChecksum(ctx, "/file.txt", svn.ChecksumSHA1)
	if err != nil || !bytes.Equal(txnSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("TxnRoot.FileChecksum(SHA1) = (%v, %v), want %s", txnSHA1, err, sha1Hex)
	}
	if err = tr2.Copy(ctx, 1, "/file.txt", "/copy.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(copy of wildcard-checksum file) = %v", err)
	}

	root2, err := reopened.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	copyMD5, err := root2.FileChecksum(ctx, "/copy.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(copyMD5.Digest, wantMD5[:]) {
		t.Fatalf("Root(r2).FileChecksum(/copy.txt, MD5) = (%v, %v), want %s", copyMD5, err, md5Hex)
	}

	// OpenTxn with a mutable file representation carrying an all-zero wildcard
	// MD5 ("text: -1 <off> <len> <size> 0000...0000") must succeed and compute
	// the real digest, whereas a bare "text: -1" placeholder on a file must
	// still fail with ErrFSCorrupt.
	txn3, err := reopened.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	tr3, err := txn3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mutPayload := []byte("mutable-wildcard-md5-payload\n")
	mutMD5 := md5.Sum(mutPayload)
	mutMD5Hex := hex.EncodeToString(mutMD5[:])
	if err = tr3.MakeFile(ctx, "/mut.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr3.ApplyText(ctx, "/mut.txt", bytes.NewReader(mutPayload)); err != nil {
		t.Fatal(err)
	}
	txnDirRel := "db/transactions/" + txn3.Name() + ".txn"
	mutNodeRel := txnDirRel + "/node._0.0"
	rawMutNode, err := repoRoot.ReadFile(mutNodeRel)
	if err != nil {
		t.Fatal(err)
	}
	patchedMutNode := bytes.ReplaceAll(rawMutNode, []byte(mutMD5Hex), []byte(zeroMD5Hex))
	if bytes.Equal(patchedMutNode, rawMutNode) {
		t.Fatalf("expected mutable node file to contain %s:\n%s", mutMD5Hex, rawMutNode)
	}
	if err = repoRoot.WriteFile(mutNodeRel, patchedMutNode, 0o600); err != nil {
		t.Fatal(err)
	}

	resumed, err := reopened.OpenTxn(ctx, txn3.Name())
	if err != nil {
		t.Fatalf("OpenTxn(mutable wildcard MD5) = %v", err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var resumedData bytes.Buffer
	if err = resumedRoot.FileContents(ctx, "/mut.txt", &resumedData); err != nil || !bytes.Equal(resumedData.Bytes(), mutPayload) {
		t.Fatalf("OpenTxn FileContents = (%q, %v), want %q", resumedData.Bytes(), err, mutPayload)
	}
	resumedSum, err := resumedRoot.(*TxnRoot).FileChecksum(ctx, "/mut.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(resumedSum.Digest, mutMD5[:]) {
		t.Fatalf("OpenTxn FileChecksum(MD5) = (%v, %v), want %s", resumedSum, err, mutMD5Hex)
	}

	// Replace text header with bare "text: -1" placeholder on the file node -> ErrFSCorrupt.
	lines := bytes.Split(patchedMutNode, []byte("\n"))
	for i, l := range lines {
		if bytes.HasPrefix(l, []byte("text: ")) {
			lines[i] = []byte("text: -1")
		}
	}
	if err = repoRoot.WriteFile(mutNodeRel, bytes.Join(lines, []byte("\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.OpenTxn(ctx, txn3.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(bare text: -1 on file) = %v, want ErrFSCorrupt", err)
	}
	if err = txn3.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestOpenTxnMutableWildcardAndBarePlaceholder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	payload := []byte("mutable-wildcard-txn-payload\n")
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	md5Hex := hex.EncodeToString(wantMD5[:])
	sha1Hex := hex.EncodeToString(wantSHA1[:])

	txn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txnName := txn.Name()
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/mut.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/mut.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}

	// Locate the persisted mutable node record for /mut.txt inside db/transactions/<txnName>.txn.
	txnRelDir := filepath.Join("db", "transactions", txnName+".txn")
	repoRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, repoRoot) })
	entries, err := os.ReadDir(filepath.Join(dir, txnRelDir))
	if err != nil {
		t.Fatal(err)
	}
	var fileNodeRel string
	var origNodeBytes []byte
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "node.") || strings.Contains(name, ".children") || strings.Contains(name, ".props") {
			continue
		}
		rel := filepath.Join(txnRelDir, name)
		data, rErr := repoRoot.ReadFile(rel)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if bytes.Contains(data, []byte("cpath: /mut.txt\n")) {
			fileNodeRel = rel
			origNodeBytes = data
			break
		}
	}
	if fileNodeRel == "" {
		t.Fatalf("could not find persisted txn node record for /mut.txt in %s", txnRelDir)
	}

	// 1) Bare "text: -1" placeholder on a file node must still be rejected by OpenTxn.
	textStart := bytes.Index(origNodeBytes, []byte("text: "))
	if textStart < 0 {
		t.Fatalf("missing text header in %q", origNodeBytes)
	}
	textEnd := bytes.IndexByte(origNodeBytes[textStart:], '\n')
	if textEnd < 0 {
		t.Fatalf("unterminated text header in %q", origNodeBytes)
	}
	barePlaceholder := append(append([]byte(nil), origNodeBytes[:textStart]...), []byte("text: -1")...)
	barePlaceholder = append(barePlaceholder, origNodeBytes[textStart+textEnd:]...)
	if err = repoRoot.WriteFile(fileNodeRel, barePlaceholder, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, txnName); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(bare file text: -1) = %v, want ErrFSCorrupt", err)
	}

	// 2) Full mutable representation with all-zero wildcard MD5/SHA1 must restore
	// cleanly via OpenTxn, compute real checksums, and commit without error.
	wildcardNode := bytes.ReplaceAll(origNodeBytes, []byte(md5Hex), []byte(zeroMD5Hex))
	wildcardNode = bytes.ReplaceAll(wildcardNode, []byte(sha1Hex), []byte("0000000000000000000000000000000000000000"))
	if bytes.Equal(wildcardNode, origNodeBytes) {
		t.Fatalf("expected mutable node record to contain stored MD5 %s", md5Hex)
	}
	if err = repoRoot.WriteFile(fileNodeRel, wildcardNode, 0o600); err != nil {
		t.Fatal(err)
	}
	reopenedTxn, err := fsys.OpenTxn(ctx, txnName)
	if err != nil {
		t.Fatalf("OpenTxn(mutable wildcard rep) = %v", err)
	}
	reopenedRoot, err := reopenedTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, ok := reopenedRoot.(*TxnRoot)
	if !ok {
		t.Fatalf("reopenedTxn.Root type = %T, want *TxnRoot", reopenedRoot)
	}
	gotMD5, err := txnRoot.FileChecksum(ctx, "/mut.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("reopened TxnRoot.FileChecksum(MD5) = (%v, %v), want %s", gotMD5, err, md5Hex)
	}
	gotSHA1, err := txnRoot.FileChecksum(ctx, "/mut.txt", svn.ChecksumSHA1)
	if err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("reopened TxnRoot.FileChecksum(SHA1) = (%v, %v), want %s", gotSHA1, err, sha1Hex)
	}
	rev, err := reopenedTxn.Commit(ctx, nil, false)
	if err != nil || rev != 1 {
		t.Fatalf("Commit(reopened mutable wildcard txn) = (%d, %v), want (1, nil)", rev, err)
	}
	rev1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var gotBuf bytes.Buffer
	if err = rev1.FileContents(ctx, "/mut.txt", &gotBuf); err != nil || !bytes.Equal(gotBuf.Bytes(), payload) {
		t.Fatalf("RevisionRoot(1).FileContents(/mut.txt) = (%q, %v), want (%q, nil)", gotBuf.Bytes(), err, payload)
	}
}

func TestParseIDAndChangesStrictValidation(t *testing.T) {
	t.Parallel()

	for _, badID := range []string{
		"",
		".0.r1/1",
		"0..r1/1",
		"0.0.r+1/1",
		"0.0.r1/+1",
		"0 .0.r1/1",
		"0.0\x00.r1/1",
		"0.0.r9223372036854775808/1",
	} {
		if _, err := ParseID(badID); !errors.Is(err, svn.ErrFSGeneral) {
			t.Fatalf("ParseID(%q) = %v, want ErrFSGeneral", badID, err)
		}
	}

	id := ID{Node: "1a4", Copy: "0", Revision: 14829, Item: 97}
	roundTrip, err := ParseID(id.String())
	if err != nil || roundTrip != id {
		t.Fatalf("ParseID(id.String()) = (%+v, %v), want %+v", roundTrip, err, id)
	}

	// parseChanges rejects empty node IDs and NUL bytes while parsing valid
	// format-7+ and pre-format-7 records cleanly.
	for _, badChanges := range []string{
		" modify-file true false false /a\n\n",
		"1.0.r1/2 modify-file true false false /a\x00b\n\n",
		"1.0.r1/2 modify-file true false /a", // missing copyfrom line
	} {
		if _, err = parseChanges([]byte(badChanges)); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseChanges(%q) = %v, want ErrFSCorrupt", badChanges, err)
		}
	}
}

// --- noderev_id_conformity_test.go ---

func TestNodeRevisionOnDiskIDAndUniquifierErrFSCorruptConformity(t *testing.T) {
	t.Parallel()

	// Public ParseID and parseIDBytes continue to return ErrFSGeneral (svn_fs_parse_id).
	for _, bad := range []string{"", "0.0", "0.0.1/2", "0.0.r1/", "0.0.r-1/2", "0.0.r1/2/3"} {
		if _, err := ParseID(bad); !errors.Is(err, svn.ErrFSGeneral) {
			t.Fatalf("ParseID(%q) = %v, want ErrFSGeneral", bad, err)
		}
		if _, err := parseIDBytes([]byte(bad)); !errors.Is(err, svn.ErrFSGeneral) {
			t.Fatalf("parseIDBytes(%q) = %v, want ErrFSGeneral", bad, err)
		}
		if _, err := parseDiskIDBytes([]byte(bad)); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseDiskIDBytes(%q) = %v, want ErrFSCorrupt", bad, err)
		}
	}

	// On-disk committed and mutable NodeRevisions must report ErrFSCorrupt on
	// missing/malformed id:, pred:, or representation uniquifiers (low_level.c).
	corruptRecords := []struct {
		name string
		txn  string
		raw  string
	}{
		{
			name: "missing_id_committed",
			raw:  "type: dir\ncpath: /\n\n",
		},
		{
			name: "malformed_id_committed",
			raw:  "id: not-an-id\ntype: dir\ncpath: /\n\n",
		},
		{
			name: "malformed_committed_id_in_mutable_txn",
			txn:  "1-0",
			raw:  "id: bad.id\ntype: dir\ncpath: /\n\n",
		},
		{
			name: "malformed_pred_committed",
			raw:  "id: 0.0.r1/2\ntype: dir\npred: bad-pred\ncpath: /\n\n",
		},
		{
			name: "malformed_pred_mutable",
			txn:  "1-0",
			raw:  "id: 0.0.t1-0\ntype: dir\npred: 0.0.x1/2\ncpath: /\n\n",
		},
		{
			name: "non_ascii_uniquifier",
			raw:  "id: 1-1.0.r1/4\ntype: file\ncpath: /f\ntext: 1 0 4 4 0123456789abcdef0123456789abcdef 0123456789abcdef0123456789abcdef01234567 1-1/\xff\n\n",
		},
		{
			name: "del_byte_uniquifier",
			raw:  "id: 1-1.0.r1/4\ntype: file\ncpath: /f\ntext: 1 0 4 4 0123456789abcdef0123456789abcdef 0123456789abcdef0123456789abcdef01234567 1-1/\x7f\n\n",
		},
	}

	for _, tc := range corruptRecords {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := readNodeRevision([]byte(tc.raw), tc.txn)
			if !errors.Is(err, svn.ErrFSCorrupt) {
				t.Fatalf("readNodeRevision(%s) error = %v, want ErrFSCorrupt", tc.name, err)
			}
		})
	}
}

func TestRepresentationUppercaseHexCanonicalizedToLowercase(t *testing.T) {
	t.Parallel()

	rawUpper := []byte(
		"id: 1-1.0.r2/10\n" +
			"type: file\n" +
			"cpath: /trunk/file.txt\n" +
			"text: 2 0 12 5 5EB63BBBE01EEED093CB22BB8F5ACDC3 2AAE6C35C94FCFFB415DBE95F408B9CE91EE846E 2-1/_0\n" +
			"props: 2 20 4 4 D41D8CD98F00B204E9800998ECF8427E DA39A3EE5E6B4B0D3255BFEF95601890AFD80709 -\n\n",
	)

	node, err := parseNodeRevision(rawUpper)
	if err != nil {
		t.Fatalf("parseNodeRevision: %v", err)
	}
	if want := "5eb63bbbe01eeed093cb22bb8f5acdc3"; node.Text.MD5 != want {
		t.Fatalf("Text.MD5 = %q, want %q", node.Text.MD5, want)
	}
	if want := "2aae6c35c94fcffb415dbe95f408b9ce91ee846e"; node.Text.SHA1 != want {
		t.Fatalf("Text.SHA1 = %q, want %q", node.Text.SHA1, want)
	}
	if want := "d41d8cd98f00b204e9800998ecf8427e"; node.Properties.MD5 != want {
		t.Fatalf("Properties.MD5 = %q, want %q", node.Properties.MD5, want)
	}
	if want := "da39a3ee5e6b4b0d3255bfef95601890afd80709"; node.Properties.SHA1 != want {
		t.Fatalf("Properties.SHA1 = %q, want %q", node.Properties.SHA1, want)
	}

	lowerRep := Representation{
		Revision:     2,
		Item:         0,
		Length:       12,
		ExpandedSize: 5,
		MD5:          "5eb63bbbe01eeed093cb22bb8f5acdc3",
		SHA1:         "2aae6c35c94fcffb415dbe95f408b9ce91ee846e",
		Uniquifier:   "2-1/_0",
	}
	gotKey := repKey{repo: "r", rep: *node.Text}
	wantKey := repKey{repo: "r", rep: lowerRep}
	if gotKey != wantKey {
		t.Fatalf("repKey mismatch between canonicalized %+v and lowercase %+v", *node.Text, lowerRep)
	}
}

func TestCanonicalAbsolutePathParityAndZeroAllocs(t *testing.T) {
	cases := []string{
		"",
		"/",
		"//",
		"/a",
		"/a/",
		"/a//b",
		"/.",
		"/..",
		"/a/.",
		"/a/..",
		"/a/./b",
		"/a/../b",
		"/.hidden/..dots/file.go",
		"/trunk/subversion/libsvn_fs_fs/low_level.c",
		"/pre12\ttab/file",
		"relative/path",
		"/nul\x00byte",
	}
	for _, p := range cases {
		ref := strings.HasPrefix(p, "/") && strings.IndexByte(p, 0) < 0 && !strings.Contains(p, "//") && p == path.Clean(p)
		if got := canonicalAbsolutePath(p); got != ref {
			t.Fatalf("canonicalAbsolutePath(%q) = %v, want %v", p, got, ref)
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		for _, p := range cases {
			_ = canonicalAbsolutePath(p)
		}
	})
	if allocs != 0 {
		t.Fatalf("canonicalAbsolutePath allocs = %v, want 0", allocs)
	}
}

// --- path_valid_conformity_test.go ---

type spySourceRoot struct {
	fileContentsCalls atomic.Int32
}

func (s *spySourceRoot) Revision() svn.Revnum { return 1 }
func (s *spySourceRoot) CheckPath(context.Context, string) (svn.NodeKind, error) {
	return svn.NodeFile, nil
}
func (s *spySourceRoot) NodeProps(context.Context, string) (svn.Props, error) { return nil, nil }
func (s *spySourceRoot) DirEntries(context.Context, string) ([]fsapi.DirEntry, error) {
	return nil, nil
}

func (s *spySourceRoot) FileContents(_ context.Context, _ string, _ io.Writer) error {
	s.fileContentsCalls.Add(1)
	return nil
}
func (s *spySourceRoot) FileLength(context.Context, string) (int64, error) { return 0, nil }
func (s *spySourceRoot) FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (s *spySourceRoot) GetFileDelta(context.Context, fsapi.Root, string, string) (delta.WindowReader, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (s *spySourceRoot) PathsChanged(context.Context) (map[string]fsapi.PathChange, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}
func (s *spySourceRoot) NodeID(context.Context, string) (string, error) { return "", nil }
func (s *spySourceRoot) NodeCreatedRevision(context.Context, string) (svn.Revnum, error) {
	return 1, nil
}
func (s *spySourceRoot) NodeCreatedPath(context.Context, string) (string, error) { return "/", nil }
func (s *spySourceRoot) NodeOrigin(context.Context, string) (svn.Revnum, error)  { return 1, nil }
func (s *spySourceRoot) ClosestCopy(context.Context, string) (string, svn.Revnum, error) {
	return "", svn.InvalidRevnum, nil
}

func (s *spySourceRoot) NodeHistory(context.Context, string, bool) ([]fsapi.HistoryEntry, error) {
	return nil, nil
}

func (s *spySourceRoot) Mergeinfo(context.Context, string, bool) (map[string]mergeinfo.Mergeinfo, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func TestPathValidUTF8AndControlByteRejectionOnWriteAndLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with valid UTF-8, space, and backslash filenames (Apache basic_tests.py 38).
	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	for _, validPath := range []string{
		"/trunk/ümlaut-日本語.txt",
		"/trunk/with space.txt",
		`/trunk/c:\hi`,
	} {
		if mkErr := r1.MakeFile(ctx, validPath); mkErr != nil {
			t.Fatalf("MakeFile(%q) = %v, want nil", validPath, mkErr)
		}
		if txErr := r1.ApplyText(ctx, validPath, bytes.NewReader([]byte("ok\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}

	// Apache Subversion 1.15.0 libsvn_fs/fs-loader.c:path_valid rejects invalid
	// UTF-8 and ASCII control bytes (0x00..0x1f, 0x7f) on MakeDir, MakeFile,
	// Copy destination, and Lock — preventing newline noderev/changes injection.
	invalidNewPaths := []string{
		"/trunk/evil\ncount: 99",
		"/trunk/evil\nid: 0.0.r0/2/..",
		"/trunk/evil\rname",
		"/trunk/tab\tname",
		"/trunk/ctrl\x01name",
		"/trunk/ctrl\x1fname",
		"/trunk/del\x7fname",
		"/trunk/nul\x00name",
		"/trunk/bad-\xff-utf8",
		"/../escape",
	}
	for _, bad := range invalidNewPaths {
		if mkErr := r1.MakeFile(ctx, bad); !errors.Is(mkErr, svn.ErrFSPathSyntax) {
			t.Fatalf("MakeFile(%q) = %v, want ErrFSPathSyntax", bad, mkErr)
		}
		if dirErr := r1.MakeDir(ctx, bad); !errors.Is(dirErr, svn.ErrFSPathSyntax) {
			t.Fatalf("MakeDir(%q) = %v, want ErrFSPathSyntax", bad, dirErr)
		}
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Verify Copy destination, Copy "../" source traversal, and Lock/LockBatch.
	t2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = t2.Abort(ctx) }()
	r2, err := t2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range invalidNewPaths {
		if cpErr := r2.Copy(ctx, 1, "/trunk/with space.txt", bad); !errors.Is(cpErr, svn.ErrFSPathSyntax) {
			t.Fatalf("Copy(dst=%q) = %v, want ErrFSPathSyntax", bad, cpErr)
		}
		if _, lockErr := fsys.Lock(ctx, bad, fsaccess.NewLockToken(), "alice", "", time.Time{}, false); !errors.Is(lockErr, svn.ErrFSPathSyntax) {
			t.Fatalf("Lock(%q) = %v, want ErrFSPathSyntax", bad, lockErr)
		}
	}
	if cpErr := r2.Copy(ctx, 1, "../trunk", "/trunk/copied"); !errors.Is(cpErr, svn.ErrFSPathSyntax) {
		t.Fatalf("Copy(src=../trunk) = %v, want ErrFSPathSyntax", cpErr)
	}
	if cpErr := r2.Copy(ctx, 1, "trunk//with space.txt", "/trunk/copied.txt"); cpErr != nil {
		t.Fatalf("Copy(uncleaned relative src) = %v", cpErr)
	}

	// Historical pre-1.2 paths with '\t' remain checkable on read (SVN Issue #1954),
	// returning NodeNone rather than ErrFSPathSyntax, while NUL and ".." fail.
	rev1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if kind, chkErr := rev1.CheckPath(ctx, "/historical\tpath.txt"); chkErr != nil || kind != svn.NodeNone {
		t.Fatalf("CheckPath(historical tab) = (%v, %v), want (NodeNone, nil)", kind, chkErr)
	}
	if _, chkErr := rev1.CheckPath(ctx, "/bad\x00path"); !errors.Is(chkErr, svn.ErrFSPathSyntax) {
		t.Fatalf("CheckPath(NUL) = %v, want ErrFSPathSyntax", chkErr)
	}

	// GetFileDelta validates sourcePath upfront before spawning pipeFileContents.
	spy := &spySourceRoot{}
	if _, deltaErr := rev1.GetFileDelta(ctx, spy, "bad\x00src", "/trunk/with space.txt"); !errors.Is(deltaErr, svn.ErrFSPathSyntax) {
		t.Fatalf("GetFileDelta(NUL sourcePath) = %v, want ErrFSPathSyntax", deltaErr)
	}
	if calls := spy.fileContentsCalls.Load(); calls != 0 {
		t.Fatalf("spy.FileContents called %d times on invalid sourcePath, want 0", calls)
	}

	// revisionFile.recordData guards negative, >= end, and near-MaxInt64 offsets without overflow.
	tmpFile, err := os.CreateTemp(t.TempDir(), "rev-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tmpFile.Close() }()
	rf := &revisionFile{reader: tmpFile, size: 16, end: math.MaxInt64}
	for _, badOff := range []int64{-1, math.MaxInt64, math.MaxInt64 - 4} {
		if _, recErr := rf.recordData(ctx, badOff); recErr == nil {
			t.Fatalf("recordData(offset=%d) = nil, want error", badOff)
		}
	}
}

// --- repcache_bounds_conformity_test.go ---

type stageTrackingReaderAt struct {
	file           *os.File
	l2pOffset      int64
	p2lOffset      int64
	endOffset      int64
	cancelOnL2P2nd bool
	cancelOnP2L    bool
	cancel         context.CancelFunc
	l2pStartReads  int
	p2lReads       int
}

func (r *stageTrackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.file.ReadAt(p, off)
	if off == r.l2pOffset {
		r.l2pStartReads++
		if r.cancelOnL2P2nd && r.l2pStartReads >= 2 {
			r.cancel()
		}
	}
	if off >= r.p2lOffset && off < r.endOffset {
		r.p2lReads++
		if r.cancelOnP2L {
			r.cancel()
		}
	}
	return n, err
}

func TestRepCacheNegativeBoundsVerifyCancelAndMergeYoungestConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. compareRepContents proactively guards negative left instead of panicking
	// on scratch.a[:min(len(scratch.a), left)].
	err := compareRepContents(ctx, bytes.NewReader(nil), bytes.NewReader(nil), -5, "deadbeef")
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("compareRepContents(left=-5) = %v, want ErrFSCorrupt", err)
	}

	// 2. Concurrent commit auto-merge (mergeYoungest) succeeds cleanly across
	// disjoint directory edits without redundant db/current reads.
	mergeDir := filepath.Join(t.TempDir(), "merge-repo")
	mergeFS, err := Create(ctx, mergeDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, mergeFS) })

	tx1, err := mergeFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx2, err := mergeFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir-a"); err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeDir(ctx, "/dir-b"); err != nil {
		t.Fatal(err)
	}
	if rev1, cErr := tx1.Commit(ctx, nil, false); cErr != nil || rev1 != 1 {
		t.Fatalf("tx1.Commit = (%d, %v), want (1, nil)", rev1, cErr)
	}
	if rev2, cErr := tx2.Commit(ctx, nil, false); cErr != nil || rev2 != 2 {
		t.Fatalf("tx2.Commit = (%d, %v), want (2, nil)", rev2, cErr)
	}

	// 3. verifyIndexes honors mid-stage context cancellation AFTER readHeader
	// finishes: cancelling during L2P MD5 verification stops before reading P2L,
	// and cancelling during P2L read stops before parseP2L/readLocations.
	r0File, err := os.Open(mergeFS.unpackedRevisionPath(0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r0File.Close() }()
	r0Info, err := r0File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := readHeader(ctx, r0File, r0Info.Size(), 0, 1)
	if err != nil {
		t.Fatal(err)
	}

	l2pCancelCtx, l2pCancel := context.WithCancel(ctx)
	defer l2pCancel()
	l2pTracker := &stageTrackingReaderAt{
		file:           r0File,
		l2pOffset:      hdr.footer.l2pOffset,
		p2lOffset:      hdr.footer.p2lOffset,
		endOffset:      hdr.footer.endOffset,
		cancelOnL2P2nd: true,
		cancel:         l2pCancel,
	}
	vErr := verifyIndexes(l2pCancelCtx, l2pTracker, r0Info.Size(), 0, 1)
	if vErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("verifyIndexes(canceled after L2P MD5) = %v, want exact context.Canceled", vErr)
	}
	if l2pTracker.l2pStartReads < 2 || l2pTracker.p2lReads != 0 {
		t.Fatalf("after-L2P cancel tracker = (l2pReads=%d, p2lReads=%d), want (l2pReads>=2, p2lReads=0)", l2pTracker.l2pStartReads, l2pTracker.p2lReads)
	}

	p2lCancelCtx, p2lCancel := context.WithCancel(ctx)
	defer p2lCancel()
	p2lTracker := &stageTrackingReaderAt{
		file:        r0File,
		l2pOffset:   hdr.footer.l2pOffset,
		p2lOffset:   hdr.footer.p2lOffset,
		endOffset:   hdr.footer.endOffset,
		cancelOnP2L: true,
		cancel:      p2lCancel,
	}
	vErr = verifyIndexes(p2lCancelCtx, p2lTracker, r0Info.Size(), 0, 1)
	if vErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("verifyIndexes(canceled after P2L read) = %v, want exact context.Canceled", vErr)
	}
	if p2lTracker.p2lReads == 0 {
		t.Fatal("expected P2L section read before pre-parseP2L cancellation check")
	}
	var _ io.ReaderAt = (*stageTrackingReaderAt)(nil)

	// 4. lookupRepCache rejects corrupt negative offset, size, or expanded_size
	// columns in rep-cache.db with ErrFSCorrupt.
	if _, dErr := resolveRepCacheDriver(""); dErr != nil {
		return
	}
	rcDir := filepath.Join(t.TempDir(), "rc-repo")
	rcFS, err := Create(ctx, rcDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, rcFS) })

	payload := []byte("rep-cache negative bounds check")
	cacheCommit(t, rcFS, payload, "/file.txt")
	rep := cacheNode(t, rcFS, 1, "/file.txt").Text

	db, err := sql.Open("sqlite", filepath.Join(rcFS.path, "db", "rep-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)

	for _, stmt := range []string{
		"UPDATE rep_cache SET offset = -1 WHERE hash = ?",
		"UPDATE rep_cache SET offset = 3, size = -1 WHERE hash = ?",
		"UPDATE rep_cache SET offset = 3, size = 10, expanded_size = -1 WHERE hash = ?",
	} {
		if _, execErr := db.ExecContext(ctx, stmt, rep.SHA1); execErr != nil {
			t.Fatal(execErr)
		}
		tx, bErr := rcFS.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			_ = tx.Abort(ctx)
			t.Fatal(rErr)
		}
		applyErr := root.ApplyText(ctx, "/file.txt", bytes.NewReader(payload))
		_ = tx.Abort(ctx)
		if !errors.Is(applyErr, svn.ErrFSCorrupt) {
			t.Fatalf("ApplyText(%s) = %v, want ErrFSCorrupt", stmt, applyErr)
		}
	}
}

// --- repcache_open_revprops_conformity_test.go ---

func TestLookupRepCacheWrappedCancelPreservation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// classifyRepCacheLookupErr preserves wrapped context.Canceled and
	// context.DeadlineExceeded even when the transaction's own ctx is still live
	// and FailStop is false.
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.Canceled)); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped Canceled) = %v, want context.Canceled", got)
	}
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.DeadlineExceeded)); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped DeadlineExceeded) = %v, want context.DeadlineExceeded", got)
	}
}

func TestSetUUIDPostRenameRollbackPreservesUUIDAndInstanceID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "uuid-rollback")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	origUUIDBytes := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))

	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	dstInfo, targetPerm, hasExplicit, err := resolveUUIDTargetPerm(dbRoot)
	if err != nil {
		t.Fatalf("resolveUUIDTargetPerm: %v", err)
	}
	tmp, tmpRel, err := openDBRootTempFile(dbRoot, ".uuid-tmp-", txnTempFileMode)
	if err != nil {
		t.Fatalf("openDBRootTempFile: %v", err)
	}
	newData := []byte("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee\n" + fsys.InstanceID() + "\n")
	tmpInfo, err := stageUUIDTemp(tmp, newData, targetPerm, hasExplicit)
	if err != nil {
		t.Fatalf("stageUUIDTemp: %v", err)
	}

	pubErr := publishPinnedUUIDInRoot(ctx, dbRoot, tmpRel, tmp, tmpInfo, dstInfo, func() {
		_ = dbRoot.Remove("uuid")
		_ = dbRoot.WriteFile("uuid", []byte("corrupt-substituted-uuid\n"), 0o600)
	})
	if !errors.Is(pubErr, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedUUIDInRoot(post-rename substitution) = %v, want ErrFSCorrupt", pubErr)
	}
	restored := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))
	if !bytes.Equal(restored, origUUIDBytes) {
		t.Fatalf("restored db/uuid = %q, want %q", restored, origUUIDBytes)
	}
}

// --- repstream_legacy_bounds_conformity_test.go ---

func TestLegacyZeroExpandedSizePlainAndDeltaConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "legacy-zero-expanded")
	created, err := Create(ctx, repoDir, CreateOptions{Format: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, created)

	rev1Bytes := buildLegacyZeroExpandedRev1(t)
	rev1Path := filepath.Join(repoDir, "db", "revs", "0", "1")
	if err = os.WriteFile(rev1Path, rev1Bytes, 0o600); err != nil {
		t.Fatalf("write r1: %v", err)
	}
	if err = os.WriteFile(filepath.Join(repoDir, "db", "current"), []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write db/current: %v", err)
	}
	revpropBuf := new(bytes.Buffer)
	revpropBuf.WriteString("K 8\nsvn:date\nV 27\n2026-01-01T00:00:00.000000Z\nEND\n")
	if err = os.WriteFile(filepath.Join(repoDir, "db", "revprops", "0", "1"), revpropBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write r1 revprops: %v", err)
	}

	verifyLegacyZeroExpandedWithStockSVN(t, repoDir)

	fsys, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	verifyLegacyZeroExpandedRootReads(t, fsys, r1)
	verifyLegacyZeroExpandedCorruptDigests(t, fsys, r1.(*Root))
}

func buildLegacyZeroExpandedRev1(t *testing.T) []byte {
	t.Helper()
	md5Hex := func(b []byte) string {
		sum := md5.Sum(b)
		return hex.EncodeToString(sum[:])
	}
	sha1Hex := func(b []byte) string {
		sum := sha1.Sum(b)
		return hex.EncodeToString(sum[:])
	}

	var rev bytes.Buffer
	writeRep := func(header string, body []byte) int64 {
		off := int64(rev.Len())
		rev.WriteString(header)
		rev.WriteByte('\n')
		rev.Write(body)
		rev.WriteString(repTrailer)
		return off
	}

	// 1. 4-byte PLAIN ("abcd") with expanded_size=0 + both MD5 and SHA-1.
	fourBody := []byte("abcd")
	fourRepOff := writeRep("PLAIN", fourBody)
	// 2. 8-byte PLAIN ("contents") + 16-byte PLAIN props ("x"="y"), both with expanded_size=0.
	eightBody := []byte("contents")
	eightRepOff := writeRep("PLAIN", eightBody)
	propBody := []byte("K 1\nx\nV 1\ny\nEND\n")
	propRepOff := writeRep("PLAIN", propBody)
	// 3. 0-byte PLAIN ("") with wildcard all-zero MD5 and expanded_size=0.
	wildRepOff := writeRep("PLAIN", nil)
	// 4. Empty DELTA ("SVN\x00", length=4, expanded_size=0).
	zeroDeltaBody := []byte{'S', 'V', 'N', 0}
	zeroRepOff := writeRep("DELTA", zeroDeltaBody)

	fourNodeOff := int64(rev.Len())
	fmt.Fprintf(&rev, "id: 1-1.0.r1/%d\ntype: file\ncount: 0\ntext: 1 %d 4 0 %s %s 1-0/_1\ncpath: /four\ncopyroot: 0 /\n\n",
		fourNodeOff, fourRepOff, md5Hex(fourBody), sha1Hex(fourBody))

	eightNodeOff := int64(rev.Len())
	fmt.Fprintf(&rev, "id: 2-1.0.r1/%d\ntype: file\ncount: 0\ntext: 1 %d 8 0 %s\nprops: 1 %d %d 0 %s\ncpath: /A/f\ncopyroot: 0 /\n\n",
		eightNodeOff, eightRepOff, md5Hex(eightBody), propRepOff, len(propBody), md5Hex(propBody))

	wildNodeOff := int64(rev.Len())
	fmt.Fprintf(&rev, "id: 3-1.0.r1/%d\ntype: file\ncount: 0\ntext: 1 %d 0 0 %s\ncpath: /wild\ncopyroot: 0 /\n\n",
		wildNodeOff, wildRepOff, zeroMD5Hex)

	zeroNodeOff := int64(rev.Len())
	fmt.Fprintf(&rev, "id: 4-1.0.r1/%d\ntype: file\ncount: 0\ntext: 1 %d 4 0 %s %s 1-0/_4\ncpath: /zero\ncopyroot: 0 /\n\n",
		zeroNodeOff, zeroRepOff, emptyMD5Hex, emptySHA1Hex)

	dirAEntry := fmt.Sprintf("file 2-1.0.r1/%d", eightNodeOff)
	dirABody := fmt.Appendf(nil, "K 1\nf\nV %d\n%s\nEND\n", len(dirAEntry), dirAEntry)
	dirARepOff := writeRep("PLAIN", dirABody)
	dirANodeOff := int64(rev.Len())
	fmt.Fprintf(&rev, "id: 0-1.0.r1/%d\ntype: dir\ncount: 0\ntext: 1 %d %d 0 %s\ncpath: /A\ncopyroot: 0 /\n\n",
		dirANodeOff, dirARepOff, len(dirABody), md5Hex(dirABody))

	var rootBody bytes.Buffer
	for _, item := range []struct{ name, val string }{
		{"A", fmt.Sprintf("dir 0-1.0.r1/%d", dirANodeOff)},
		{"four", fmt.Sprintf("file 1-1.0.r1/%d", fourNodeOff)},
		{"wild", fmt.Sprintf("file 3-1.0.r1/%d", wildNodeOff)},
		{"zero", fmt.Sprintf("file 4-1.0.r1/%d", zeroNodeOff)},
	} {
		fmt.Fprintf(&rootBody, "K %d\n%s\nV %d\n%s\n", len(item.name), item.name, len(item.val), item.val)
	}
	rootBody.WriteString("END\n")
	rootRepOff := writeRep("PLAIN", rootBody.Bytes())
	rootNodeOff := int64(rev.Len())
	// Format 4 sharded r0 root noderev is at byte offset 17 ("PLAIN\nEND\nENDREP\n").
	fmt.Fprintf(&rev, "id: 0.0.r1/%d\ntype: dir\npred: 0.0.r0/17\ncount: 1\ntext: 1 %d %d 0 %s\ncpath: /\ncopyroot: 0 /\n\n",
		rootNodeOff, rootRepOff, rootBody.Len(), md5Hex(rootBody.Bytes()))

	changesOff := int64(rev.Len())
	rev.WriteString("_0.0.t0-0 add-dir false false /A\n\n")
	rev.WriteString("_2.0.t0-0 add-file true true /A/f\n\n")
	rev.WriteString("_1.0.t0-0 add-file true false /four\n\n")
	rev.WriteString("_3.0.t0-0 add-file true false /wild\n\n")
	rev.WriteString("_4.0.t0-0 add-file true false /zero\n\n\n")
	fmt.Fprintf(&rev, "%d %d\n", rootNodeOff, changesOff)
	return rev.Bytes()
}

func verifyLegacyZeroExpandedWithStockSVN(t *testing.T, repoDir string) {
	t.Helper()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		return
	}
	if out, err := svnCommand(t, "svnadmin", "verify", repoDir).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin verify failed on legacy zero-expanded fixture: %v\n%s", err, out)
	}
	if _, err := exec.LookPath("svnlook"); err != nil {
		return
	}
	for _, tc := range []struct {
		path     string
		wantSize string
	}{
		{"four", "4"},
		{"A/f", "8"},
		{"wild", "0"},
		{"zero", "0"},
	} {
		out, err := svnCommand(t, "svnlook", "filesize", "-r", "1", repoDir, tc.path).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != tc.wantSize {
			t.Fatalf("svnlook filesize %s = %q (%v), want %s", tc.path, out, err, tc.wantSize)
		}
	}
}

func verifyLegacyZeroExpandedRootReads(t *testing.T, fsys *FS, r1 fsapi.Root) {
	t.Helper()
	ctx := t.Context()

	entries, err := r1.DirEntries(ctx, "/")
	if err != nil || len(entries) != 4 {
		t.Fatalf("DirEntries(/) = (%v, %v), want 4 entries", entries, err)
	}
	props, err := r1.NodeProps(ctx, "/A/f")
	if err != nil || string(props["x"]) != "y" {
		t.Fatalf("NodeProps(/A/f) = (%v, %v), want x=y", props, err)
	}

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(1): %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("tx.Root: %v", err)
	}
	txInsp := txRoot.(fsapi.TxnRootInspector)

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/four", "abcd"},
		{"/A/f", "contents"},
		{"/wild", ""},
		{"/zero", ""},
	} {
		gotLen, lenErr := r1.FileLength(ctx, tc.path)
		if lenErr != nil || gotLen != int64(len(tc.body)) {
			t.Fatalf("FileLength(%s) = (%d, %v), want (%d, nil)", tc.path, gotLen, lenErr, len(tc.body))
		}
		gotTxnLen, txLenErr := txInsp.FileLength(ctx, tc.path)
		if txLenErr != nil || gotTxnLen != int64(len(tc.body)) {
			t.Fatalf("TxnRoot.FileLength(%s) = (%d, %v), want (%d, nil)", tc.path, gotTxnLen, txLenErr, len(tc.body))
		}
		var buf bytes.Buffer
		if cErr := r1.FileContents(ctx, tc.path, &buf); cErr != nil || buf.String() != tc.body {
			t.Fatalf("FileContents(%s) = (%q, %v), want (%q, nil)", tc.path, buf.String(), cErr, tc.body)
		}
	}

	sfi := r1.(fsapi.StoredFileInfoRoot)
	_, _, fourLen, complete, err := sfi.StoredFileInfo(ctx, "/four")
	if err != nil || !complete || fourLen != 4 {
		t.Fatalf("StoredFileInfo(/four) = (len=%d, complete=%v, err=%v), want (4, true, nil)", fourLen, complete, err)
	}
	_, _, zeroLen, complete, err := sfi.StoredFileInfo(ctx, "/zero")
	if err != nil || !complete || zeroLen != 0 {
		t.Fatalf("StoredFileInfo(/zero) = (len=%d, complete=%v, err=%v), want (0, true, nil)", zeroLen, complete, err)
	}
}

func verifyLegacyZeroExpandedCorruptDigests(t *testing.T, fsys *FS, r1 *Root) {
	t.Helper()
	ctx := t.Context()

	nonEmptyMD5 := md5.Sum([]byte("abcd"))
	nonEmptyMD5Hex := hex.EncodeToString(nonEmptyMD5[:])
	nonEmptySHA1 := sha1.Sum([]byte("abcd"))
	nonEmptySHA1Hex := hex.EncodeToString(nonEmptySHA1[:])

	// 1. Inconsistent empty MD5 paired with non-empty SHA-1 fails with ErrFSCorrupt
	// across resolveRepExpandedSize AND streaming expand before writing any PLAIN bytes.
	inconsistentRep := &Representation{
		Revision: 1, Item: 0, Length: 4, ExpandedSize: 0,
		MD5: emptyMD5Hex, SHA1: nonEmptySHA1Hex,
	}
	if _, err := resolveRepExpandedSize(inconsistentRep); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("resolveRepExpandedSize(empty MD5 + non-empty SHA1) = %v, want ErrFSCorrupt", err)
	}
	var streamed bytes.Buffer
	if err := fsys.expand(ctx, inconsistentRep, representationHeader{
		plain:  true,
		data:   bytes.NewReader([]byte("abcd")),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, &streamed); !errors.Is(err, svn.ErrFSCorrupt) || streamed.Len() != 0 {
		t.Fatalf("expand(inconsistent digests) = (%d bytes, %v), want (0 bytes, ErrFSCorrupt)", streamed.Len(), err)
	}

	// 2. DELTA representation with ExpandedSize == 0 claiming non-empty MD5 fails
	// on read with ErrFSCorrupt (matching stock svnlook E160004 length mismatch).
	zeroNode, err := r1.nodeAt(ctx, "/zero")
	if err != nil {
		t.Fatalf("nodeAt(/zero): %v", err)
	}
	corruptDelta := *zeroNode.Text
	corruptDelta.MD5 = nonEmptyMD5Hex
	corruptDelta.SHA1 = nonEmptySHA1Hex
	if err = fsys.writeRepresentation(ctx, &corruptDelta, new(bytes.Buffer)); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("writeRepresentation(DELTA ExpandedSize=0 with non-empty digests) = %v, want ErrFSCorrupt", err)
	}
}

func TestBaseStreamAbortsMidStreamOnDeltaBombAndOversizedPlain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "bomb")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Encode a multi-window svndiff expanding to 256 KiB while rep.ExpandedSize declares 32 bytes.
	var svndiffBuf bytes.Buffer
	enc := delta.NewSvndiffWriter(&svndiffBuf, 0, 0)
	if _, err = delta.SendStream(nil, bytes.NewReader(bytes.Repeat([]byte("A"), 256<<10)), enc); err != nil {
		t.Fatalf("encode svndiff: %v", err)
	}
	svndiffBytes := svndiffBuf.Bytes()

	var written bytes.Buffer
	err = fsys.expand(ctx, &Representation{
		Revision:     0,
		Length:       int64(len(svndiffBytes)),
		ExpandedSize: 32,
	}, representationHeader{
		plain:  false,
		data:   bytes.NewReader(svndiffBytes),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, &written)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("expand(delta-bomb past ExpandedSize) = %v, want ErrFSCorrupt", err)
	}
	if written.Len() != 0 {
		t.Fatalf("expand(delta-bomb) wrote %d bytes before aborting, want 0", written.Len())
	}

	// PLAIN stream whose payload exceeds declared non-zero ExpandedSize also aborts before writing.
	written.Reset()
	err = fsys.expand(ctx, &Representation{
		Revision:     0,
		Length:       64,
		ExpandedSize: 16,
	}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(bytes.Repeat([]byte("P"), 64)),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, &written)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("expand(oversized PLAIN) = %v, want ErrFSCorrupt", err)
	}
	if written.Len() != 0 {
		t.Fatalf("expand(oversized PLAIN) wrote %d bytes, want 0", written.Len())
	}

	// Oversized TargetLength must fail BEFORE NextWindow calls r.next(w) -> readSource
	// to skip/expand bytes from r.parent.
	parentReads := 0
	parent := &baseStream{
		ctx: ctx,
		header: representationHeader{
			plain:  true,
			data:   readTrackReader{fn: func(p []byte) (int, error) { parentReads++; clear(p); return len(p), nil }},
			close:  func() error { return nil },
			finish: func() error { return nil },
		},
		limit: -1,
	}
	var srcSvndiff bytes.Buffer
	srcEnc := delta.NewSvndiffWriter(&srcSvndiff, 0, 0)
	if err = srcEnc.Window(&delta.Window{
		SourceOffset: 64 << 10,
		SourceLength: 1024,
		TargetLength: 1024,
		Ops:          []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 1024}},
	}); err != nil {
		t.Fatalf("encode source window: %v", err)
	}
	if err = srcEnc.Close(); err != nil {
		t.Fatalf("close source svndiff: %v", err)
	}
	dec, err := delta.NewDecoder(bytes.NewReader(srcSvndiff.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	top := &baseStream{
		ctx:     ctx,
		header:  representationHeader{close: func() error { return nil }, finish: func() error { return nil }},
		windows: dec,
		parent:  parent,
	}
	top.verify(&Representation{Revision: 1, Item: 2, Length: int64(srcSvndiff.Len()), ExpandedSize: 16})
	if _, err = top.NextWindow(); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("NextWindow(oversized TargetLength) = %v, want ErrFSCorrupt", err)
	}
	if parentReads != 0 {
		t.Fatalf("oversized TargetLength triggered %d parent base reads before limit check, want 0", parentReads)
	}
}

type readTrackReader struct {
	fn func([]byte) (int, error)
}

func (r readTrackReader) Read(p []byte) (int, error) { return r.fn(p) }

func TestTreeDirectoryAndNodePropsSizeCeilingsAndDeletedPathSourceGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "bounds")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	r0Iface, err := fsys.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatalf("RevisionRoot(0): %v", err)
	}
	r0 := r0Iface.(*Root)

	// 1. Oversized declared node properties and directory representations fail upfront with ErrFSCorrupt.
	if _, err = r0.rawNodeProps(ctx, NodeRevision{
		Kind:       svn.NodeFile,
		Properties: &Representation{Revision: 0, Item: 2, Length: 4, ExpandedSize: maxNodePropsBytes + 1},
	}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("rawNodeProps(ExpandedSize > maxNodePropsBytes) = %v, want ErrFSCorrupt", err)
	}
	if _, err = r0.directoryEntries(ctx, NodeRevision{
		Kind: svn.NodeDir,
		Text: &Representation{Revision: 0, Item: 2, Length: 4, ExpandedSize: maxDirectoryRepBytes + 1},
	}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("directoryEntries(ExpandedSize > maxDirectoryRepBytes) = %v, want ErrFSCorrupt", err)
	}

	// 2. Streaming boundedBufferWriter enforces exact byte ceiling.
	var capped bytes.Buffer
	bw := boundedBufferWriter{buf: &capped, limit: 8, errMsg: "exceeds test cap"}
	if n, wErr := bw.Write([]byte("12345678")); wErr != nil || n != 8 {
		t.Fatalf("boundedBufferWriter exact limit = (%d, %v), want (8, nil)", n, wErr)
	}
	if _, wErr := bw.Write([]byte("9")); !errors.Is(wErr, svn.ErrFSCorrupt) {
		t.Fatalf("boundedBufferWriter overflow = %v, want ErrFSCorrupt", wErr)
	}

	// 3. deletedPathSource guards r0 deletes, self/future CopyFromRev, and non-copy ChangeReplace ancestors.
	if _, _, err = r0.deletedPathSource("/orphan", map[string]fsapi.PathChange{}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("deletedPathSource on r0 = %v, want ErrFSCorrupt", err)
	}
	r2Stub := &Root{filesystem: fsys, revision: 2}
	if _, _, err = r2Stub.deletedPathSource("/A/f", map[string]fsapi.PathChange{
		"/A": {Path: "/A", Kind: fsapi.ChangeAdd, CopyFromPath: "/src", CopyFromRev: 2},
	}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("deletedPathSource(CopyFromRev == root.revision) = %v, want ErrFSCorrupt", err)
	}
	if _, _, err = r2Stub.deletedPathSource("/A/f", map[string]fsapi.PathChange{
		"/A": {Path: "/A", Kind: fsapi.ChangeAdd, CopyFromPath: "", CopyFromRev: 1},
	}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("deletedPathSource(missing CopyFromPath with valid CopyFromRev) = %v, want ErrFSCorrupt", err)
	}
	gotRev, gotPath, err := r2Stub.deletedPathSource("/top/mid/leaf", map[string]fsapi.PathChange{
		"/top":     {Path: "/top", Kind: fsapi.ChangeAdd, CopyFromPath: "/orig", CopyFromRev: 1},
		"/top/mid": {Path: "/top/mid", Kind: fsapi.ChangeReplace, CopyFromRev: svn.InvalidRevnum},
	})
	if err != nil || gotRev != 1 || gotPath != "/top/mid/leaf" {
		t.Fatalf("deletedPathSource(non-copy ChangeReplace child) = (%d, %q, %v), want (1, \"/top/mid/leaf\", nil)", gotRev, gotPath, err)
	}
}

func TestCleanPathZeroAllocAndEquivalence(t *testing.T) {
	// Not parallel: testing.AllocsPerRun rejects concurrent parallel subtests.
	allocs := testing.AllocsPerRun(100, func() {
		cleaned, err := cleanPath("/trunk/src/pkg/service/handler.go")
		if err != nil || cleaned != "/trunk/src/pkg/service/handler.go" {
			t.Fatalf("cleanPath = (%q, %v)", cleaned, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("cleanPath(canonical path) allocated %.1f objects/op, want 0", allocs)
	}

	validCases := []struct {
		in, want string
	}{
		{"/", "/"},
		{"", "/"},
		{"/a/b/c", "/a/b/c"},
		{"a/b/c", "/a/b/c"},
		{"/a//b/./c/", "/a/b/c"},
		{"/a/b/../c", "/a/c"},
		{"/pre12\ttab", "/pre12\ttab"},
		{`/win\literal`, `/win\literal`},
	}
	for _, tc := range validCases {
		got, err := cleanPath(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("cleanPath(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	for _, bad := range []string{"/a\x00b", "/..", "/a/../../b", "../escape"} {
		if _, err := cleanPath(bad); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("cleanPath(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}
}

// --- repstream_noderev_format_conformity_test.go ---

func TestParseFormatSingleSpaceGrammarAndZeroAllocConformity(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun on parseFormat.
	validInputs := []struct {
		name string
		raw  string
		want Format
	}{
		{
			name: "format8-lf",
			raw:  "8\nlayout sharded 1000\naddressing logical\n",
			want: Format{Number: 8, Layout: LayoutSharded, ShardSize: 1000, Addressing: AddressingLogical},
		},
		{
			name: "format8-empty-line-stops-options",
			raw:  "8\nlayout sharded 4\naddressing physical\n\n   \nlayout linear\naddressing logical\n",
			want: Format{Number: 8, Layout: LayoutSharded, ShardSize: 4, Addressing: AddressingPhysical},
		},
		{
			name: "format7-unterminated-last-option",
			raw:  "7\nlayout linear\naddressing physical",
			want: Format{Number: 7, Layout: LayoutLinear, Addressing: AddressingPhysical},
		},
		{
			name: "format1-bare",
			raw:  "1",
			want: Format{Number: 1, Layout: LayoutLinear, Addressing: AddressingPhysical},
		},
	}
	for _, tc := range validInputs {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFormat([]byte(tc.raw))
			if err != nil || got != tc.want {
				t.Fatalf("parseFormat(%q) = (%+v, %v), want (%+v, nil)", tc.raw, got, err, tc.want)
			}
		})
	}

	// Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:read_format rejects tabs, leading
	// or trailing spaces, multi-space option separators, and whitespace-only lines.
	invalidInputs := []struct {
		name string
		raw  string
	}{
		{"leading-space-version", " 8\nlayout sharded 1000\naddressing logical\n"},
		{"trailing-space-version", "8 \nlayout sharded 1000\naddressing logical\n"},
		{"crlf-version", "8\r\nlayout sharded 1000\naddressing logical\n"},
		{"crlf-option", "8\nlayout sharded 1000\r\naddressing logical\n"},
		{"tab-version", "\t8\n"},
		{"tab-layout-tokens", "8\nlayout\tsharded\t1000\naddressing logical\n"},
		{"double-space-layout", "8\nlayout  sharded 1000\naddressing logical\n"},
		{"double-space-shard", "8\nlayout sharded  1000\naddressing logical\n"},
		{"trailing-space-layout", "8\nlayout sharded 1000 \naddressing logical\n"},
		{"leading-space-layout", "8\n layout sharded 1000\naddressing logical\n"},
		{"double-space-addressing", "8\nlayout sharded 1000\naddressing  logical\n"},
		{"trailing-space-addressing", "8\nlayout sharded 1000\naddressing logical \n"},
		{"whitespace-only-option-line", "8\n   \nlayout sharded 1000\naddressing logical\n"},
		{"bare-layout-keyword", "8\nlayout\n"},
		{"bare-addressing-keyword", "8\naddressing\n"},
	}
	for _, tc := range invalidInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFormat([]byte(tc.raw)); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
				t.Fatalf("parseFormat(%q) = %v, want ErrFSUnsupportedFormat", tc.raw, err)
			}
		})
	}

	sample := []byte("8\nlayout sharded 1000\naddressing logical\n")
	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := parseFormat(sample); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("parseFormat allocated %.1f objects/op, want 0", allocs)
	}
}

func TestNodeRevisionCausalityAndCopiedFromConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Committed parseNodeRevision rejects same-revision or future Predecessor
	// and future CopyRootRev, while mutable txn node-revisions still permit pred
	// at the base revision and copyroot -1.
	badCommitted := []struct {
		name string
		raw  string
	}{
		{
			name: "self-predecessor-rev",
			raw:  "id: 1-1.0.r2/10\ntype: file\npred: 1-1.0.r2/4\ncount: 1\ncpath: /a\ncopyroot: 0 /\n\n",
		},
		{
			name: "future-predecessor-rev",
			raw:  "id: 1-1.0.r2/10\ntype: file\npred: 1-1.0.r3/4\ncount: 1\ncpath: /a\ncopyroot: 0 /\n\n",
		},
		{
			name: "future-copyroot-rev",
			raw:  "id: 1-1.0.r2/10\ntype: file\ncount: 0\ncpath: /a\ncopyroot: 3 /a\n\n",
		},
	}
	for _, tc := range badCommitted {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseNodeRevision([]byte(tc.raw)); !errors.Is(err, svn.ErrFSCorrupt) {
				t.Fatalf("parseNodeRevision(%s) = %v, want ErrFSCorrupt", tc.name, err)
			}
		})
	}

	validMutable := "id: 0.0.t2-0\ntype: dir\npred: 0.0.r2/2\ncount: 1\ntext: -1\ncpath: /\ncopyroot: -1 /\n\n"
	if _, err := readNodeRevision([]byte(validMutable), "2-0"); err != nil {
		t.Fatalf("readNodeRevision(valid mutable): %v", err)
	}

	// 2. Root.CopiedFrom validates CopyFromRev < root.revision and non-empty CopyFromPath
	// when a committed node-revision carries a corrupt self-referencing copyfrom header.
	repoDir := filepath.Join(t.TempDir(), "copiedfrom-causality")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	tr1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = tr1.MakeFile(ctx, "/orig.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr1.ApplyText(ctx, "/orig.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	tr2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = tr2.Copy(ctx, 1, "/orig.txt", "/copy.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r2): %v", err)
	}

	// Commit an unrelated r3 so /copy.txt@r3 still resolves to the r2 noderev.
	tx3, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatalf("BeginTxn(r3): %v", err)
	}
	tr3, err := tx3.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r3): %v", err)
	}
	if err = tr3.MakeFile(ctx, "/unrelated.txt"); err != nil {
		t.Fatalf("MakeFile(r3): %v", err)
	}
	if _, err = tx3.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r3): %v", err)
	}
	testutil.Close(t, fsys)

	// Patch "copyfrom: 1 /orig.txt" -> "copyfrom: 2 /orig.txt" (same byte length).
	r2Path := filepath.Join(repoDir, "db", "revs", "0", "2")
	if err = os.Chmod(r2Path, 0o600); err != nil {
		t.Fatalf("Chmod(r2): %v", err)
	}
	r2Bytes := testutil.ReadFile(t, r2Path)
	corruptR2 := bytes.Replace(r2Bytes, []byte("copyfrom: 1 /orig.txt\n"), []byte("copyfrom: 2 /orig.txt\n"), 1)
	if bytes.Equal(corruptR2, r2Bytes) {
		t.Fatal("failed to locate copyfrom header in r2")
	}
	if err = os.WriteFile(r2Path, corruptR2, 0o444); err != nil {
		t.Fatalf("WriteFile(r2): %v", err)
	}

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	for _, snapRev := range []svn.Revnum{2, 3} {
		snapRoot, rErr := reopened.RevisionRoot(ctx, snapRev)
		if rErr != nil {
			t.Fatalf("RevisionRoot(%d): %v", snapRev, rErr)
		}
		if _, _, cpErr := snapRoot.(*Root).CopiedFrom(ctx, "/copy.txt"); !errors.Is(cpErr, svn.ErrFSCorrupt) {
			t.Fatalf("CopiedFrom(self-copy r2 via snapshot r%d) = %v, want ErrFSCorrupt", snapRev, cpErr)
		}
	}
}

type badBoundsPlainReader struct{ n int }

func (r badBoundsPlainReader) Read([]byte) (int, error) { return r.n, nil }

type singleErrBaseReader struct{ err error }

func (r singleErrBaseReader) Read([]byte) (int, error) { return 0, r.err }

func TestBaseStreamBoundsCancelPreservationAndHeaderAtIOErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. baseStream.readPlain guards negative and >len(p) counts without panicking.
	for _, badN := range []int{-1, 17} {
		s := &baseStream{
			ctx:    ctx,
			header: representationHeader{plain: true, data: badBoundsPlainReader{n: badN}, close: func() error { return nil }, finish: func() error { return nil }},
			limit:  -1,
		}
		var buf [8]byte
		if _, err := s.Read(buf[:]); !errors.Is(err, errInvalidReaderCount) {
			t.Fatalf("baseStream.Read(badN=%d) = %v, want errInvalidReaderCount", badN, err)
		}
	}

	// 2. baseStream.readSource rejects SourceOffset + SourceLength int64 overflow.
	parentPlain := &baseStream{
		ctx:    ctx,
		header: representationHeader{plain: true, data: strings.NewReader("abcd"), close: func() error { return nil }, finish: func() error { return nil }},
		limit:  -1,
	}
	child := &baseStream{ctx: ctx, parent: parentPlain, limit: -1}
	overflowWin := &delta.Window{SourceOffset: math.MaxInt64 - 2, SourceLength: 8, TargetLength: 4}
	if err := child.readSource(overflowWin); !errors.Is(err, svn.ErrSvndiffCorruptWindow) {
		t.Fatalf("readSource(SourceOffset overflow) = %v, want ErrSvndiffCorruptWindow", err)
	}

	// 3. baseStream.readSource wraps bare EOF / ErrUnexpectedEOF as ErrFSCorrupt ("short delta base")
	// while preserving context.Canceled, context.DeadlineExceeded, ErrChecksumMismatch, and OS I/O errors.
	ioFailure := errors.New("synthetic base disk I/O error")
	cases := []struct {
		name        string
		cause       error
		wantIs      error
		wantCorrupt bool
	}{
		{"eof-is-short-base", io.EOF, svn.ErrFSCorrupt, true},
		{"unexpected-eof-is-short-base", io.ErrUnexpectedEOF, svn.ErrFSCorrupt, true},
		{"svndiff-unexpected-end-preserved", svn.Wrap(svn.ErrSvndiffUnexpectedEnd, "truncated svndiff", io.ErrUnexpectedEOF), svn.ErrSvndiffUnexpectedEnd, false},
		{"canceled-preserved", context.Canceled, context.Canceled, false},
		{"deadline-preserved", context.DeadlineExceeded, context.DeadlineExceeded, false},
		{"checksum-mismatch-preserved", svn.NewError(svn.ErrChecksumMismatch, "base MD5 mismatch"), svn.ErrChecksumMismatch, false},
		{"disk-io-preserved", ioFailure, ioFailure, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, win := range []*delta.Window{
				{SourceOffset: 4, SourceLength: 4, TargetLength: 4}, // exercises io.CopyN skip path
				{SourceOffset: 0, SourceLength: 4, TargetLength: 4}, // exercises io.ReadFull extra path
			} {
				pStream := &baseStream{
					ctx:    ctx,
					header: representationHeader{plain: true, data: singleErrBaseReader{err: tc.cause}, close: func() error { return nil }, finish: func() error { return nil }},
					limit:  -1,
				}
				cStream := &baseStream{ctx: ctx, parent: pStream, limit: -1}
				gotErr := cStream.readSource(win)
				if !errors.Is(gotErr, tc.wantIs) {
					t.Fatalf("readSource(%s, off=%d) = %v, want errors.Is(%v)", tc.name, win.SourceOffset, gotErr, tc.wantIs)
				}
				if errors.Is(gotErr, svn.ErrFSCorrupt) != tc.wantCorrupt {
					t.Fatalf("readSource(%s, off=%d) ErrFSCorrupt=%v, want %v (err=%v)", tc.name, win.SourceOffset, errors.Is(gotErr, svn.ErrFSCorrupt), tc.wantCorrupt, gotErr)
				}
			}
		})
	}

	// Real truncated svndiff parent stream preserves ErrSvndiffUnexpectedEnd as svn.ErrorCode.
	truncDec, err := delta.NewDecoder(bytes.NewReader([]byte{'S', 'V', 'N', 0, 0x81}))
	if err != nil {
		t.Fatalf("NewDecoder(truncated svndiff): %v", err)
	}
	truncParent := &baseStream{
		ctx:     ctx,
		header:  representationHeader{close: func() error { return nil }, finish: func() error { return nil }},
		windows: truncDec,
		limit:   -1,
	}
	truncChild := &baseStream{ctx: ctx, parent: truncParent, limit: -1}
	truncErr := truncChild.readSource(&delta.Window{SourceOffset: 0, SourceLength: 4, TargetLength: 4})
	if code, ok := svn.ErrorCode(truncErr); !ok || code != svn.ErrSvndiffUnexpectedEnd || errors.Is(truncErr, svn.ErrFSCorrupt) {
		t.Fatalf("readSource(truncated delta parent) = %v (code=%v, ok=%v), want ErrSvndiffUnexpectedEnd without ErrFSCorrupt", truncErr, code, ok)
	}

	// 4. headerAt preserves underlying OS / closed-descriptor errors instead of
	// masking them as ErrFSCorrupt, while still classifying truncated headers/trailers as ErrFSCorrupt.
	tmpRootDir := t.TempDir()
	tmpRoot, err := os.OpenRoot(tmpRootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = tmpRoot.Close() }()
	if err = tmpRoot.WriteFile("rep-file", []byte("PLAIN\nabcdENDREP\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	closedFile, err := tmpRoot.Open("rep-file")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = closedFile.Close()
	_, hdrErr := headerAt(closedFile, func() error { return nil }, 0, 17, &Representation{Length: 4})
	if !errors.Is(hdrErr, os.ErrClosed) || errors.Is(hdrErr, svn.ErrFSCorrupt) {
		t.Fatalf("headerAt(closed file) = %v, want os.ErrClosed without ErrFSCorrupt", hdrErr)
	}

	// Use >4 KiB payload so finish() reads the unbuffered trailer from *os.File.
	largePayload := bytes.Repeat([]byte("Z"), 8192)
	var largeRep bytes.Buffer
	largeRep.WriteString("PLAIN\n")
	largeRep.Write(largePayload)
	largeRep.WriteString("ENDREP\n")
	if err = tmpRoot.WriteFile("large-rep-file", largeRep.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile(large): %v", err)
	}
	fLarge, err := tmpRoot.Open("large-rep-file")
	if err != nil {
		t.Fatalf("Open(large): %v", err)
	}
	h, err := headerAt(fLarge, fLarge.Close, 0, int64(largeRep.Len()), &Representation{Length: int64(len(largePayload))})
	if err != nil {
		t.Fatalf("headerAt(large): %v", err)
	}
	if _, err = io.Copy(io.Discard, h.data); err != nil {
		t.Fatalf("drain payload: %v", err)
	}
	// Close underlying descriptor before h.finish() reads the unbuffered trailer at 8 KiB.
	_ = fLarge.Close()
	finErr := h.finish()
	if !errors.Is(finErr, os.ErrClosed) || errors.Is(finErr, svn.ErrFSCorrupt) {
		t.Fatalf("headerAt.finish(closed file) = %v, want os.ErrClosed without ErrFSCorrupt", finErr)
	}
}

// --- repstream_revprop_conformity_test.go ---

func TestRepStreamPooledDigestsBlockCrossDeltaAndRevpropNoopConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Pooled MD5/SHA1 verification: case-insensitive uppercase hex succeeds,
	// mismatch on MD5 or SHA1 returns ErrChecksumMismatch, MD5-only skips SHA1,
	// and repeated early close() calls are idempotent without double-putting pools.
	payload := []byte("pooled-digest-payload\n")
	mdSum := md5.Sum(payload)
	shaSum := sha1.Sum(payload)
	upperMD5 := strings.ToUpper(hex.EncodeToString(mdSum[:]))
	upperSHA1 := strings.ToUpper(hex.EncodeToString(shaSum[:]))

	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	var out bytes.Buffer
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: upperSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, &out)
	if err != nil || !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("expand(uppercase MD5+SHA1) = (%q, %v)", out.Bytes(), err)
	}

	// MD5 mismatch and SHA1 mismatch are both detected cleanly.
	badMD5 := "f" + upperMD5[1:]
	if strings.EqualFold(badMD5, upperMD5) {
		badMD5 = "0" + upperMD5[1:]
	}
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: badMD5, SHA1: upperSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, io.Discard)
	if !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("expand(bad MD5) = %v, want ErrChecksumMismatch", err)
	}

	badSHA1 := "f" + upperSHA1[1:]
	if strings.EqualFold(badSHA1, upperSHA1) {
		badSHA1 = "0" + upperSHA1[1:]
	}
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: badSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, io.Discard)
	if !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("expand(bad SHA1) = %v, want ErrChecksumMismatch", err)
	}

	// Early close before reading EOF releases hashes idempotently.
	stream, err := f.openStream(ctx, nil, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	stream.verify(&Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: upperSHA1})
	stream.close()
	stream.close()

	// 2. ChangeRevisionProp no-op skip (fs_fs.c:change_rev_prop_body):
	// setting an identical value or deleting an absent property does not rewrite
	// the revprop file on disk, while oldValue mismatch is still enforced first!
	if err = f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), nil, false); err != nil {
		t.Fatal(err)
	}
	r0RevpropPath := f.unpackedRevpropPath(0)
	beforeInfo, err := os.Stat(r0RevpropPath)
	if err != nil {
		t.Fatal(err)
	}

	// Basevalue mismatch is still checked BEFORE the no-op shortcut.
	if bErr := f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), []byte("wrong-old"), false); !errors.Is(bErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(wrong oldValue with same new value) = %v, want ErrFSPropBasevalueMismatch", bErr)
	}
	if bErr := f.ChangeRevisionProp(ctx, 0, "absent:prop", nil, []byte("expected-present"), false); !errors.Is(bErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(delete absent with non-nil oldValue) = %v, want ErrFSPropBasevalueMismatch", bErr)
	}

	// Valid no-op set (identical value) and no-op delete (absent prop) leave the inode untouched!
	if err = f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), []byte("seed"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(no-op set) = %v", err)
	}
	if err = f.ChangeRevisionProp(ctx, 0, "absent:prop", nil, nil, false); err != nil {
		t.Fatalf("ChangeRevisionProp(no-op delete) = %v", err)
	}
	afterInfo, err := os.Stat(r0RevpropPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("expected no-op ChangeRevisionProp to leave loose revprop file untouched without atomic replacement")
	}

	// 3. BlockRead + TxDeltas: a delta representation straddling a 1 KiB block
	// boundary populates cache.deltas while in-block deltas stay in cache.blocks.
	blockDir := filepath.Join(t.TempDir(), "block-repo")
	blockFS, err := Create(ctx, blockDir, CreateOptions{Format: 8, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, blockFS)
	if err = os.WriteFile(filepath.Join(blockDir, "db", "fsfs.conf"), []byte("[io]\nblock-size = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultCacheConfig()
	cfg.BlockRead = true
	cfg.TxDeltas = true
	cache := NewCache(cfg)
	reopened, err := OpenWithCache(ctx, blockDir, cache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	tx, err := reopened.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// ~1.5 KiB incompressible svndiff0 delta spans across a 1 KiB [io] block-size boundary.
	largeText := make([]byte, 1536)
	rng := rand.NewChaCha8([32]byte{9})
	if _, err = rng.Read(largeText); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/cross-block.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/cross-block.txt", bytes.NewReader(largeText)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	r1, err := reopened.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var gotBuf bytes.Buffer
	if err = r1.FileContents(ctx, "/cross-block.txt", &gotBuf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBuf.Bytes(), largeText) {
		t.Fatal("cross-block FileContents mismatch")
	}
	if cache.deltas.entryCount() == 0 {
		t.Fatal("expected cross-block delta representation (< 32 KiB) to populate cache.deltas when BlockRead=true")
	}
}

// --- repwrite_conformity_test.go ---

type shortDiscardWriter struct{}

func (shortDiscardWriter) Write(p []byte) (int, error) {
	if len(p) <= 1 {
		return len(p), nil
	}
	return len(p) - 1, nil
}

type cancelAfterChunkReader struct {
	cancel context.CancelFunc
	first  bool
}

func (r *cancelAfterChunkReader) Read(p []byte) (int, error) {
	if !r.first {
		r.first = true
		n := copy(p, "partial-payload-before-cancel\n")
		r.cancel()
		return n, nil
	}
	return 0, io.EOF
}

// TestCheckDeltaChainMaxLinearDeltificationOverflowConformity verifies that
// checkDeltaChain does not suffer signed int64 wraparound on 2*MaxLinearDeltification+2
// when MaxLinearDeltification is configured near math.MaxInt64, preserving
// delta base selection rather than silently falling back to self-deltas.
func TestCheckDeltaChainMaxLinearDeltificationOverflowConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a file exceeding minDeltaBaseExpandedSize (64 bytes).
	baseText := strings.Repeat("line-of-deltifiable-source-content\n", 8)
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/big.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/big.txt", strings.NewReader(baseText)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	for _, hugeLimit := range []int64{math.MaxInt64 / 2, math.MaxInt64} {
		fsys.config.MaxLinearDeltification = hugeLimit
		fsys.config.MaxDeltificationWalk = math.MaxInt64

		tx2Iface, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		tx2 := tx2Iface.(*Transaction)
		r2Iface, rErr := tx2.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		r2 := r2Iface.(*TxnRoot)
		node, _, reqErr := r2.require(ctx, "/big.txt")
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		baseRep, dErr := tx2.deltaBase(ctx, node, false)
		if dErr != nil || baseRep == nil || baseRep.Revision != 1 {
			t.Fatalf("deltaBase(MaxLinearDeltification=%d) = (%+v, %v), want r1 base rep",
				hugeLimit, baseRep, dErr)
		}
		if aErr := tx2.Abort(ctx); aErr != nil {
			t.Fatal(aErr)
		}
	}

	// Negative MaxLinearDeltification (accepted by fsfs.conf down to math.MinInt32)
	// must continue rejecting delta bases cleanly rather than bypassing the limit.
	for _, negLimit := range []int64{-1, math.MinInt32} {
		fsys.config.MaxLinearDeltification = negLimit
		txNegIface, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		txNeg := txNegIface.(*Transaction)
		rNegIface, rErr := txNeg.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		node, _, reqErr := rNegIface.(*TxnRoot).require(ctx, "/big.txt")
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if baseRep, dErr := txNeg.deltaBase(ctx, node, false); dErr != nil || baseRep != nil {
			t.Fatalf("deltaBase(MaxLinearDeltification=%d) = (%+v, %v), want (nil, nil)", negLimit, baseRep, dErr)
		}
		if aErr := txNeg.Abort(ctx); aErr != nil {
			t.Fatal(aErr)
		}
	}
	fsys.config.MaxLinearDeltification = math.MaxInt64

	// Commit r2 under MaxLinearDeltification = math.MaxInt64 and verify roundtrip + svnadmin verify.
	txCommit, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := txCommit.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	updatedText := baseText + "appended-delta-tail\n"
	if err = rc.ApplyText(ctx, "/big.txt", strings.NewReader(updatedText)); err != nil {
		t.Fatal(err)
	}
	if _, err = txCommit.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = fsys.Verify(ctx, 0, 2); err != nil {
		t.Fatalf("Verify(0..2) = %v", err)
	}
	rev2Root, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err = rev2Root.FileContents(ctx, "/big.txt", &got); err != nil || got.String() != updatedText {
		t.Fatalf("FileContents(/big.txt@r2) = (%q, %v)", got.String(), err)
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, cmdErr := exec.CommandContext(ctx, svnadmin, "verify", repoDir).CombinedOutput(); cmdErr != nil { //nolint:gosec // test temp dir
			t.Fatalf("svnadmin verify: %v\n%s", cmdErr, out)
		}
	}
}

// TestEncodeRepDigestsPoolingAndErrorSafetyConformity verifies:
//   - Directory representations and pre-format-4 representations omit SHA-1 and
//     uniquifier without advancing nextNode (transaction.c:digests_final).
//   - Format >= 4 file and property representations compute exact MD5 and SHA-1
//     across PLAIN and DELTA (none/zlib/lz4) modes.
//   - Mid-stream context cancellation, short writes, and nextNode sequence
//     overflow leave pooled hashers clean for subsequent calls.
func TestEncodeRepDigestsPoolingAndErrorSafetyConformity(t *testing.T) {
	t.Parallel()
	verifyDirAndLegacyFormatDigests(t)
	verifyCompressionModesAndPoolHygiene(t)
}

func verifyDirAndLegacyFormatDigests(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// Format 8 directory representations (PLAIN and DELTA) must omit SHA1/Uniquifier
	// and preserve tx.nextNode.
	v8Dir := filepath.Join(t.TempDir(), "v8")
	v8FS, err := Create(ctx, v8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v8FS) })

	txIface, err := v8FS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txIface.(*Transaction)
	dirPayload := "K 5\na.txt\nV 12\nfile 1.0.r1/3\nEND\n"
	wantMD5Sum := md5.Sum([]byte(dirPayload))
	wantMD5 := hex.EncodeToString(wantMD5Sum[:])

	for _, dirDelta := range []bool{false, true} {
		v8FS.config.EnableDirDeltification = dirDelta
		beforeSeq := tx.nextNode
		var out bytes.Buffer
		rep, encErr := tx.encodeRep(ctx, &txnNode{kind: svn.NodeDir, newNode: true}, p2lDirRepresentation, strings.NewReader(dirPayload), &out)
		if encErr != nil {
			t.Fatalf("encodeRep(dir, delta=%v): %v", dirDelta, encErr)
		}
		if rep.MD5 != wantMD5 || rep.SHA1 != "" || rep.Uniquifier != "" {
			t.Fatalf("dir rep (delta=%v) = %+v, want MD5=%s, empty SHA1/Uniquifier", dirDelta, rep, wantMD5)
		}
		if tx.nextNode != beforeSeq {
			t.Fatalf("dir encodeRep advanced nextNode (%d -> %d)", beforeSeq, tx.nextNode)
		}
	}

	// Format 3 (< 4) file representation omits SHA1 and Uniquifier.
	v3Dir := filepath.Join(t.TempDir(), "v3")
	v3FS, err := Create(ctx, v3Dir, CreateOptions{Format: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v3FS) })

	v3TxIface, err := v3FS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	v3Tx := v3TxIface.(*Transaction)
	var v3Out bytes.Buffer
	v3Rep, err := v3Tx.encodeRep(ctx, &txnNode{kind: svn.NodeFile, newNode: true}, p2lFileRepresentation, strings.NewReader(dirPayload), &v3Out)
	if err != nil {
		t.Fatal(err)
	}
	if v3Rep.MD5 != wantMD5 || v3Rep.SHA1 != "" || v3Rep.Uniquifier != "" {
		t.Fatalf("format 3 file rep = %+v, want MD5=%s and empty SHA1/Uniquifier", v3Rep, wantMD5)
	}
}

func verifyCompressionModesAndPoolHygiene(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "v8-modes")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txIface.(*Transaction)

	// 1. Trigger mid-stream cancellation in both PLAIN and DELTA modes to ensure
	// pooled hashers are reset cleanly before reuse.
	for _, plainMode := range []bool{true, false} {
		fsys.config.EnablePropsDeltification = !plainMode
		cCtx, cancel := context.WithCancel(ctx)
		var out bytes.Buffer
		_, cErr := tx.encodeRep(cCtx, &txnNode{kind: svn.NodeFile, newNode: true},
			p2lFileProperties, &cancelAfterChunkReader{cancel: cancel}, &out)
		if !errors.Is(cErr, context.Canceled) {
			t.Fatalf("encodeRep(canceled, plain=%v) = %v, want context.Canceled", plainMode, cErr)
		}
	}

	// 2. Short write in writePlainRepPayload returns io.ErrShortWrite.
	if _, _, _, swErr := writePlainRepPayload(ctx, strings.NewReader("hello"), shortDiscardWriter{}, nil); !errors.Is(swErr, io.ErrShortWrite) {
		t.Fatalf("writePlainRepPayload(short write) = %v, want io.ErrShortWrite", swErr)
	}

	// 3. Subsequent PLAIN and DELTA (none, zlib, lz4) encodes produce exact MD5 & SHA1.
	payload := "clean-post-cancel-payload-verification\n"
	mdSum := md5.Sum([]byte(payload))
	shaSum := sha1.Sum([]byte(payload))
	wantMD5 := hex.EncodeToString(mdSum[:])
	wantSHA1 := hex.EncodeToString(shaSum[:])

	for _, mode := range []Compression{CompressionNone, CompressionZlib, CompressionLZ4} {
		fsys.config.Compression = mode
		for _, plain := range []bool{true, false} {
			fsys.config.EnablePropsDeltification = !plain
			var out bytes.Buffer
			rep, encErr := tx.encodeRep(ctx, &txnNode{kind: svn.NodeFile, newNode: true},
				p2lFileProperties, strings.NewReader(payload), &out)
			if encErr != nil {
				t.Fatalf("encodeRep(mode=%v, plain=%v): %v", mode, plain, encErr)
			}
			if rep.MD5 != wantMD5 || rep.SHA1 != wantSHA1 || !strings.HasPrefix(rep.Uniquifier, tx.name+"/_") {
				t.Fatalf("rep(mode=%v, plain=%v) = %+v, want MD5=%s SHA1=%s", mode, plain, rep, wantMD5, wantSHA1)
			}
		}
	}

	// 4. nextRepUniquifier rejects math.MaxInt64-1 overflow cleanly.
	tx.nextNode = math.MaxInt64 - 1
	if _, ovErr := tx.nextRepUniquifier(); !errors.Is(ovErr, svn.ErrFSCorrupt) {
		t.Fatalf("nextRepUniquifier(MaxInt64-1) = %v, want ErrFSCorrupt", ovErr)
	}
}

// --- repwrite_repcache_conformity_test.go ---

type outOfBoundsReader struct {
	retN int
	err  error
}

func (r outOfBoundsReader) Read(p []byte) (int, error) {
	if r.retN > 0 {
		return len(p) + r.retN, r.err
	}
	return r.retN, r.err
}

type outOfBoundsWriter struct {
	retN int
	err  error
}

func (w outOfBoundsWriter) Write(p []byte) (int, error) {
	if w.retN > 0 {
		return len(p) + w.retN, w.err
	}
	return w.retN, w.err
}

type errStreamReader struct {
	err error
}

func (r errStreamReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestLegacyZeroExpandedDeltaBaseSelectionAndRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a format-6 physical-addressed repository (supports deltification + PLAIN rewrite).
	repoDir := filepath.Join(t.TempDir(), "legacy-deltabase")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a 4 KiB file, then rewrite r1 on disk into a Subversion 1.4-1.6
	// PLAIN representation with expanded_size == 0 (Issue #3654).
	origPayload := bytes.Repeat([]byte("legacy-plain-deltabase-line-0123\n"), 128)
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1Root, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1Root.MakeFile(ctx, "/doc.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = r1Root.ApplyText(ctx, "/doc.txt", bytes.NewReader(origPayload)); err != nil {
		t.Fatalf("ApplyText(r1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	rewriteR1AsLegacyPlainZeroExpanded(t, repoDir, origPayload)
	testutil.Close(t, fsys)

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(reopened): %v", err)
	}
	reopened.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, reopened) })

	// Modify 5 bytes at the end of the 4 KiB file in r2: deltaBase must recognize
	// r1's logicalExpandedSize() (4224 >= 64) and emit a compact DELTA 1 ... rep
	// rather than a full >4 KiB self-delta.
	updatedPayload := append(bytes.Clone(origPayload), "tail\n"...)
	tx2, err := reopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2TxnRoot, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2TxnRoot.ApplyText(ctx, "/doc.txt", bytes.NewReader(updatedPayload)); err != nil {
		t.Fatalf("ApplyText(r2): %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r2): %v", err)
	}

	r2RevBytes := testutil.ReadFile(t, reopened.unpackedRevisionPath(2))
	if !bytes.Contains(r2RevBytes, []byte("DELTA 1 0 ")) {
		t.Fatalf("r2 revision did not deltify against legacy PLAIN base in r1:\n%s", r2RevBytes)
	}
	if len(r2RevBytes) >= len(origPayload)/2 {
		t.Fatalf("r2 revision size = %d, want compact delta << %d", len(r2RevBytes), len(origPayload))
	}

	r2Snap, err := reopened.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatalf("RevisionRoot(2): %v", err)
	}
	var got bytes.Buffer
	if err = r2Snap.FileContents(ctx, "/doc.txt", &got); err != nil {
		t.Fatalf("FileContents(r2): %v", err)
	}
	if !bytes.Equal(got.Bytes(), updatedPayload) {
		t.Fatalf("FileContents(r2) len=%d, want %d", got.Len(), len(updatedPayload))
	}
}

func rewriteR1AsLegacyPlainZeroExpanded(t *testing.T, repoDir string, payload []byte) {
	t.Helper()
	md5Sum := md5.Sum(payload)
	md5Hex := hex.EncodeToString(md5Sum[:])

	var revBuf bytes.Buffer
	revBuf.WriteString("PLAIN\n")
	revBuf.Write(payload)
	revBuf.WriteString(repTrailer)

	dirBody := "K 7\ndoc.txt\nV 14\nfile 0-1.0.r1/"
	// Reserve deterministic file noderev offset right after file rep.
	fileNodeOff := revBuf.Len()
	var fileNode bytes.Buffer
	fileNode.WriteString("id: 0-1.0.r1/" + strconv.Itoa(fileNodeOff) + "\n")
	fileNode.WriteString("type: file\ncount: 0\n")
	fileNode.WriteString("text: 1 0 " + strconv.Itoa(len(payload)) + " 0 " + md5Hex + "\n")
	fileNode.WriteString("cpath: /doc.txt\ncopyroot: 0 /\n\n")
	revBuf.Write(fileNode.Bytes())

	dirRepOff := revBuf.Len()
	dirEntryVal := "file 0-1.0.r1/" + strconv.Itoa(fileNodeOff)
	dirHash := "K 7\ndoc.txt\nV " + strconv.Itoa(len(dirEntryVal)) + "\n" + dirEntryVal + "\nEND\n"
	_ = dirBody
	dirMD5 := md5.Sum([]byte(dirHash))
	revBuf.WriteString("PLAIN\n" + dirHash + repTrailer)

	rootNodeOff := revBuf.Len()
	revBuf.WriteString("id: 0.0.r1/" + strconv.Itoa(rootNodeOff) + "\n")
	revBuf.WriteString("type: dir\npred: 0.0.r0/17\ncount: 1\n")
	revBuf.WriteString("text: 1 " + strconv.Itoa(dirRepOff) + " " + strconv.Itoa(len(dirHash)) + " 0 " + hex.EncodeToString(dirMD5[:]) + "\n")
	revBuf.WriteString("cpath: /\ncopyroot: 0 /\n\n")

	changesOff := revBuf.Len()
	revBuf.WriteString("0-1.0.r1/" + strconv.Itoa(fileNodeOff) + " add-file true false /doc.txt\n\n\n")
	revBuf.WriteString(strconv.Itoa(rootNodeOff) + " " + strconv.Itoa(changesOff) + "\n")

	r1Path := filepath.Join(repoDir, "db", "revs", "0", "1")
	if err := os.Chmod(r1Path, 0o600); err != nil {
		t.Fatalf("Chmod(r1): %v", err)
	}
	if err := os.WriteFile(r1Path, revBuf.Bytes(), 0o444); err != nil {
		t.Fatalf("WriteFile(r1): %v", err)
	}
}

func TestReaderWriterOutOfBoundsAndOverflowGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	cases := []struct {
		name  string
		plain bool
		src   io.Reader
	}{
		{"plain-negative-read", true, outOfBoundsReader{retN: -1}},
		{"plain-oversized-read", true, outOfBoundsReader{retN: 5}},
		{"delta-negative-read", false, outOfBoundsReader{retN: -3}},
		{"delta-oversized-read", false, outOfBoundsReader{retN: 9}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo")
			fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			fsys.config.EnableRepSharing = false
			t.Cleanup(func() { testutil.Close(t, fsys) })
			if tc.plain {
				var out bytes.Buffer
				_, _, _, pErr := writePlainRepPayload(ctx, tc.src, &out, nil)
				if !errors.Is(pErr, errInvalidReaderCount) {
					t.Fatalf("writePlainRepPayload(%s) = %v, want errInvalidReaderCount", tc.name, pErr)
				}
				return
			}
			tx, err := fsys.BeginTxn(ctx, 0)
			if err != nil {
				t.Fatalf("BeginTxn: %v", err)
			}
			tr, err := tx.Root(ctx)
			if err != nil {
				t.Fatalf("Root: %v", err)
			}
			if err = tr.MakeFile(ctx, "/bad.bin"); err != nil {
				t.Fatalf("MakeFile: %v", err)
			}
			if err = tr.ApplyText(ctx, "/bad.bin", tc.src); !errors.Is(err, errInvalidReaderCount) {
				t.Fatalf("ApplyText(%s) = %v, want errInvalidReaderCount", tc.name, err)
			}
		})
	}

	// Out-of-bounds io.Writer counts and int64 count overflows fail cleanly without panic.
	for _, badN := range []int{-1, 4} {
		cw := countingWriter{writer: outOfBoundsWriter{retN: badN}}
		if _, err := cw.Write([]byte("abc")); !errors.Is(err, errInvalidWriterCount) {
			t.Fatalf("countingWriter(retN=%d) = %v, want errInvalidWriterCount", badN, err)
		}
		if _, _, _, err := writePlainRepPayload(ctx, strings.NewReader("abc"), outOfBoundsWriter{retN: badN}, nil); !errors.Is(err, errInvalidWriterCount) {
			t.Fatalf("writePlainRepPayload(writer retN=%d) = %v, want errInvalidWriterCount", badN, err)
		}
	}
	cwOverflow := countingWriter{writer: io.Discard, count: math.MaxInt64 - 1}
	if _, err := cwOverflow.Write([]byte("ab")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("countingWriter(MaxInt64 overflow) = %v, want ErrFSCorrupt", err)
	}
	tapOverflow := repSourceTap{ctx: ctx, src: strings.NewReader("ab"), expanded: math.MaxInt64 - 1}
	var tapBuf [4]byte
	if _, err := tapOverflow.Read(tapBuf[:]); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("repSourceTap(MaxInt64 overflow) = %v, want ErrFSCorrupt", err)
	}
}

func TestRepCacheSizeMismatchShortCircuitBitrotErrorChainAndReadOnlyCurrent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-EOF stream errors in compareRepContents wrap the underlying cause inside
	// ErrFSAmbiguousChecksumRep, while context cancellation propagates unwrapped.
	injectedIO := errors.New("synthetic disk read failure")
	cmpErr := compareRepContents(ctx, errStreamReader{err: injectedIO}, strings.NewReader("abcd"), 4, "deadbeef")
	if !errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(cmpErr, injectedIO) {
		t.Fatalf("compareRepContents(I/O error) = %v, want both ErrFSAmbiguousChecksumRep and injectedIO", cmpErr)
	}
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if cancelErr := compareRepContents(cCtx, errStreamReader{err: context.Canceled}, strings.NewReader("abcd"), 4, "deadbeef"); !errors.Is(cancelErr, context.Canceled) || errors.Is(cancelErr, svn.ErrFSAmbiguousChecksumRep) {
		t.Fatalf("compareRepContents(canceled) = %v, want unwrapped context.Canceled", cancelErr)
	}

	// Corruption errors wrapping io.EOF / io.ErrUnexpectedEOF (e.g. short delta base)
	// must be retained in the ErrFSAmbiguousChecksumRep chain rather than suppressed.
	for _, wrapped := range []error{
		svn.Wrap(svn.ErrFSCorrupt, "short delta base", io.EOF),
		svn.Wrap(svn.ErrFSCorrupt, "short delta base", io.ErrUnexpectedEOF),
	} {
		cmpErr := compareRepContents(ctx, errReaderOnce{err: wrapped}, bytes.NewReader([]byte("abcd")), 4, "deadbeef")
		if !errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(cmpErr, svn.ErrFSCorrupt) {
			t.Fatalf("compareRepContents(wrapped %v) = %v, want ErrFSAmbiguousChecksumRep wrapping ErrFSCorrupt", wrapped, cmpErr)
		}
	}

	// Cancellation during trailing drain (both final-chunk and multi-chunk early
	// mismatch) must propagate as cancellation, never ErrFSAmbiguousChecksumRep.
	multiCur := bytes.Repeat([]byte("A"), 64*1024)
	multiPrev := bytes.Clone(multiCur)
	multiPrev[0] = 'B'
	for _, cancelCause := range []error{context.Canceled, context.DeadlineExceeded} {
		probeReader := &chunkThenErrReader{data: []byte("abcd"), err: cancelCause}
		cmpErr := compareRepContents(ctx, probeReader, bytes.NewReader([]byte("abce")), 4, "deadbeef")
		if !errors.Is(cmpErr, cancelCause) || errors.Is(cmpErr, svn.ErrFSAmbiguousChecksumRep) {
			t.Fatalf("compareRepContents(probe %v) = %v, want %v without ErrFSAmbiguousChecksumRep", cancelCause, cmpErr, cancelCause)
		}
		multiDrainReader := &chunkThenErrReader{data: multiPrev[:40*1024], err: cancelCause}
		multiCancelErr := compareRepContents(ctx, multiDrainReader, bytes.NewReader(multiCur), int64(len(multiCur)), "deadbeef")
		if !errors.Is(multiCancelErr, cancelCause) || errors.Is(multiCancelErr, svn.ErrFSAmbiguousChecksumRep) {
			t.Fatalf("compareRepContents(multi-chunk drain %v) = %v, want %v without ErrFSAmbiguousChecksumRep", cancelCause, multiCancelErr, cancelCause)
		}
	}

	// SQLite-backed rep-cache.db checks require the default sqlite driver
	// (skipped under -tags gosvn_no_modernc and js/wasip1 builds).
	if _, dErr := resolveRepCacheDriver(""); dErr != nil {
		return
	}

	// 2. Size mismatch in rep-cache.db short-circuits BEFORE opening old's revision/item
	// (even if offset in rep-cache.db points to non-existent item 999999), and bitrot
	// in byte 0 of a multi-chunk (64 KiB > 32 KiB scratch) committed rep drains through
	// trailer/digest validation to wrap ErrChecksumMismatch inside ErrFSAmbiguousChecksumRep.
	verifyRepCacheShortCircuitAndBitrotChain(t)

	// 3. Read-only db/current (0444 / 0440) does not prevent lazy rep-cache.db
	// creation or multi-commit TRUNCATE journal updates.
	verifyRepCacheInitWithReadOnlyCurrent(t)
}

func verifyRepCacheShortCircuitAndBitrotChain(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repcache-chain")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	// Store uncompressed PLAIN/svndiff0 so payload bytes are directly editable on disk.
	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte("[deltification]\ncompression = none\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(fsfs.conf): %v", err)
	}
	testutil.Close(t, fsys)
	fsys, err = Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Use 64 KiB (2x the 32 KiB comparison buffer) and corrupt the very first
	// byte so chunk 0 mismatches while chunk 1 still needs to be drained to
	// trigger baseStream checksum verification.
	payload := bytes.Repeat([]byte("X"), 64*1024)
	shaSum := sha1.Sum(payload)
	shaHex := hex.EncodeToString(shaSum[:])

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(r1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/f1.txt"); err != nil {
		t.Fatalf("MakeFile(f1): %v", err)
	}
	if err = r1.ApplyText(ctx, "/f1.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText(f1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(r1): %v", err)
	}

	// Point shaHex at bogus item 999999 with a mismatched expanded_size (50 != 128):
	// sharedRep must short-circuit on ExpandedSize before opening r1 item 999999.
	dbPath := filepath.Join(repoDir, "db", "rep-cache.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	var origItem, origSize int64
	if err = rawDB.QueryRowContext(ctx, "SELECT offset, size FROM rep_cache WHERE hash=?", shaHex).Scan(&origItem, &origSize); err != nil {
		_ = rawDB.Close()
		t.Fatalf("SELECT rep_cache: %v", err)
	}
	if _, err = rawDB.ExecContext(ctx, "UPDATE rep_cache SET offset=999999, expanded_size=50 WHERE hash=?", shaHex); err != nil {
		_ = rawDB.Close()
		t.Fatalf("UPDATE size mismatch: %v", err)
	}
	_ = rawDB.Close()

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r2): %v", err)
	}
	if err = r2.MakeFile(ctx, "/f2.txt"); err != nil {
		t.Fatalf("MakeFile(f2): %v", err)
	}
	if err = r2.ApplyText(ctx, "/f2.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText(size mismatch short-circuit) = %v, want nil", err)
	}
	_ = tx2.Abort(ctx)

	// Restore valid item/expanded_size in rep_cache, then flip 1 payload byte in r1 on disk:
	// ApplyText must surface BOTH ErrFSAmbiguousChecksumRep and ErrChecksumMismatch.
	rawDB, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(restore): %v", err)
	}
	if _, err = rawDB.ExecContext(ctx, "UPDATE rep_cache SET offset=?, size=?, expanded_size=? WHERE hash=?", origItem, origSize, len(payload), shaHex); err != nil {
		_ = rawDB.Close()
		t.Fatalf("UPDATE restore: %v", err)
	}
	_ = rawDB.Close()

	r1File := fsys.unpackedRevisionPath(1)
	if err = os.Chmod(r1File, 0o600); err != nil {
		t.Fatalf("Chmod(r1): %v", err)
	}
	r1Bytes := testutil.ReadFile(t, r1File)
	idx := bytes.Index(r1Bytes, bytes.Repeat([]byte("X"), 32))
	if idx < 0 {
		t.Fatal("failed to locate uncompressed payload in r1")
	}
	r1Bytes[idx] = 'Y'
	if err = os.WriteFile(r1File, r1Bytes, 0o444); err != nil {
		t.Fatalf("WriteFile(corrupted r1): %v", err)
	}

	tx3, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(r3): %v", err)
	}
	defer func() { _ = tx3.Abort(ctx) }()
	r3, err := tx3.Root(ctx)
	if err != nil {
		t.Fatalf("Root(r3): %v", err)
	}
	if err = r3.MakeFile(ctx, "/f3.txt"); err != nil {
		t.Fatalf("MakeFile(f3): %v", err)
	}
	bitrotErr := r3.ApplyText(ctx, "/f3.txt", bytes.NewReader(payload))
	if !errors.Is(bitrotErr, svn.ErrFSAmbiguousChecksumRep) || !errors.Is(bitrotErr, svn.ErrChecksumMismatch) {
		t.Fatalf("ApplyText(bit-rotted multi-chunk shared rep) = %v, want ErrFSAmbiguousChecksumRep wrapping ErrChecksumMismatch", bitrotErr)
	}
}

type errReaderOnce struct{ err error }

func (r errReaderOnce) Read([]byte) (int, error) { return 0, r.err }

type chunkThenErrReader struct {
	data []byte
	err  error
}

func (r *chunkThenErrReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func verifyRepCacheInitWithReadOnlyCurrent(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "ro-current-repcache")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	curPath := filepath.Join(repoDir, "db", "current")
	if err = os.Chmod(curPath, 0o440); err != nil {
		t.Fatalf("Chmod(current 0440): %v", err)
	}

	for rev := svn.Revnum(1); rev <= 2; rev++ {
		tx, bErr := fsys.BeginTxn(ctx, rev-1)
		if bErr != nil {
			t.Fatalf("BeginTxn(%d): %v", rev, bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root(%d): %v", rev, rErr)
		}
		name := "/file-" + strconv.Itoa(int(rev)) + ".txt"
		if err = tr.MakeFile(ctx, name); err != nil {
			t.Fatalf("MakeFile(%s): %v", name, err)
		}
		if err = tr.ApplyText(ctx, name, strings.NewReader("content-"+strconv.Itoa(int(rev))+"\n")); err != nil {
			t.Fatalf("ApplyText(%s): %v", name, err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(%d): %v", rev, err)
		}
	}

	if runtime.GOOS != "windows" {
		info, stErr := os.Stat(filepath.Join(repoDir, "db", "rep-cache.db"))
		if stErr != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("rep-cache.db mode = (%v, %v), want 0640 (owner-writable without widening group/other)", info, stErr)
		}
	}
}
