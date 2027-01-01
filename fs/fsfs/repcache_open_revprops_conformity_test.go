package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLookupRepCacheWrappedCancelPreservation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// classifyRepCacheLookupErr preserves wrapped context.Canceled and
	// context.DeadlineExceeded even when the transaction's own ctx is still live
	// and FailStop is false.
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.Canceled)); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped Canceled) = %v, want context.Canceled", got)
	}
	if got := classifyRepCacheLookupErr(ctx, false, errors.Join(errors.New("driver err"), context.DeadlineExceeded)); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("classifyRepCacheLookupErr(wrapped DeadlineExceeded) = %v, want context.DeadlineExceeded", got)
	}
}

func TestSetUUIDPostRenameRollbackPreservesUUIDAndInstanceID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "uuid-rollback")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	dbDir := filepath.Join(repoDir, "db")
	origUUIDBytes := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))

	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	dstInfo, targetPerm, hasExplicit, err := resolveUUIDTargetPerm(dbRoot)
	if err != nil {
		t.Fatalf("resolveUUIDTargetPerm: %v", err)
	}
	tmp, tmpRel, err := openDBRootTempFile(dbRoot, ".uuid-tmp-", txnTempFileMode)
	if err != nil {
		t.Fatalf("openDBRootTempFile: %v", err)
	}
	newData := []byte("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee\n" + fsys.InstanceID() + "\n")
	tmpInfo, err := stageUUIDTemp(tmp, newData, targetPerm, hasExplicit)
	if err != nil {
		t.Fatalf("stageUUIDTemp: %v", err)
	}

	pubErr := publishPinnedUUIDInRoot(ctx, dbRoot, tmpRel, tmp, tmpInfo, dstInfo, nil, func() {
		_ = dbRoot.Remove("uuid")
		_ = dbRoot.WriteFile("uuid", []byte("corrupt-substituted-uuid\n"), 0o600)
	})
	if !errors.Is(pubErr, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedUUIDInRoot(post-rename substitution) = %v, want ErrFSCorrupt", pubErr)
	}
	restored := testutil.ReadFile(t, filepath.Join(dbDir, "uuid"))
	if !bytes.Equal(restored, origUUIDBytes) {
		t.Fatalf("restored db/uuid = %q, want %q", restored, origUUIDBytes)
	}
}
