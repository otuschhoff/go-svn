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

func TestRepCachePostValidationSwapAndPoolReopenConfinement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. KeepRepCacheOpen=true: open and initialize a valid rep-cache.db, force
	// database/sql to drop its idle connection (SetMaxIdleConns(0)) so the next
	// query/commit triggers a pool reopen via repCacheConnector.Connect, then
	// swap db/rep-cache.db for an external symlink AFTER ensureRepCacheFile ran.
	repoDir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, created)

	fsys, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/seed.txt"); err != nil {
		t.Fatalf("MakeFile(seed): %v", err)
	}
	if err = r1.ApplyText(ctx, "/seed.txt", strings.NewReader("seed content\n")); err != nil {
		t.Fatalf("ApplyText(seed): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(1): %v", err)
	}

	// Evict idle connections from sql.DB while keeping fsys.cache non-nil so
	// ensureRepCacheFile is bypassed and database/sql must call Connect on reopen.
	fsys.cacheMu.Lock()
	fsys.cache.SetMaxIdleConns(0)
	fsys.cacheMu.Unlock()

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	const sentinel = "untouched-post-validation-target"
	if err = outsideRoot.WriteFile("swapped.db", []byte(sentinel), 0o600); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("WriteFile(swapped.db): %v", err)
	}

	repCachePath := filepath.Join(repoDir, "db", "rep-cache.db")
	savedRepCache, err := os.ReadFile(repCachePath) //nolint:gosec // test temp repository path
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("ReadFile(rep-cache.db): %v", err)
	}
	if err = os.Remove(repCachePath); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Remove(rep-cache.db): %v", err)
	}
	if symErr := os.Symlink(filepath.Join(outsideDir, "swapped.db"), repCachePath); symErr != nil {
		_ = outsideRoot.Close()
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}

	tx2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("BeginTxn(2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Root(2): %v", err)
	}
	if err = r2.MakeFile(ctx, "/second.txt"); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("MakeFile(second): %v", err)
	}
	if err = r2.ApplyText(ctx, "/second.txt", strings.NewReader("second content\n")); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("ApplyText(second): %v", err)
	}
	if _, commitErr := tx2.Commit(ctx, nil, false); !errors.Is(commitErr, svn.ErrFSCorrupt) {
		_ = outsideRoot.Close()
		t.Fatalf("Commit(2) on post-validation symlink reopen = %v, want ErrFSCorrupt", commitErr)
	}

	// 2. Restore regular rep-cache.db, warm the retained connection with a clean
	// commit, assert fsys.cache has an idle connection, and then plant a symlinked
	// rep-cache.db-journal sidecar: cacheReps must reject before BeginTx.
	if err = os.Remove(repCachePath); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Remove(rep-cache symlink): %v", err)
	}
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("OpenRoot(db): %v", err)
	}
	if err = dbRoot.WriteFile("rep-cache.db", savedRepCache, 0o600); err != nil {
		_ = dbRoot.Close()
		_ = outsideRoot.Close()
		t.Fatalf("restore rep-cache.db: %v", err)
	}
	_ = dbRoot.Close()

	txWarm, err := fsys.BeginTxn(ctx, 2)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("BeginTxn(warm): %v", err)
	}
	rWarm, err := txWarm.Root(ctx)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Root(warm): %v", err)
	}
	if err = rWarm.MakeFile(ctx, "/warm-conn.txt"); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("MakeFile(warm): %v", err)
	}
	if err = rWarm.ApplyText(ctx, "/warm-conn.txt", strings.NewReader("warm connection\n")); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("ApplyText(warm): %v", err)
	}
	if _, err = txWarm.Commit(ctx, nil, false); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Commit(warm): %v", err)
	}
	fsys.cacheMu.Lock()
	hasWarmIdle := fsys.cache != nil && fsys.cache.Stats().Idle == 1
	fsys.cacheMu.Unlock()
	if !hasWarmIdle {
		_ = outsideRoot.Close()
		t.Fatal("expected retained warm idle rep-cache connection before journal swap")
	}

	journalPath := repCachePath + "-journal"
	_ = os.Remove(journalPath)
	if err = os.Symlink(filepath.Join(outsideDir, "swapped.db"), journalPath); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Symlink(journal): %v", err)
	}
	tx3, err := fsys.BeginTxn(ctx, 3)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("BeginTxn(3): %v", err)
	}
	r3, err := tx3.Root(ctx)
	if err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("Root(3): %v", err)
	}
	if err = r3.MakeFile(ctx, "/third.txt"); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("MakeFile(third): %v", err)
	}
	if err = r3.ApplyText(ctx, "/third.txt", strings.NewReader("third content\n")); err != nil {
		_ = outsideRoot.Close()
		t.Fatalf("ApplyText(third): %v", err)
	}
	if _, commitErr := tx3.Commit(ctx, nil, false); !errors.Is(commitErr, svn.ErrFSCorrupt) {
		_ = outsideRoot.Close()
		t.Fatalf("Commit(3) with symlinked -journal = %v, want ErrFSCorrupt", commitErr)
	}

	gotSentinel, err := outsideRoot.ReadFile("swapped.db")
	_ = outsideRoot.Close()
	if err != nil || string(gotSentinel) != sentinel {
		t.Fatalf("external target after reopen/journal tests = %q (err=%v), want %q", gotSentinel, err, sentinel)
	}
}

