package fsfs

import (
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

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
