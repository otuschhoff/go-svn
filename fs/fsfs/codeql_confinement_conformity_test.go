package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
	var childrenFile string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".children") {
			childrenFile = filepath.Join(txnImpl.directory(), entry.Name())
			break
		}
	}
	if childrenFile == "" {
		t.Fatal("expected at least one .children file in transaction directory")
	}
	savedChildren, err := os.ReadFile(childrenFile)
	if err != nil {
		t.Fatalf("ReadFile children: %v", err)
	}
	outsideChildren := filepath.Join(outsideDir, "outside.children")
	if err = os.WriteFile(outsideChildren, savedChildren, 0o644); err != nil {
		t.Fatalf("WriteFile outsideChildren: %v", err)
	}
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
	if err = os.WriteFile(childrenFile, savedChildren, 0o644); err != nil {
		t.Fatalf("restore childrenFile: %v", err)
	}

	// Case 2: symlinked protorev file inside <repo>/db/txn-protorevs must be rejected.
	protoPath := txnImpl.protorevPath()
	savedProto, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatalf("ReadFile proto: %v", err)
	}
	outsideProto := filepath.Join(outsideDir, "outside.rev")
	if err = os.WriteFile(outsideProto, savedProto, 0o644); err != nil {
		t.Fatalf("WriteFile outsideProto: %v", err)
	}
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
	if err = os.WriteFile(protoPath, savedProto, 0o644); err != nil {
		t.Fatalf("restore protoPath: %v", err)
	}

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
	savedChanges, err := os.ReadFile(changesPath)
	if err != nil {
		t.Fatalf("ReadFile changes: %v", err)
	}
	outsideChanges := filepath.Join(outsideDir, "outside.changes")
	if err = os.WriteFile(outsideChanges, savedChanges, 0o644); err != nil {
		t.Fatalf("WriteFile outsideChanges: %v", err)
	}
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
	if err = os.WriteFile(changesPath, savedChanges, 0o644); err != nil {
		t.Fatalf("restore changesPath: %v", err)
	}

	// Case 4: symlinked advisory lock files (<name>.rev-lock, txn-current-lock, write-lock)
	// must all be rejected without touching the external target.
	protoLockPath := protoPath + "-lock"
	outsideLock := filepath.Join(outsideDir, "outside.lock")
	if err = os.WriteFile(outsideLock, []byte("untouched"), 0o644); err != nil {
		t.Fatalf("WriteFile outsideLock: %v", err)
	}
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
	if err = os.WriteFile(protoLockPath, nil, 0o666); err != nil {
		t.Fatalf("restore protoLockPath: %v", err)
	}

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
	gotOutside, err := os.ReadFile(outsideLock)
	if err != nil || string(gotOutside) != "untouched" {
		t.Fatalf("outside lock target = %q, err=%v; want untouched", gotOutside, err)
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
	savedNextIDs, err := os.ReadFile(nextIDsPath)
	if err != nil {
		t.Fatalf("ReadFile next-ids: %v", err)
	}
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove next-ids: %v", err)
	}
	if err = os.Mkdir(nextIDsPath, 0o755); err != nil {
		t.Fatalf("Mkdir next-ids: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn with directory next-ids error = %v, want ErrFSCorrupt", openErr)
	}
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove directory next-ids: %v", err)
	}
	if err = os.WriteFile(nextIDsPath, savedNextIDs, 0o644); err != nil {
		t.Fatalf("restore next-ids: %v", err)
	}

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
		t.Run(filepath.Join("format", string(rune('0'+format))), func(t *testing.T) {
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
			if err = os.MkdirAll(splitRepo, 0o755); err != nil {
				t.Fatalf("MkdirAll(splitRepo): %v", err)
			}
			formatBytes, err := os.ReadFile(filepath.Join(realRepo, "format"))
			if err != nil {
				t.Fatalf("ReadFile(format): %v", err)
			}
			if err = os.WriteFile(filepath.Join(splitRepo, "format"), formatBytes, 0o644); err != nil {
				t.Fatalf("WriteFile(splitRepo/format): %v", err)
			}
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
