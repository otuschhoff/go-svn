package fsfs

import (
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func commitEdits(t *testing.T, filesystem *FS, base svn.Revnum, edit func(root fs.TxnRoot) []error) svn.Revnum {
	t.Helper()
	txn, err := filesystem.BeginTxn(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range edit(root) {
		if err != nil {
			t.Fatal(err)
		}
	}
	// A DAV server reopens the transaction in every request.
	if txn, err = filesystem.OpenTxn(t.Context(), txn.Name()); err != nil {
		t.Fatal(err)
	}
	revision, err := txn.Commit(t.Context(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

// svnadmin verify rejects a revision whose counts do not match its tree.
func TestMergeinfoCounts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	filesystem := concurrentRepo(t)
	revision := svn.Revnum(0)
	commit := func(edit func(root fs.TxnRoot) []error, want map[string]int64) {
		t.Helper()
		revision = commitEdits(t, filesystem, revision, edit)
		for name, count := range want {
			node := cacheNode(t, filesystem, revision, name)
			if node.MergeinfoCount != count || node.HasMergeinfoCount != (count > 0) {
				t.Errorf("r%d %s: count %d, want %d", revision, name, node.MergeinfoCount, count)
			}
		}
	}
	value := []byte("/b:1")
	commit(func(root fs.TxnRoot) []error {
		return []error{
			root.MakeDir(ctx, "/a"), root.MakeDir(ctx, "/a/d"), root.MakeFile(ctx, "/a/d/f"), root.MakeFile(ctx, "/a/g"),
			root.ChangeNodeProp(ctx, "/a/d", props.Mergeinfo, value), root.ChangeNodeProp(ctx, "/a/d/f", props.Mergeinfo, value),
		}
	}, map[string]int64{"/": 2, "/a": 2, "/a/d": 2, "/a/d/f": 1, "/a/g": 0})
	root, err := filesystem.RevisionRoot(ctx, revision)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := root.PathsChanged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !changes["/a/d"].MergeinfoModified || changes["/a"].MergeinfoModified {
		t.Errorf("changes %+v", changes)
	}
	commit(func(root fs.TxnRoot) []error {
		return []error{root.Copy(ctx, 1, "/a", "/c"), root.Delete(ctx, "/c/d/f"), root.ChangeNodeProp(ctx, "/c", props.Mergeinfo, value)}
	}, map[string]int64{"/": 4, "/a": 2, "/c": 2, "/c/d": 1})
	commit(func(root fs.TxnRoot) []error {
		return []error{root.ChangeNodeProp(ctx, "/a/d", props.Mergeinfo, nil), root.Delete(ctx, "/c/d"), root.Copy(ctx, 1, "/a/d/f", "/c/d")}
	}, map[string]int64{"/": 3, "/a": 1, "/a/d": 1, "/c": 2, "/c/d": 1})
	commit(func(root fs.TxnRoot) []error { return []error{root.Delete(ctx, "/a"), root.Delete(ctx, "/c")} }, map[string]int64{"/": 0})
}
