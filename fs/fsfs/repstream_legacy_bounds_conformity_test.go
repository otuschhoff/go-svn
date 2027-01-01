package fsfs

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
