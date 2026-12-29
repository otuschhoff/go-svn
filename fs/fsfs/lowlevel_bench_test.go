package fsfs

import (
	"bytes"
	"strconv"
	"testing"
)

func BenchmarkIDString(b *testing.B) {
	id := ID{Node: "1a4", Copy: "2b", Revision: 14829, Item: 97}
	b.ReportAllocs()
	var sink string
	for b.Loop() {
		sink = id.String()
	}
	_ = sink
}

func BenchmarkParseID(b *testing.B) {
	const raw = "1a4.2b.r14829/97"
	b.ReportAllocs()
	var sink ID
	for b.Loop() {
		var err error
		sink, err = ParseID(raw)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = sink
}

func BenchmarkParseChanges64(b *testing.B) {
	var buf bytes.Buffer
	for i := range 64 {
		buf.WriteString(strconv.Itoa(i+1) + ".0.r42/" + strconv.Itoa(i+2))
		buf.WriteString(" modify-file true false false /trunk/pkg/sub/file_")
		buf.WriteString(strconv.Itoa(i))
		buf.WriteString(".go\n")
		if i%4 == 0 {
			buf.WriteString("41 /branches/feature/pkg/sub/file_")
			buf.WriteString(strconv.Itoa(i))
			buf.WriteString(".go\n")
		} else {
			buf.WriteByte('\n')
		}
	}
	buf.WriteByte('\n')
	payload := buf.Bytes()

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		changes, err := parseChanges(payload)
		if err != nil || len(changes) != 64 {
			b.Fatalf("parseChanges = (%d, %v)", len(changes), err)
		}
	}
}

func BenchmarkReadNodeRevisionFreshTxnRoot(b *testing.B) {
	payload := []byte("id: 0.0.t1-a\ntype: dir\npred: 0.0.r41/2\ncount: 41\ntext: -1\ncpath: /\ncopyroot: 0 /\nis-fresh-txn-root: y\n\n")
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		node, err := readNodeRevision(payload, "1-a")
		if err != nil {
			b.Fatal(err)
		}
		_ = node
	}
}
