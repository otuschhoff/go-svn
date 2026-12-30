package fsfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenRevisionCancelNonRegularRevFileAndRepCacheDirConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Warm r0 into revFileCache on POSIX, then verify openRevision honors
	// context cancellation upfront before returning a cached descriptor.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := fsys.openRevision(canceledCtx, 0); cErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("openRevision(canceled) = %v, want exact context.Canceled", cErr)
	}

	// Replace db/revs/0/0 with a directory on a separate repository and verify
	// openRevisionData rejects non-regular revision files with ErrFSCorrupt.
	badDir := filepath.Join(t.TempDir(), "bad-rev")
	badFS, err := Create(ctx, badDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, badFS)

	rev0Path := filepath.Join(badDir, "db", "revs", "0", "0")
	if err = os.Chmod(rev0Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(rev0Path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(rev0Path, 0o750); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, badDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	if _, rErr := reopened.RevisionRoot(ctx, 0); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(directory rev file) = %v, want ErrFSCorrupt", rErr)
	}

	// ensureRepCacheFile rejects a non-regular db/rep-cache.db with ErrFSCorrupt.
	rcDir := filepath.Join(dir, "db", "rep-cache.db")
	if err = os.Mkdir(rcDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if rcErr := ensureRepCacheFile(filepath.Join(dir, "db"), rcDir); !errors.Is(rcErr, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(directory) = %v, want ErrFSCorrupt", rcErr)
	}
}
