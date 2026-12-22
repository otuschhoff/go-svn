package fsfs

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitRejectsNegativeLegacyCounter(t *testing.T) {
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{Format: 1})
	txnOK(t, err)
	txn, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	// With a starting ID of 1, converting -2 before addition would yield MaxUint64.
	txn.(*Transaction).nextNode = -2
	rev, err := txn.Commit(ctx, nil, false)
	if rev.IsValid() || !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Commit = (%d, %v), want invalid revision and ErrFSCorrupt", rev, err)
	}
	head, err := f.YoungestRevision(ctx)
	txnOK(t, err)
	if head != 0 {
		t.Fatalf("published r%d with a negative node counter", head)
	}
}
