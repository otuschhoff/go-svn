package fsfs

import (
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func BenchmarkCommitNodeRecord(b *testing.B) {
	fsys := &FS{format: Format{Number: 8, Addressing: AddressingLogical}}
	txn := &Transaction{filesystem: fsys, name: "42-1a"}
	builder := &commitBuilder{transaction: txn, revision: 43}
	node := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/pkg/internal/service/handler.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:           ID{Node: "1f", Copy: "0", Revision: 41, Item: 9},
			Count:        17,
			CopyRootRev:  12,
			CopyRootPath: "/trunk",
		},
	}
	info := &commitNode{
		id: ID{Node: "1f", Copy: "0", Revision: 43, Item: 14},
		text: &Representation{
			Revision:     43,
			Item:         13,
			Length:       1024,
			ExpandedSize: 2048,
			MD5:          "098f6bcd4621d373cade4e832627b4f6",
			SHA1:         "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
			Uniquifier:   "42-1a/_3",
		},
		mergeinfoCount: 2,
		mergeinfoHere:  true,
	}

	b.ReportAllocs()
	for b.Loop() {
		rec := builder.nodeRecord(node, info)
		if len(rec) == 0 {
			b.Fatal("empty record")
		}
	}
}

func BenchmarkCommitRevisionSuffixLogical(b *testing.B) {
	items := make([]revisionItem, 0, 18)
	for i := range 16 {
		items = append(items, revisionItem{
			number: int64(3 + i),
			kind:   p2lNodeRevision,
			data:   []byte("id: " + strconv.Itoa(i) + ".0.r43/" + strconv.Itoa(3+i) + "\ntype: file\ncount: 0\ncpath: /f" + strconv.Itoa(i) + "\n\n"),
		})
	}
	items = append(items,
		revisionItem{number: 2, kind: p2lNodeRevision, data: []byte("id: 0.0.r43/2\ntype: dir\ncount: 0\ncpath: /\n\n")},
		revisionItem{number: 1, kind: p2lChanges, data: []byte("\n")},
	)
	builder := &commitBuilder{revision: 43, items: items}

	b.ReportAllocs()
	for b.Loop() {
		suffix, err := builder.revisionSuffix()
		if err != nil || len(suffix) == 0 {
			b.Fatalf("revisionSuffix = (%d, %v)", len(suffix), err)
		}
	}
}

func BenchmarkCommitRevisionSuffix64Items(b *testing.B) {
	payload := []byte("id: 1-1.0.r1/4\ntype: file\ncount: 0\ncpath: /trunk/f.txt\n\n")
	b.ReportAllocs()
	for b.Loop() {
		cb := commitBuilder{revision: 1, nextItem: protoFirstDynamicItem}
		cb.items = make([]revisionItem, 0, 64)
		cb.addItem(logicalChangesItem, p2lChanges, []byte("\n"))
		cb.addItem(logicalRootNodeItem, p2lNodeRevision, payload)
		for range 62 {
			num := cb.nextNumber()
			cb.addItem(num, p2lNodeRevision, payload)
		}
		out, err := cb.revisionSuffix()
		if err != nil || len(out) == 0 {
			b.Fatalf("revisionSuffix = (%d, %v)", len(out), err)
		}
	}
}
