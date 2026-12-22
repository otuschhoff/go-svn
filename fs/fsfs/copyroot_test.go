package fsfs

import (
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestCopyRootDefault(t *testing.T) {
	base, err := parseNodeRevision([]byte("id: 1-1.0-2.r2/3\ntype: dir\ncpath: /branch\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if base.CopyRootRev != 2 || base.CopyRootPath != "/branch" {
		t.Errorf("implicit copyroot %d %q", base.CopyRootRev, base.CopyRootPath)
	}
	node := newTxnNode(nil, "/branch", base)
	txn := &Transaction{base: 2}
	builder := &commitBuilder{revision: 3}
	info := &commitNode{id: ID{Revision: 3}}
	for _, copied := range []bool{false, true} {
		if copied {
			node.copyFromRev, node.copyFromPath, node.createdPath = svn.Revnum(2), "/branch", "/new"
		}
		for _, record := range [][]byte{txn.nodeRecord(node, nil, nil), builder.nodeRecord(node, info)} {
			if copied && strings.Contains(string(record), "copyroot:") || !copied && !strings.Contains(string(record), "copyroot: 2 /branch\n") {
				t.Errorf("copied=%v: %s", copied, record)
			}
		}
	}
}

func TestClosestCopyNewChildren(t *testing.T) {
	ctx := t.Context()
	store := concurrentRepo(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for base := svn.Revnum(0); base < 3; base++ {
		txn, err := store.BeginTxn(ctx, base)
		check(err)
		root, err := txn.Root(ctx)
		check(err)
		switch base {
		case svn.InvalidRevnum:
			t.Fatal("invalid base revision")
		case 0:
			check(root.MakeDir(ctx, "/src"))
			check(root.MakeFile(ctx, "/src/f"))
		case 1:
			check(root.Copy(ctx, 1, "/src", "/dst"))
			check(root.MakeFile(ctx, "/dst/same"))
		case 2:
			check(root.Delete(ctx, "/dst/f"))
			check(root.MakeFile(ctx, "/dst/f"))
			check(root.MakeFile(ctx, "/dst/later"))
		}
		_, err = txn.Commit(ctx, nil, false)
		check(err)
	}
	head, err := store.RevisionRoot(ctx, 3)
	check(err)
	for _, name := range []string{"/dst/same", "/dst/f", "/dst/later"} {
		path, rev, err := head.ClosestCopy(ctx, name)
		check(err)
		if path != "" || rev.IsValid() {
			t.Errorf("%s: unexpected copy %s@%d", name, path, rev)
		}
	}
}
