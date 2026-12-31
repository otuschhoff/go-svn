package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func mustReadRootFile(t *testing.T, dir, rel string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	data, readErr := root.ReadFile(rel)
	_ = root.Close()
	if readErr != nil {
		t.Fatalf("ReadFile(%q/%q): %v", dir, rel, readErr)
	}
	return data
}

func mustWriteRootFile(t *testing.T, dir, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	writeErr := root.WriteFile(rel, data, perm)
	_ = root.Close()
	if writeErr != nil {
		t.Fatalf("WriteFile(%q/%q): %v", dir, rel, writeErr)
	}
}

func TestOpenTxnAndRepoLockConfinementSymlinkEscapeRejected(t *testing.T) {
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
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = root.MakeDir(ctx, "/sub"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = root.MakeFile(ctx, "/sub/hello.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = root.ApplyText(ctx, "/sub/hello.txt", strings.NewReader("confined payload\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); err != nil {
		t.Fatalf("baseline OpenTxn: %v", err)
	}

	outsideDir := t.TempDir()
	txnImpl := tx.(*Transaction)

	// Case 1: symlinked .children file inside <repo>/db/transactions/<name>.txn must be rejected.
	entries, err := os.ReadDir(txnImpl.directory())
	if err != nil {
		t.Fatalf("ReadDir txn: %v", err)
	}
	var childrenName string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".children") {
			childrenName = entry.Name()
			break
		}
	}
	if childrenName == "" {
		t.Fatal("expected at least one .children file in transaction directory")
	}
	childrenFile := filepath.Join(txnImpl.directory(), childrenName)
	savedChildren := mustReadRootFile(t, txnImpl.directory(), childrenName)
	outsideChildren := filepath.Join(outsideDir, "outside.children")
	mustWriteRootFile(t, outsideDir, "outside.children", savedChildren, 0o600)
	if err = os.Remove(childrenFile); err != nil {
		t.Fatalf("Remove childrenFile: %v", err)
	}
	if symErr := os.Symlink(outsideChildren, childrenFile); symErr != nil {
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked .children file escaping <repo>/db")
	}
	if err = os.Remove(childrenFile); err != nil {
		t.Fatalf("Remove children symlink: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), childrenName, savedChildren, 0o600)

	// Case 2: symlinked protorev file inside <repo>/db/txn-protorevs must be rejected.
	protoPath := txnImpl.protorevPath()
	dbDir := filepath.Join(repoDir, "db")
	savedProto := mustReadRootFile(t, dbDir, txnImpl.protoRelative())
	outsideProto := filepath.Join(outsideDir, "outside.rev")
	mustWriteRootFile(t, outsideDir, "outside.rev", savedProto, 0o600)
	if err = os.Remove(protoPath); err != nil {
		t.Fatalf("Remove protoPath: %v", err)
	}
	if err = os.Symlink(outsideProto, protoPath); err != nil {
		t.Fatalf("Symlink protoPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked protorev escaping <repo>/db")
	}
	if err = os.Remove(protoPath); err != nil {
		t.Fatalf("Remove proto symlink: %v", err)
	}
	mustWriteRootFile(t, dbDir, txnImpl.protoRelative(), savedProto, 0o600)

	// Case 3: symlinked changes file inside <repo>/db/transactions/<name>.txn must be rejected
	// both by OpenTxn and by checkFresh/statChanges on an already-resumed handle.
	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn before changes symlink: %v", err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatalf("resumed.Root before changes symlink: %v", err)
	}
	changesPath := txnImpl.path("changes")
	savedChanges := mustReadRootFile(t, txnImpl.directory(), "changes")
	outsideChanges := filepath.Join(outsideDir, "outside.changes")
	mustWriteRootFile(t, outsideDir, "outside.changes", savedChanges, 0o600)
	if err = os.Remove(changesPath); err != nil {
		t.Fatalf("Remove changesPath: %v", err)
	}
	if err = os.Symlink(outsideChanges, changesPath); err != nil {
		t.Fatalf("Symlink changesPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked changes file escaping <repo>/db")
	}
	if _, rootErr := resumed.Root(ctx); rootErr == nil {
		t.Fatal("resumed.Root succeeded with symlinked changes file")
	}
	if mutErr := resumedRoot.MakeDir(ctx, "/after-symlink"); mutErr == nil {
		t.Fatal("resumed transaction MakeDir succeeded with symlinked changes file")
	}
	if err = os.Remove(changesPath); err != nil {
		t.Fatalf("Remove changes symlink: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), "changes", savedChanges, 0o600)

	// Case 4: symlinked advisory lock files (<name>.rev-lock, txn-current-lock, write-lock)
	// must all be rejected without touching the external target.
	protoLockPath := protoPath + "-lock"
	outsideLock := filepath.Join(outsideDir, "outside.lock")
	mustWriteRootFile(t, outsideDir, "outside.lock", []byte("untouched"), 0o600)
	_ = os.Remove(protoLockPath)
	if err = os.Symlink(outsideLock, protoLockPath); err != nil {
		t.Fatalf("Symlink protoLockPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked protorev lock file escaping <repo>/db")
	}
	if err = os.Remove(protoLockPath); err != nil {
		t.Fatalf("Remove protoLock symlink: %v", err)
	}
	mustWriteRootFile(t, dbDir, txnImpl.protoRelative()+"-lock", nil, 0o600)

	txnCurrentLockPath := filepath.Join(repoDir, "db", "txn-current-lock")
	_ = os.Remove(txnCurrentLockPath)
	if err = os.Symlink(outsideLock, txnCurrentLockPath); err != nil {
		t.Fatalf("Symlink txnCurrentLockPath: %v", err)
	}
	if _, beginErr := fsys.BeginTxn(ctx, 0); beginErr == nil {
		t.Fatal("BeginTxn succeeded with symlinked db/txn-current-lock escaping <repo>/db")
	}
	if err = os.Remove(txnCurrentLockPath); err != nil {
		t.Fatalf("Remove txnCurrentLock symlink: %v", err)
	}

	writeLockPath := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLockPath)
	if err = os.Symlink(outsideLock, writeLockPath); err != nil {
		t.Fatalf("Symlink writeLockPath: %v", err)
	}
	if _, commitErr := tx.Commit(ctx, nil, false); commitErr == nil {
		t.Fatal("Commit succeeded with symlinked db/write-lock escaping <repo>/db")
	}
	gotOutside := mustReadRootFile(t, outsideDir, "outside.lock")
	if string(gotOutside) != "untouched" {
		t.Fatalf("outside lock target = %q; want untouched", gotOutside)
	}
	if err = os.Remove(writeLockPath); err != nil {
		t.Fatalf("Remove writeLock symlink: %v", err)
	}

	// Case 5: symlinked transaction directory <repo>/db/transactions/<name>.txn must be rejected.
	outsideTxnDir := filepath.Join(outsideDir, "stolen.txn")
	if err = os.Rename(txnImpl.directory(), outsideTxnDir); err != nil {
		t.Fatalf("Rename txn dir outside: %v", err)
	}
	if err = os.Symlink(outsideTxnDir, txnImpl.directory()); err != nil {
		t.Fatalf("Symlink txn dir: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked transaction directory escaping <repo>/db")
	}
}

func TestOpenTxnNonRegularMetadataAndMissingDBRoot(t *testing.T) {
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
	txnImpl := tx.(*Transaction)

	// Replace next-ids with a directory: readTxnFile must classify as ErrFSCorrupt on all OSes.
	nextIDsPath := txnImpl.path("next-ids")
	savedNextIDs := mustReadRootFile(t, txnImpl.directory(), "next-ids")
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove next-ids: %v", err)
	}
	if err = os.Mkdir(nextIDsPath, 0o750); err != nil {
		t.Fatalf("Mkdir next-ids: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn with directory next-ids error = %v, want ErrFSCorrupt", openErr)
	}
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove directory next-ids: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), "next-ids", savedNextIDs, 0o600)

	// Missing <repo>/db directory maps cleanly to ErrFSNoSuchTransaction on OpenTxn and try-locks.
	dbMoved := filepath.Join(t.TempDir(), "moved-db")
	if err = os.Rename(filepath.Join(repoDir, "db"), dbMoved); err != nil {
		t.Fatalf("Rename db: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(openErr, svn.ErrFSNoSuchTransaction) {
		t.Fatalf("OpenTxn with missing db error = %v, want ErrFSNoSuchTransaction", openErr)
	}
}

