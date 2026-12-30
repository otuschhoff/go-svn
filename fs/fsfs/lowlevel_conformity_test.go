package fsfs

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
