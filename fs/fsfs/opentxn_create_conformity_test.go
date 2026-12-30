package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLegacyOpenTxnRemovedChangesProtorevRegularAndCreateShardSizeConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Create rejects explicit non-zero ShardSize on Format 1/2 (linear-only)
	// with ErrFSUnsupportedFormat, while rejecting negative ShardSize with ErrIncorrectParams.
	for _, fmtNum := range []int{1, 2} {
		if _, err := Create(ctx, filepath.Join(t.TempDir(), "lin"), CreateOptions{Format: fmtNum, ShardSize: 4}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
			t.Fatalf("Create(format=%d, ShardSize=4) = %v, want ErrFSUnsupportedFormat", fmtNum, err)
		}
		if _, err := Create(ctx, filepath.Join(t.TempDir(), "neg"), CreateOptions{Format: fmtNum, ShardSize: -1}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Create(format=%d, ShardSize=-1) = %v, want ErrIncorrectParams", fmtNum, err)
		}
	}

	// Physical initialRevision round-trips cleanly on Format 2 (ShardSize: 0).
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })
	r0, err := f2.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r0.CheckPath(ctx, "/"); cErr != nil || kind != svn.NodeDir {
		t.Fatalf("format 2 r0 CheckPath(/) = (%v, %v)", kind, cErr)
	}

	// 2. Legacy Format 2 OpenTxn maps a deleted changes file (between removeData
	// and finishRemoval) to ErrFSNoSuchTransaction instead of raw os.ErrNotExist.
	legacyTxn, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	legacyName := legacyTxn.Name()
	if err = os.Remove(filepath.Join(f2Dir, "db", "transactions", legacyName+".txn", "changes")); err != nil {
		t.Fatal(err)
	}
	if _, openErr := f2.OpenTxn(ctx, legacyName); !errors.Is(openErr, svn.ErrFSNoSuchTransaction) {
		t.Fatalf("OpenTxn(legacy with removed changes) = %v, want ErrFSNoSuchTransaction", openErr)
	}

	// 3. OpenTxn rejects a non-regular protorev path with ErrFSCorrupt.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })
	tx8, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx8Raw := tx8.(*Transaction)
	protoPath := tx8Raw.protorevPath()
	if err = os.Remove(protoPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(protoPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, openErr := f8.OpenTxn(ctx, tx8.Name()); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(directory protorev) = %v, want ErrFSCorrupt", openErr)
	}
	_ = os.RemoveAll(protoPath)
	_ = tx8.Abort(ctx)
}
