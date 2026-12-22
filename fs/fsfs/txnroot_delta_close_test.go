package fsfs

import (
	"errors"
	"os"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TestTxnDeltaReportsSourceCloseError(t *testing.T) {
	ctx := t.Context()
	f := concurrentRepo(t)
	defer testutil.Close(t, f)
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	root, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, root.MakeFile(ctx, "/file"))
	h, err := root.ApplyTextDelta(ctx, "/file", nil)
	txnOK(t, err)
	txnOK(t, h.(*txnWindowHandler).base.Close())
	if err := h.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closing delta with already closed source: got %v, want os.ErrClosed", err)
	}
	txnOK(t, tx.Abort(ctx))
}
