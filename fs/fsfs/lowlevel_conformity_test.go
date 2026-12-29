package fsfs

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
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
	rep, err := parseRepresentation("1 2 5 5 " + zeroMD5 + " " + zeroSHA1 + " 1-0/_2")
	if err != nil {
		t.Fatalf("parseRepresentation(all-zero digests) = %v", err)
	}
	if rep.MD5 != zeroMD5 || rep.SHA1 != "" || rep.Uniquifier != "1-0/_2" {
		t.Fatalf("parsed wildcard rep = %+v", rep)
	}

	// baseStream.Read succeeds when rep has wildcard all-zero MD5, while still
	// enforcing ExpandedSize and non-zero digests.
	payload := []byte("hello")
	s := &baseStream{
		ctx: t.Context(),
		header: representationHeader{
			plain:  true,
			data:   bytes.NewReader(payload),
			close:  func() error { return nil },
			finish: func() error { return nil },
		},
	}
	s.verify(rep)
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("ReadAll(wildcard MD5) = (%q, %v), want (%q, nil)", got, err, payload)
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

	// Malformed single-op Window from a custom WindowReader never panics on
	// slice bounds in baseStream.next; it falls through to ApplyWindowInto and
	// returns ErrSvndiffInvalidOps.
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
			t.Fatalf("NextWindow(out-of-bounds single op) = %v, want ErrSvndiffInvalidOps", winErr)
		}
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