func TestRepCacheMidOpenSwapAndRestoreWindowConfinement(t *testing.T) {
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
	defer func() { _ = outsideRoot.Close() }()
	const sentinel = "mid-open-swap-sentinel"
	if err = outsideRoot.WriteFile("external.db", []byte(sentinel), 0o600); err != nil {
		t.Fatalf("WriteFile(external.db): %v", err)
	}

	canonDBDir, err := canonicalizeRepCacheDir(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	repCachePath := filepath.Join(canonDBDir, "rep-cache.db")
	outsideDB := filepath.Join(outsideDir, "external.db")
	swapped := false
	skipSymlink := false

	// Explicitly exercise OpenOptions{RepCacheDriver: "sqlite"} as well as "" to
	// ensure both route through the confined VFS.
	testutil.Close(t, fsys)
	fsys, err = OpenWithOptions(ctx, repoDir, OpenOptions{RepCacheDriver: "sqlite"})
	if err != nil {
		t.Fatalf("OpenWithOptions(sqlite): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Swap rep-cache.db for an external symlink inside EVERY driver VFS Open call
	// (after ensureRepCacheFile and pre-Connect checks, covering both lookupRepCache
	// during ApplyText and cacheReps during Commit) and restore immediately after Open returns.
	repCacheVFSTestHook = func(cleanName string, isMainDB bool) func() {
		if !isMainDB || cleanName != repCachePath {
			return nil
		}
		backup := repCachePath + ".orig-test"
		if rErr := os.Rename(repCachePath, backup); rErr != nil {
			return nil
		}
		if sErr := os.Symlink(outsideDB, repCachePath); sErr != nil {
			_ = os.Rename(backup, repCachePath)
			skipSymlink = true
			return nil
		}
		swapped = true
		return func() {
			_ = os.Remove(repCachePath)
			_ = os.Rename(backup, repCachePath)
		}
	}
	defer func() { repCacheVFSTestHook = nil }()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/race.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/race.txt", strings.NewReader("mid-open swap test\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	_, commitErr := tx.Commit(ctx, nil, false)
	if skipSymlink {
		t.Skip("symlinks unavailable in test environment")
	}
	if !swapped {
		// Built with -tags gosvn_no_modernc (no default SQLite VFS active).
		return
	}
	if commitErr == nil {
		t.Fatal("Commit succeeded despite mid-Open symlink swap+restore")
	}
	gotSentinel, err := outsideRoot.ReadFile("external.db")
	if err != nil || string(gotSentinel) != sentinel {
		t.Fatalf("external.db after mid-Open swap = %q (err=%v), want %q", gotSentinel, err, sentinel)
	}
}

func TestNormalizeSQLiteURIPathWindowsDrivePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{in: "/D:/a/_temp/repo/db/rep-cache.db", want: "D:/a/_temp/repo/db/rep-cache.db"},
		{in: `\c:\repo\db\rep-cache.db`, want: `c:\repo\db\rep-cache.db`},
		{in: "D:/a/_temp/repo/db/rep-cache.db", want: "D:/a/_temp/repo/db/rep-cache.db"},
		{in: "/tmp/repo/db/rep-cache.db", want: "/tmp/repo/db/rep-cache.db"},
	}
	for _, tc := range cases {
		if got := normalizeSQLiteURIPath(tc.in); got != tc.want {
			t.Fatalf("normalizeSQLiteURIPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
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