func TestOpenTxnAllowsSymlinkedRepoAndDBRootsAcrossFormats(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, format := range []int{2, 8} {
		t.Run("format_"+strconv.Itoa(format), func(t *testing.T) {
			t.Parallel()
			baseTmp := t.TempDir()
			realRepo := filepath.Join(baseTmp, "real..repo")
			realFS, err := Create(ctx, realRepo, CreateOptions{Format: format})
			if err != nil {
				t.Fatalf("Create(%d): %v", format, err)
			}
			testutil.Close(t, realFS)

			// 1. Repository root path itself is a symlink (and real path contains "..").
			repoLink := filepath.Join(baseTmp, "repo-symlink")
			if symErr := os.Symlink(realRepo, repoLink); symErr != nil {
				t.Skipf("symlinks unavailable in test environment: %v", symErr)
			}
			linkedFS, err := Open(ctx, repoLink)
			if err != nil {
				t.Fatalf("Open(repoLink): %v", err)
			}
			t.Cleanup(func() { testutil.Close(t, linkedFS) })

			// 2. Second view where <repo>/db itself is a symlink to realRepo/db.
			splitRepo := filepath.Join(baseTmp, "split-repo")
			if err = os.MkdirAll(splitRepo, 0o750); err != nil {
				t.Fatalf("MkdirAll(splitRepo): %v", err)
			}
			formatBytes := mustReadRootFile(t, realRepo, "format")
			mustWriteRootFile(t, splitRepo, "format", formatBytes, 0o600)
			if err = os.Symlink(filepath.Join(realRepo, "db"), filepath.Join(splitRepo, "db")); err != nil {
				t.Fatalf("Symlink(splitRepo/db): %v", err)
			}
			splitFS, err := Open(ctx, splitRepo)
			if err != nil {
				t.Fatalf("Open(splitRepo): %v", err)
			}
			t.Cleanup(func() { testutil.Close(t, splitFS) })

			tx, err := linkedFS.BeginTxn(ctx, 0)
			if err != nil {
				t.Fatalf("BeginTxn via repo symlink: %v", err)
			}
			root, err := tx.Root(ctx)
			if err != nil {
				t.Fatalf("Root: %v", err)
			}
			if err = root.MakeDir(ctx, "/docs"); err != nil {
				t.Fatalf("MakeDir: %v", err)
			}
			if err = root.MakeFile(ctx, "/docs/readme.txt"); err != nil {
				t.Fatalf("MakeFile: %v", err)
			}
			const wantBody = "symlinked repo and db root ok\n"
			if err = root.ApplyText(ctx, "/docs/readme.txt", strings.NewReader(wantBody)); err != nil {
				t.Fatalf("ApplyText: %v", err)
			}

			// Resume and commit through the split <repo>/db symlink view.
			resumed, err := splitFS.OpenTxn(ctx, tx.Name())
			if err != nil {
				t.Fatalf("splitFS.OpenTxn: %v", err)
			}
			rev, err := resumed.Commit(ctx, nil, false)
			if err != nil {
				t.Fatalf("resumed.Commit: %v", err)
			}
			if rev != 1 {
				t.Fatalf("committed rev = %d, want 1", rev)
			}

			revRoot, err := linkedFS.RevisionRoot(ctx, 1)
			if err != nil {
				t.Fatalf("RevisionRoot(1): %v", err)
			}
			var got bytes.Buffer
			if err = revRoot.FileContents(ctx, "/docs/readme.txt", &got); err != nil {
				t.Fatalf("FileContents: %v", err)
			}
			if got.String() != wantBody {
				t.Fatalf("FileContents = %q, want %q", got.String(), wantBody)
			}
		})
	}
}
