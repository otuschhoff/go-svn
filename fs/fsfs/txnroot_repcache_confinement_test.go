package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnRootCanceledContextOnRootSlash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRootIface, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	txRoot := txRootIface.(*TxnRoot)
	// Warm childrenReady and propsReady on "/" so in-memory caches are populated.
	if err = txRoot.MakeDir(ctx, "/warm"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = txRoot.ChangeNodeProp(ctx, "/", "svn:ignore", []byte("*.tmp\n")); err != nil {
		t.Fatalf("ChangeNodeProp: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err = txRoot.CheckPath(canceledCtx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckPath(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.NodeCreatedRevision(canceledCtx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("NodeCreatedRevision(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.NodeProps(canceledCtx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("NodeProps(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.DirEntries(canceledCtx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DirEntries(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.FileLength(canceledCtx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("FileLength(canceled, /) = %v, want context.Canceled", err)
	}
	if err = txRoot.FileContents(canceledCtx, "/", io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("FileContents(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.FileChecksum(canceledCtx, "/", svn.ChecksumMD5); !errors.Is(err, context.Canceled) {
		t.Fatalf("FileChecksum(canceled, /) = %v, want context.Canceled", err)
	}
	if _, err = txRoot.ApplyTextDelta(canceledCtx, "/", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyTextDelta(canceled, /) = %v, want context.Canceled", err)
	}
}

func TestRepCacheSymlinkRejectedWithoutTouchingExternalTarget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	const sentinel = "external-sqlite-sentinel"
	if err = outsideRoot.WriteFile("outside.db", []byte(sentinel), 0o600); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("WriteFile(outside.db): %v", err)
	}

	dbDir := filepath.Join(repoDir, "db")
	repCachePath := filepath.Join(dbDir, "rep-cache.db")
	_ = os.Remove(repCachePath)
	if symErr := os.Symlink(filepath.Join(outsideDir, "outside.db"), repCachePath); symErr != nil {
		_ = outsideRoot.Close()
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}

	if err = ensureRepCacheFile(dbDir, repCachePath); !errors.Is(err, svn.ErrFSCorrupt) {
		_ = outsideRoot.Close()
		t.Fatalf("ensureRepCacheFile(symlink) = %v, want ErrFSCorrupt", err)
	}

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/doc.txt"); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/doc.txt", strings.NewReader("payload\n")); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("ApplyText: %v", err)
	}
	// Commit publishes the revision and then cacheReps rejects the symlinked rep-cache.db.
	_, commitErr := tx.Commit(ctx, nil, false)
	if !errors.Is(commitErr, svn.ErrFSCorrupt) {
		_ = outsideRoot.Close()
		t.Fatalf("Commit with symlinked rep-cache.db error = %v, want ErrFSCorrupt", commitErr)
	}

	gotSentinel, err := outsideRoot.ReadFile("outside.db")
	_ = outsideRoot.Close()
	if err != nil || string(gotSentinel) != sentinel {
		t.Fatalf("external target after Commit = %q (err=%v), want %q", gotSentinel, err, sentinel)
	}
}

func TestTxnFileContentsAndRepReaderConfineProtorevUnderDBRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	const body = "shared protorev text\n"
	if err = txRoot.MakeFile(ctx, "/a.txt"); err != nil {
		t.Fatalf("MakeFile(a): %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/a.txt", strings.NewReader(body)); err != nil {
		t.Fatalf("ApplyText(a): %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/b.txt"); err != nil {
		t.Fatalf("MakeFile(b): %v", err)
	}

	txnImpl := tx.(*Transaction)
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	savedProto, err := dbRoot.ReadFile(txnImpl.protoRelative())
	_ = dbRoot.Close()
	if err != nil {
		t.Fatalf("ReadFile(proto): %v", err)
	}

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	if err = outsideRoot.WriteFile("stolen.rev", savedProto, 0o600); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("WriteFile(stolen.rev): %v", err)
	}
	_ = outsideRoot.Close()

	protoPath := txnImpl.protorevPath()
	if err = os.Remove(protoPath); err != nil {
		t.Fatalf("Remove(protoPath): %v", err)
	}
	if symErr := os.Symlink(filepath.Join(outsideDir, "stolen.rev"), protoPath); symErr != nil {
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}

	var out bytes.Buffer
	if err = txRoot.FileContents(ctx, "/a.txt", &out); err == nil {
		t.Fatal("TxnRoot.FileContents succeeded with symlinked protorev escaping <repo>/db")
	}
	// Exercising repReader on an in-transaction textReps candidate must also reject the symlink.
	for _, cand := range txnImpl.textReps {
		if _, closeFn, rErr := txnImpl.repReader(ctx, cand); rErr == nil {
			closeFn()
			t.Fatal("Transaction.repReader succeeded with symlinked protorev escaping <repo>/db")
		}
	}
}
