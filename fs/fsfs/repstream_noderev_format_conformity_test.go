package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
