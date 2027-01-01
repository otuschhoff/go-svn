package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnWriteAndProtorevConfinementAndReadOnlyReplace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-regular directory at db/txn-current fails BeginTxn with ErrFSCorrupt.
	dir := filepath.Join(t.TempDir(), "txn-current-dir")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	txnCurPath := filepath.Join(dir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = os.MkdirAll(txnCurPath, 0o750); err != nil {
		t.Fatalf("MkdirAll(txn-current): %v", err)
	}
	if _, err = fsys.BeginTxn(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(directory at db/txn-current) = %v, want ErrFSCorrupt", err)
	}

	verifyStaleReadOnlyRevisionReplacedOnCommit(t)
	if runtime.GOOS != "windows" {
		verifyTxnAndProtorevSymlinkConfinement(t)
	}
}

func verifyStaleReadOnlyRevisionReplacedOnCommit(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "stale-ro-rev")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Pre-plant a read-only (0444) unpublished revision file at db/revs/0/1 (simulating
	// an earlier commit that crashed after finalize before updating db/current): the
	// next Commit must replace it cleanly on both POSIX and Windows.
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	if err = dbRoot.WriteFile("revs/0/1", []byte("stale-unpublished"), 0o444); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("WriteFile(stale r1): %v", err)
	}
	_ = dbRoot.Close()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/published.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ApplyText(ctx, "/published.txt", strings.NewReader("fresh\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if rev, cErr := tx.Commit(ctx, nil, false); cErr != nil || rev != 1 {
		t.Fatalf("Commit over read-only stale r1 = (%d, %v), want (1, nil)", rev, cErr)
	}
}

func verifyTxnAndProtorevSymlinkConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-symlink")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("secret", []byte("do-not-touch\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(secret): %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret")

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	txImpl := tx.(*Transaction)

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Symlinked .txn/props is rejected by Properties() and ChangeProperty() without touching external target.
	propsRel := txImpl.txnFileRelative("props")
	propsPath := txImpl.path("props")
	origProps, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props): %v", err)
	}
	_ = dbRoot.Remove(propsRel)
	if err = os.Symlink(secretPath, propsPath); err != nil {
		t.Fatalf("Symlink(props): %v", err)
	}
	if _, err = tx.Properties(ctx); err == nil {
		t.Fatal("Properties() succeeded across escaping .txn/props symlink")
	}
	if err = tx.ChangeProperty(ctx, "svn:log", []byte("blocked")); err == nil {
		t.Fatal("ChangeProperty() succeeded across escaping .txn/props symlink")
	}
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Symlinked protorev (both escaping AND in-root "../current") and in-root
	// symlinked .txn/next-ids -> "../../current" are rejected without truncating db/current.
	nextIDsRel := txImpl.txnFileRelative("next-ids")
	nextIDsPath := txImpl.path("next-ids")
	origNextIDs, err := dbRoot.ReadFile(nextIDsRel)
	if err != nil {
		t.Fatalf("ReadFile(next-ids): %v", err)
	}
	_ = dbRoot.Remove(nextIDsRel)
	if err = os.Symlink("../../current", nextIDsPath); err != nil {
		t.Fatalf("Symlink(in-root next-ids -> ../../current): %v", err)
	}
	if err = tr.MakeFile(ctx, "/inroot-nextids.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("MakeFile(in-root next-ids symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(nextIDsPath)
	if err = dbRoot.WriteFile(nextIDsRel, origNextIDs, 0o600); err != nil {
		t.Fatalf("restore next-ids: %v", err)
	}

	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = os.Symlink("../current", protoPath); err != nil {
		t.Fatalf("Symlink(in-root protorev -> ../current): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ApplyText(in-root protorev -> ../current) = %v, want ErrFSCorrupt", err)
	}
	curBytes, err := dbRoot.ReadFile("current")
	if err != nil || string(curBytes) != "0\n" {
		t.Fatalf("db/current after rejected in-root symlinks = %q (err=%v), want \"0\\n\"", curBytes, err)
	}

	_ = os.Remove(protoPath)
	if err = os.Symlink(secretPath, protoPath); err != nil {
		t.Fatalf("Symlink(protorev): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); err == nil {
		t.Fatal("ApplyText() succeeded across escaping protorev symlink")
	}
	if _, err = tx.Commit(ctx, nil, false); err == nil {
		t.Fatal("Commit() succeeded across escaping protorev symlink")
	}

	gotSecret, err := outsideRoot.ReadFile("secret")
	if err != nil || string(gotSecret) != "do-not-touch\n" {
		t.Fatalf("outside secret = %q (err=%v), want do-not-touch", gotSecret, err)
	}
}
