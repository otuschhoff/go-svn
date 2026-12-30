package fsfs

import (
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFoldChanges(t *testing.T) {
	t.Parallel()
	r := TxnRoot{transaction: &Transaction{changes: map[string]fsapi.PathChange{}}}
	add := func(p string, k fsapi.ChangeKind, n svn.NodeKind, text, props bool) {
		if err := r.recordChange(fsapi.PathChange{Path: p, Kind: k, NodeKind: n, TextModified: text, PropsModified: props, CopyFromRev: svn.InvalidRevnum}); err != nil {
			t.Fatal(err)
		}
	}
	add("/f", fsapi.ChangeModify, svn.NodeFile, true, false)
	add("/f", fsapi.ChangeModify, svn.NodeFile, false, true)
	add("/a", fsapi.ChangeAdd, svn.NodeDir, false, false)
	add("/a/x", fsapi.ChangeAdd, svn.NodeFile, false, false)
	add("/a", fsapi.ChangeDelete, svn.NodeDir, false, false)
	add("/b", fsapi.ChangeDelete, svn.NodeDir, false, false)
	add("/b", fsapi.ChangeAdd, svn.NodeFile, false, false)
	add("/b", fsapi.ChangeDelete, svn.NodeFile, false, false)
	m := r.transaction.changes
	if len(m) != 2 || !m["/f"].TextModified || !m["/f"].PropsModified || m["/b"].Kind != fsapi.ChangeDelete || m["/b"].NodeKind != svn.NodeDir {
		t.Fatalf("folded: %+v", m)
	}
}
