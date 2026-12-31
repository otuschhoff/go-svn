//go:build !gosvn_no_modernc && !js && !wasip1

package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite/vfs"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRepCacheVFSSuperJournalAllowlistAliasAndMixedDriverGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	baseTmp := t.TempDir()
	realRepo := filepath.Join(baseTmp, "real-repo")
	created, err := Create(ctx, realRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, created)

	// 1. External path whose basename starts with "rep-cache.db-" (e.g. a crafted
	// super-journal path inside a rollback journal) must be rejected by Open, Access, and Delete.
	fsReal, err := OpenWithOptions(ctx, realRepo, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(real): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsReal) })

	txInit, err := fsReal.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(init): %v", err)
	}
	rInit, err := txInit.Root(ctx)
	if err != nil {
		t.Fatalf("Root(init): %v", err)
	}
	if err = rInit.MakeFile(ctx, "/init.txt"); err != nil {
		t.Fatalf("MakeFile(init): %v", err)
	}
	if err = rInit.ApplyText(ctx, "/init.txt", strings.NewReader("init\n")); err != nil {
		t.Fatalf("ApplyText(init): %v", err)
	}
	if _, err = txInit.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(init): %v", err)
	}

	canonRealDB, err := canonicalizeRepCacheDir(filepath.Join(realRepo, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir(realRepo): %v", err)
	}
	repoAVFS := activeRepCacheVFSForRepo(canonRealDB)
	if repoAVFS == nil {
		t.Fatal("expected active per-repository VFS for realRepo")
	}

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	const mjName = "rep-cache.db-mj123456789"
	if err = outsideRoot.WriteFile(mjName, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile(mj): %v", err)
	}
	externalSuperJournal := filepath.Join(outsideDir, mjName)

	if _, _, oErr := repoAVFS.Open(externalSuperJournal, vfs.OpenReadOnly); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Open(external super-journal) = %v, want ErrFSCorrupt", oErr)
	}
	if _, aErr := repoAVFS.Access(externalSuperJournal, vfs.AccessExists); !errors.Is(aErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Access(external super-journal) = %v, want ErrFSCorrupt", aErr)
	}
	if dErr := repoAVFS.Delete(externalSuperJournal, false); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Delete(external super-journal) = %v, want ErrFSCorrupt", dErr)
	}
	gotKeep, err := outsideRoot.ReadFile(mjName)
	if err != nil || string(gotKeep) != "keep" {
		t.Fatalf("external super-journal after Delete = %q (err=%v), want 'keep'", gotKeep, err)
	}

	// 1b. Two-active-repository isolation: with repoB also open, repoA's VFS
	// rejects super-journal paths inside repoB's db directory.
	verifyTwoActiveReposSuperJournalIsolation(ctx, t, repoAVFS, filepath.Join(baseTmp, "second-repo"))

	// 2. Concurrent commits via real path and symlinked repository alias resolve to
	// the same canonical FullPathname and serialize cleanly without F_SETLK clobbering.
	verifyRepCacheAliasConcurrentCommits(ctx, t, fsReal, repoAVFS, realRepo, filepath.Join(baseTmp, "alias-repo"))

	// 3. Mixed concurrent access between the default confined VFS and a custom
	// SQLite driver wrapper on the same physical repository is rejected cleanly.
	registerOnceTestSQLiteWrapper()
	fsMixed, err := OpenWithOptions(ctx, realRepo, OpenOptions{
		RepCacheDriver:   testWrappedSQLiteDriverName,
		KeepRepCacheOpen: true,
	})
	if err != nil {
		t.Fatalf("OpenWithOptions(mixed): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsMixed) })

	head, err := fsMixed.YoungestRevision(ctx)
	if err != nil {
		t.Fatalf("YoungestRevision: %v", err)
	}
	txMix, err := fsMixed.BeginTxn(ctx, head)
	if err != nil {
		t.Fatalf("BeginTxn(mix): %v", err)
	}
	rMix, err := txMix.Root(ctx)
	if err != nil {
		t.Fatalf("Root(mix): %v", err)
	}
	if err = rMix.MakeFile(ctx, "/mixed.txt"); err != nil {
		t.Fatalf("MakeFile(mix): %v", err)
	}
	if err = rMix.ApplyText(ctx, "/mixed.txt", strings.NewReader("mixed driver payload\n")); err != nil {
		t.Fatalf("ApplyText(mix): %v", err)
	}
	if _, mixErr := txMix.Commit(ctx, nil, false); !errors.Is(mixErr, svn.ErrSQLiteError) {
		t.Fatalf("Commit with conflicting concurrent driver mode = %v, want ErrSQLiteError", mixErr)
	}
	testutil.Close(t, fsMixed)

	// 4. Renaming <repo>/db and replacing it with a symlink or new directory while
	// active is rejected by both openVerifiedAllowedRoot and acquireRepoVFS.
	verifyRepCacheParentDBSwapRejected(t, repoAVFS, realRepo, outsideDir, outsideRoot)
}

func verifyTwoActiveReposSuperJournalIsolation(ctx context.Context, t *testing.T, repoAVFS *repCacheRootVFS, repoBDir string) {
	t.Helper()
	createdB, err := Create(ctx, repoBDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repoB): %v", err)
	}
	testutil.Close(t, createdB)

	fsB, err := OpenWithOptions(ctx, repoBDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(repoB): %v", err)
	}
	defer testutil.Close(t, fsB)
	if cErr := commitSingleAliasFile(ctx, fsB, 99); cErr != nil {
		t.Fatalf("commit(repoB): %v", cErr)
	}

	dbBRoot, err := os.OpenRoot(filepath.Join(repoBDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(repoB/db): %v", err)
	}
	defer func() { _ = dbBRoot.Close() }()
	const crossMJ = "rep-cache.db-mj999999999"
	if err = dbBRoot.WriteFile(crossMJ, []byte("repoB-keep"), 0o600); err != nil {
		t.Fatalf("WriteFile(repoB mj): %v", err)
	}
	crossPath := filepath.Join(repoBDir, "db", crossMJ)
	if _, _, oErr := repoAVFS.Open(crossPath, vfs.OpenReadOnly); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("repoA VFS.Open(repoB super-journal) = %v, want ErrFSCorrupt", oErr)
	}
	if _, aErr := repoAVFS.Access(crossPath, vfs.AccessExists); !errors.Is(aErr, svn.ErrFSCorrupt) {
		t.Fatalf("repoA VFS.Access(repoB super-journal) = %v, want ErrFSCorrupt", aErr)
	}
	if dErr := repoAVFS.Delete(crossPath, false); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("repoA VFS.Delete(repoB super-journal) = %v, want ErrFSCorrupt", dErr)
	}
	gotB, err := dbBRoot.ReadFile(crossMJ)
	if err != nil || string(gotB) != "repoB-keep" {
		t.Fatalf("repoB super-journal after cross-repo Delete = %q (err=%v)", gotB, err)
	}
}

func verifyRepCacheParentDBSwapRejected(t *testing.T, repoAVFS *repCacheRootVFS, realRepo, outsideDir string, outsideRoot *os.Root) {
	t.Helper()
	if err := outsideRoot.WriteFile("rep-cache.db-journal", []byte("do-not-delete"), 0o600); err != nil {
		t.Fatalf("WriteFile(outside journal): %v", err)
	}
	dbDir := filepath.Join(realRepo, "db")
	canonDB, err := canonicalizeRepCacheDir(dbDir)
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	// Passing a different directory identity at canonDB while repoAVFS still holds
	// active references must fail acquireRepoVFS on every OS rather than overwriting dirInfo.
	outDirInfo, err := outsideRoot.Stat(".")
	if err != nil {
		t.Fatalf("Stat(outsideRoot): %v", err)
	}
	if _, acqErr := acquireRepoVFS(canonDB, "replacement-id", outDirInfo); !errors.Is(acqErr, svn.ErrFSCorrupt) {
		t.Fatalf("acquireRepoVFS(replaced db while active) = %v, want ErrFSCorrupt", acqErr)
	}

	movedDB := filepath.Join(filepath.Dir(canonDB), "db-moved")
	if err = os.Rename(canonDB, movedDB); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
			// Windows NTFS blocks renaming a parent directory while an open file handle exists inside it.
			return
		}
		t.Fatalf("Rename(db): %v", err)
	}
	defer func() {
		_ = os.RemoveAll(canonDB)
		_ = os.Rename(movedDB, canonDB)
	}()

	if symErr := os.Symlink(outsideDir, canonDB); symErr != nil {
		return
	}
	swappedJournal := filepath.Join(canonDB, "rep-cache.db-journal")
	if _, _, oErr := repoAVFS.Open(swappedJournal, vfs.OpenReadOnly); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Open after <repo>/db swap = %v, want ErrFSCorrupt", oErr)
	}
	if dErr := repoAVFS.Delete(swappedJournal, false); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Delete after <repo>/db swap = %v, want ErrFSCorrupt", dErr)
	}
	gotJournal, err := outsideRoot.ReadFile("rep-cache.db-journal")
	if err != nil || string(gotJournal) != "do-not-delete" {
		t.Fatalf("outside journal after <repo>/db swap = %q (err=%v)", gotJournal, err)
	}
}

func verifyRepCacheAliasConcurrentCommits(ctx context.Context, t *testing.T, fsReal *FS, repoAVFS *repCacheRootVFS, realRepo, aliasRepo string) {
	t.Helper()
	if symErr := os.Symlink(realRepo, aliasRepo); symErr != nil {
		return
	}
	fsAlias, err := OpenWithOptions(ctx, aliasRepo, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(alias): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsAlias) })

	pReal, fErr1 := repoAVFS.FullPathname(filepath.Join(realRepo, "db", "rep-cache.db"))
	pAlias, fErr2 := repoAVFS.FullPathname(filepath.Join(aliasRepo, "db", "rep-cache.db"))
	if fErr1 != nil || fErr2 != nil || pReal != pAlias {
		t.Fatalf("FullPathname mismatch: real=(%q,%v) alias=(%q,%v)", pReal, fErr1, pAlias, fErr2)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i, handle := range []*FS{fsReal, fsAlias, fsReal, fsAlias} {
		idx := i
		h := handle
		wg.Go(func() {
			if cErr := commitSingleAliasFile(ctx, h, idx); cErr != nil {
				errCh <- cErr
			}
		})
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent alias commit error: %v", cErr)
	}
}

func commitSingleAliasFile(ctx context.Context, h *FS, idx int) error {
	head, err := h.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	tx, err := h.BeginTxn(ctx, head)
	if err != nil {
		return err
	}
	root, err := tx.Root(ctx)
	if err != nil {
		return err
	}
	file := "/alias-" + strconv.Itoa(idx) + ".txt"
	if err = root.MakeFile(ctx, file); err != nil {
		return err
	}
	if err = root.ApplyText(ctx, file, strings.NewReader("alias payload "+strconv.Itoa(idx)+"\n")); err != nil {
		return err
	}
	_, err = tx.Commit(ctx, nil, false)
	return err
}

const testWrappedSQLiteDriverName = "sqlite-test-wrapper-w12"

var registerTestSQLiteWrapperOnce sync.Once

type passthroughSQLiteDriver struct {
	inner driver.Driver
}

func (d passthroughSQLiteDriver) Open(name string) (driver.Conn, error) {
	return d.inner.Open(name)
}

func registerOnceTestSQLiteWrapper() {
	registerTestSQLiteWrapperOnce.Do(func() {
		probe, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			return
		}
		drv := probe.Driver()
		_ = probe.Close()
		sql.Register(testWrappedSQLiteDriverName, passthroughSQLiteDriver{inner: drv})
	})
}

func TestRepCacheConcurrentMissingInitSerializesCreationClose(t *testing.T) {
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "cold-repo")
	created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, created)

	canonDB, err := canonicalizeRepCacheDir(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	targetPath := filepath.Join(canonDB, "rep-cache.db")
	if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected missing initial rep-cache.db, got err=%v", statErr)
	}

	fsA, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(A): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsA) })

	fsB, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(B): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsB) })

	var (
		creationFDStillOpen atomic.Bool
		prematureVFSOpen    atomic.Bool
		hookTriggered       atomic.Bool
		bDone               = make(chan error, 1)
	)

	repCacheCreateCloseWindowHook = func() func() {
		if !hookTriggered.CompareAndSwap(false, true) {
			return nil
		}
		creationFDStillOpen.Store(true)
		go func() {
			bDone <- commitSingleAliasFile(ctx, fsB, 2)
		}()
		// Hold the creation fd open briefly while fsB races to initialize/connect.
		time.Sleep(30 * time.Millisecond)
		return func() {
			creationFDStillOpen.Store(false)
		}
	}
	repCacheVFSTestHook = func(cleanName string, isMainDB bool) func() {
		if isMainDB && cleanName == targetPath && creationFDStillOpen.Load() {
			prematureVFSOpen.Store(true)
		}
		return nil
	}
	defer func() {
		repCacheCreateCloseWindowHook = nil
		repCacheVFSTestHook = nil
	}()

	if err = commitSingleAliasFile(ctx, fsA, 1); err != nil {
		t.Fatalf("commit(fsA): %v", err)
	}
	if !hookTriggered.Load() {
		t.Fatal("expected repCacheCreateCloseWindowHook to trigger on cold rep-cache.db creation")
	}
	if bErr := <-bDone; bErr != nil {
		t.Fatalf("commit(fsB): %v", bErr)
	}
	if prematureVFSOpen.Load() {
		t.Fatal("competing *FS handle opened rep-cache.db before creator closed its O_CREATE|O_EXCL descriptor")
	}
}

func TestRepCacheExistingWALDatabaseMigratedConfined(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "wal-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	const sharedPayload = "wal-mode shared representation payload\n"
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/first.txt"); err != nil {
		t.Fatalf("MakeFile(first): %v", err)
	}
	if err = r1.ApplyText(ctx, "/first.txt", strings.NewReader(sharedPayload)); err != nil {
		t.Fatalf("ApplyText(first): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(1): %v", err)
	}
	r1RootIface, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	nFirstR1, err := r1RootIface.(*Root).NodeRevisionAt(ctx, "/first.txt")
	if err != nil {
		t.Fatalf("NodeRevisionAt(r1 /first.txt): %v", err)
	}
	testutil.Close(t, fsys)

	// Stage a WAL-mode database in a separate directory, commit r1's entry with
	// wal_autocheckpoint=0 so the row lives ONLY in the non-empty -wal sidecar,
	// and snapshot both files while rawDB remains open.
	stageWalSnapshotIntoRepo(ctx, t, filepath.Join(repoDir, "db"), nFirstR1.Text)

	walInfo, err := os.Stat(filepath.Join(repoDir, "db", "rep-cache.db-wal"))
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty rep-cache.db-wal sidecar before reopen: info=%v err=%v", walInfo, err)
	}

	reopened, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(WAL repo): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	tx2, err := reopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(2): %v", err)
	}
	if err = r2.MakeFile(ctx, "/dup.txt"); err != nil {
		t.Fatalf("MakeFile(dup): %v", err)
	}
	if err = r2.ApplyText(ctx, "/dup.txt", strings.NewReader(sharedPayload)); err != nil {
		t.Fatalf("ApplyText(dup): %v", err)
	}
	if err = r2.MakeFile(ctx, "/fresh.txt"); err != nil {
		t.Fatalf("MakeFile(fresh): %v", err)
	}
	if err = r2.ApplyText(ctx, "/fresh.txt", strings.NewReader("post-wal fresh content\n")); err != nil {
		t.Fatalf("ApplyText(fresh): %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(2) on migrated WAL rep-cache: %v", err)
	}

	// Verify /dup.txt reused r1's WAL-only representation from the migrated rep-cache.db.
	rev2Iface, err := reopened.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatalf("RevisionRoot(2): %v", err)
	}
	rev2 := rev2Iface.(*Root)
	nFirst, err := rev2.NodeRevisionAt(ctx, "/first.txt")
	if err != nil {
		t.Fatalf("NodeRevisionAt(/first.txt): %v", err)
	}
	nDup, err := rev2.NodeRevisionAt(ctx, "/dup.txt")
	if err != nil {
		t.Fatalf("NodeRevisionAt(/dup.txt): %v", err)
	}
	if nDup.Text == nil || nFirst.Text == nil || nDup.Text.Revision != nFirst.Text.Revision || nDup.Text.Item != nFirst.Text.Item {
		t.Fatalf("expected /dup.txt to share WAL-replayed /first.txt representation: first=%+v dup=%+v", nFirst.Text, nDup.Text)
	}
}

func stageWalSnapshotIntoRepo(ctx context.Context, t *testing.T, repoDBDir string, rep *Representation) {
	t.Helper()
	stageDir := t.TempDir()
	stageDBPath := filepath.Join(stageDir, "stage.db")
	rawDB, err := sql.Open("sqlite", stageDBPath)
	if err != nil {
		t.Fatalf("sql.Open(stage): %v", err)
	}
	defer func() { _ = rawDB.Close() }()
	rawDB.SetMaxOpenConns(1)

	if _, err = rawDB.ExecContext(ctx, `CREATE TABLE rep_cache (
 hash TEXT NOT NULL PRIMARY KEY, revision INTEGER NOT NULL, offset INTEGER NOT NULL,
 size INTEGER NOT NULL, expanded_size INTEGER NOT NULL) WITHOUT ROWID; PRAGMA user_version=2;`); err != nil {
		t.Fatalf("create stage schema: %v", err)
	}
	var mode string
	if err = rawDB.QueryRowContext(ctx, "PRAGMA journal_mode=WAL;").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("PRAGMA journal_mode=WAL = (%q, %v)", mode, err)
	}
	if _, err = rawDB.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0;"); err != nil {
		t.Fatalf("PRAGMA wal_autocheckpoint=0: %v", err)
	}
	if _, err = rawDB.ExecContext(ctx,
		`INSERT INTO rep_cache (hash,revision,offset,size,expanded_size) VALUES (?,?,?,?,?)`,
		rep.SHA1, rep.Revision, rep.Item, rep.Length, rep.ExpandedSize,
	); err != nil {
		t.Fatalf("insert WAL-only row: %v", err)
	}

	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatalf("OpenRoot(stageDir): %v", err)
	}
	defer func() { _ = stageRoot.Close() }()
	dbBytes, err := stageRoot.ReadFile("stage.db")
	if err != nil {
		t.Fatalf("ReadFile(stage.db): %v", err)
	}
	walBytes, err := stageRoot.ReadFile("stage.db-wal")
	if err != nil || len(walBytes) == 0 {
		t.Fatalf("ReadFile(stage.db-wal) len=%d err=%v, want non-empty WAL", len(walBytes), err)
	}

	repoRoot, err := os.OpenRoot(repoDBDir)
	if err != nil {
		t.Fatalf("OpenRoot(repoDBDir): %v", err)
	}
	defer func() { _ = repoRoot.Close() }()
	_ = repoRoot.Remove("rep-cache.db")
	_ = repoRoot.Remove("rep-cache.db-journal")
	_ = repoRoot.Remove("rep-cache.db-wal")
	_ = repoRoot.Remove("rep-cache.db-shm")
	if err = repoRoot.WriteFile("rep-cache.db", dbBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(rep-cache.db): %v", err)
	}
	if err = repoRoot.WriteFile("rep-cache.db-wal", walBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(rep-cache.db-wal): %v", err)
	}
}

func TestRepCacheColdInitParentSwapAndInRootSidecarSymlinkRejected(t *testing.T) {
	ctx := t.Context()

	// Part 1: Cold-cache parent <repo>/db swap after VFS registration must fail
	// ensureRepCacheFileInVerifiedRoot before creating an external rep-cache.db.
	coldRepo := filepath.Join(t.TempDir(), "cold-swap-repo")
	created, err := Create(ctx, coldRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(coldRepo): %v", err)
	}
	testutil.Close(t, created)

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("current", []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(outside current): %v", err)
	}

	coldFS, err := Open(ctx, coldRepo)
	if err != nil {
		t.Fatalf("Open(coldRepo): %v", err)
	}
	coldFS.config.FailStop = true
	t.Cleanup(func() { testutil.Close(t, coldFS) })

	verifyColdInitParentSwap(ctx, t, coldFS, coldRepo, outsideDir, outsideRoot)

	// Part 2: In-root relative symlink swap on sidecar (rep-cache.db-journal -> current)
	// must be rejected at VFS Open without corrupting or truncating db/current.
	sidecarRepo := filepath.Join(t.TempDir(), "sidecar-repo")
	sideFS, err := Create(ctx, sidecarRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(sidecarRepo): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, sideFS) })
	if err = commitSingleAliasFile(ctx, sideFS, 1); err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	canonSideDB, err := canonicalizeRepCacheDir(filepath.Join(sidecarRepo, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir(sidecar): %v", err)
	}
	journalTarget := filepath.Join(canonSideDB, "rep-cache.db-journal")
	sidecarSwapped := false
	sidecarSkip := false

	repCacheVFSTestHook = func(cleanName string, isMainDB bool) func() {
		if isMainDB || cleanName != journalTarget {
			return nil
		}
		_ = os.Remove(journalTarget)
		if sErr := os.Symlink("current", journalTarget); sErr != nil {
			sidecarSkip = true
			return nil
		}
		sidecarSwapped = true
		return func() {
			_ = os.Remove(journalTarget)
		}
	}
	defer func() { repCacheVFSTestHook = nil }()

	txSide, err := sideFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(side): %v", err)
	}
	rSide, err := txSide.Root(ctx)
	if err != nil {
		t.Fatalf("Root(side): %v", err)
	}
	if err = rSide.MakeFile(ctx, "/sidecar.txt"); err != nil {
		t.Fatalf("MakeFile(side): %v", err)
	}
	if err = rSide.ApplyText(ctx, "/sidecar.txt", strings.NewReader("sidecar test\n")); err != nil {
		t.Fatalf("ApplyText(side): %v", err)
	}
	_, sideCommitErr := txSide.Commit(ctx, nil, false)
	if sidecarSkip {
		t.Skip("symlinks unavailable in test environment")
	}
	if !sidecarSwapped {
		t.Fatal("expected repCacheVFSTestHook to intercept rep-cache.db-journal open")
	}
	if sideCommitErr == nil {
		t.Fatal("Commit succeeded despite rep-cache.db-journal -> current in-root symlink")
	}
	sideDBRoot, err := os.OpenRoot(canonSideDB)
	if err != nil {
		t.Fatalf("OpenRoot(canonSideDB): %v", err)
	}
	curBytes, err := sideDBRoot.ReadFile("current")
	_ = sideDBRoot.Close()
	if err != nil || string(curBytes) != "2\n" {
		t.Fatalf("db/current after in-root journal symlink attempt = %q (err=%v), want \"2\\n\"", curBytes, err)
	}
}

func verifyColdInitParentSwap(ctx context.Context, t *testing.T, coldFS *FS, coldRepo, outsideDir string, outsideRoot *os.Root) {
	t.Helper()
	canonColdDB, err := canonicalizeRepCacheDir(filepath.Join(coldRepo, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir(cold): %v", err)
	}
	movedDB := filepath.Join(filepath.Dir(canonColdDB), "cold-db-moved")
	swappedParent := false
	skipSym := false

	tx, err := coldFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(cold): %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root(cold): %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/cold.txt"); err != nil {
		t.Fatalf("MakeFile(cold): %v", err)
	}

	repCacheAfterRegisterVFSHook = func() {
		if swappedParent {
			return
		}
		if rErr := os.Rename(canonColdDB, movedDB); rErr != nil {
			skipSym = true
			return
		}
		if sErr := os.Symlink(outsideDir, canonColdDB); sErr != nil {
			_ = os.Rename(movedDB, canonColdDB)
			skipSym = true
			return
		}
		swappedParent = true
	}
	defer func() {
		repCacheAfterRegisterVFSHook = nil
		if swappedParent {
			_ = os.Remove(canonColdDB)
			_ = os.Rename(movedDB, canonColdDB)
		}
	}()

	applyErr := txRoot.ApplyText(ctx, "/cold.txt", strings.NewReader("cold swap payload\n"))
	if swappedParent {
		_ = os.Remove(canonColdDB)
		_ = os.Rename(movedDB, canonColdDB)
		swappedParent = false
	}
	if skipSym {
		return
	}
	if !errors.Is(applyErr, svn.ErrFSCorrupt) {
		t.Fatalf("ApplyText during cold parent db swap = %v, want ErrFSCorrupt", applyErr)
	}
	if _, statErr := outsideRoot.Lstat("rep-cache.db"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("outsideDir/rep-cache.db created despite parent db swap: err=%v", statErr)
	}
}

func TestRepCacheVFSInUseRetainedAndQuarantinedLockerLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dirInfo, err := os.Stat(canonDir)
	if err != nil {
		t.Fatalf("Stat(canonDir): %v", err)
	}
	dbID := "test-lifecycle-uuid:" + canonDir
	inst, err := acquireRepoVFS(canonDir, dbID, dirInfo)
	if err != nil {
		t.Fatalf("acquireRepoVFS: %v", err)
	}
	defer func() { _ = releaseRepoVFS(inst) }()

	// Hold a live SQLite connection on inst.vfsName so vfsHandle.Close() sees an
	// active vfs.File and returns vfs.ErrInUse when releaseRepoVFS drops regRefs to 0.
	dbPath := filepath.Join(canonDir, "rep-cache.db")
	slashPath := filepath.ToSlash(dbPath)
	if slashPath[0] != '/' {
		slashPath = "/" + slashPath
	}
	u := url.URL{Scheme: "file", Path: slashPath, RawQuery: "vfs=" + inst.vfsName}
	liveDB, err := sql.Open(defaultSQLiteDriverName, u.String())
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	liveConn, err := liveDB.Conn(ctx)
	if err != nil {
		_ = liveDB.Close()
		t.Fatalf("liveDB.Conn: %v", err)
	}
	if _, err = liveConn.ExecContext(ctx, "CREATE TABLE t(x INTEGER)"); err != nil {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("CREATE TABLE on confined VFS: %v", err)
	}
	initialMode, releaseInitialMode, err := acquireRepCacheMode(dbID, "vfs:modernc")
	if err != nil {
		t.Fatalf("acquireRepCacheMode(initial): %v", err)
	}
	releaseInitialMode()

	if closeErr := releaseRepoVFS(inst); !errors.Is(closeErr, vfs.ErrInUse) {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("releaseRepoVFS with open SQLite conn = %v, want vfs.ErrInUse", closeErr)
	}
	// While inst remains retained at regRefs == 0 on vfs.ErrInUse, a custom
	// driver must still be blocked and built-in opens must share initialMode.initMu.
	if _, _, modeErr := acquireRepCacheMode(dbID, "driver:custom"); !errors.Is(modeErr, svn.ErrSQLiteError) {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("acquireRepCacheMode(custom) during retained VFS = %v, want ErrSQLiteError", modeErr)
	}
	reusedMode, releaseReusedMode, err := acquireRepCacheMode(dbID, "vfs:modernc")
	if err != nil {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("acquireRepCacheMode(reused): %v", err)
	}
	releaseReusedMode()
	if reusedMode != initialMode {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("acquireRepCacheMode after ErrInUse returned %p, want retained %p", reusedMode, initialMode)
	}
	reused, err := acquireRepoVFS(canonDir, dbID, dirInfo)
	if err != nil {
		_ = liveConn.Close()
		_ = liveDB.Close()
		t.Fatalf("acquireRepoVFS after ErrInUse: %v", err)
	}
	if reused != inst {
		_ = liveConn.Close()
		_ = liveDB.Close()
		_ = releaseRepoVFS(reused)
		t.Fatalf("acquireRepoVFS returned %p after ErrInUse, want retained %p", reused, inst)
	}
	_ = liveConn.Close()
	if err = liveDB.Close(); err != nil {
		t.Fatalf("liveDB.Close: %v", err)
	}

	// Simulate an unlock failure on Locker.Close() while fsFile still holds a
	// reference to the shared repCacheHostDB: d must stay quarantined until
	// fsFile closes, then allow fresh Open + OpenLock once d.f.Close() completes.
	fsFile, _, err := inst.Open(dbPath, vfs.OpenMainDB|vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatalf("inst.Open: %v", err)
	}
	inst.mu.Lock()
	hostDB := inst.dbs[filepath.Clean(dbPath)]
	if hostDB == nil {
		inst.mu.Unlock()
		_ = fsFile.Close()
		t.Fatal("missing hostDB entry for open vfs.File")
	}
	hostDB.refs++
	hostDB.locker = true
	inst.mu.Unlock()

	simErr := errors.New("simulated unlock failure")
	if err = inst.finishLockerClose(hostDB, simErr); !errors.Is(err, simErr) {
		_ = fsFile.Close()
		t.Fatalf("finishLockerClose = %v, want simulated unlock failure", err)
	}
	if _, err = inst.OpenLock(dbPath); err == nil {
		_ = fsFile.Close()
		t.Fatal("OpenLock succeeded on quarantined repCacheHostDB")
	}
	if _, _, err = inst.Open(dbPath, vfs.OpenMainDB|vfs.OpenReadWrite); err == nil {
		_ = fsFile.Close()
		t.Fatal("Open succeeded while repCacheHostDB was quarantined")
	}
	if err = fsFile.Close(); err != nil {
		t.Fatalf("fsFile.Close: %v", err)
	}

	freshFile, _, err := inst.Open(dbPath, vfs.OpenMainDB|vfs.OpenReadWrite)
	if err != nil {
		t.Fatalf("Open after quarantined descriptor closed: %v", err)
	}
	locker, err := inst.OpenLock(dbPath)
	if err != nil {
		_ = freshFile.Close()
		t.Fatalf("OpenLock after quarantined descriptor closed: %v", err)
	}
	if reserved, crErr := locker.CheckReserved(); crErr != nil || reserved {
		_ = locker.Close()
		_ = freshFile.Close()
		t.Fatalf("locker.CheckReserved() = (%v, %v), want (false, nil)", reserved, crErr)
	}
	if err = locker.Close(); err != nil {
		_ = freshFile.Close()
		t.Fatalf("locker.Close: %v", err)
	}
	if err = freshFile.Close(); err != nil {
		t.Fatalf("freshFile.Close: %v", err)
	}
	if err = releaseRepoVFS(reused); err != nil {
		t.Fatalf("final releaseRepoVFS: %v", err)
	}
	_, releaseCustomMode, err := acquireRepCacheMode(dbID, "driver:custom")
	if err != nil {
		t.Fatalf("acquireRepCacheMode(custom) after VFS fully closed: %v", err)
	}
	releaseCustomMode()
}

func TestRepCacheVFSOpenExclusiveRejectsExistingFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dirInfo, err := os.Stat(canonDir)
	if err != nil {
		t.Fatalf("Stat(canonDir): %v", err)
	}
	inst, err := acquireRepoVFS(canonDir, "test-excl-uuid:"+canonDir, dirInfo)
	if err != nil {
		t.Fatalf("acquireRepoVFS: %v", err)
	}
	defer func() { _ = releaseRepoVFS(inst) }()

	mjPath := filepath.Join(canonDir, "rep-cache.db-mj123456789")
	exclFlags := vfs.OpenSuperJournal | vfs.OpenReadWrite | vfs.OpenCreate | vfs.OpenExclusive
	f, _, err := inst.Open(mjPath, exclFlags)
	if err != nil {
		t.Fatalf("initial exclusive Open(super-journal): %v", err)
	}
	if _, err = f.WriteAt([]byte("original-super-journal"), 0); err != nil {
		_ = f.Close()
		t.Fatalf("WriteAt(super-journal): %v", err)
	}
	if err = f.Close(); err != nil {
		t.Fatalf("Close(super-journal): %v", err)
	}
	if _, _, err = inst.Open(mjPath, exclFlags); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second exclusive Open(super-journal) = %v, want os.ErrExist", err)
	}
	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	gotBytes, err := dbRoot.ReadFile("rep-cache.db-mj123456789")
	if err != nil || string(gotBytes) != "original-super-journal" {
		t.Fatalf("super-journal contents = %q (err=%v), want original-super-journal", gotBytes, err)
	}

	dbPath := filepath.Join(canonDir, "rep-cache.db")
	mainExcl := vfs.OpenMainDB | vfs.OpenReadWrite | vfs.OpenCreate | vfs.OpenExclusive
	dbFile, _, err := inst.Open(dbPath, mainExcl)
	if err != nil {
		t.Fatalf("initial exclusive Open(main DB): %v", err)
	}
	if _, _, err = inst.Open(dbPath, mainExcl); !errors.Is(err, os.ErrExist) {
		_ = dbFile.Close()
		t.Fatalf("second exclusive Open(active main DB) = %v, want os.ErrExist", err)
	}
	if err = dbFile.Close(); err != nil {
		t.Fatalf("Close(main DB): %v", err)
	}
	if _, _, err = inst.Open(dbPath, mainExcl); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive Open(on-disk main DB) = %v, want os.ErrExist", err)
	}
}

type mockRangeKernel struct {
	held   map[uint32]bool
	lock   func(exclusive bool, offset, length uint32) error
	unlock func(offset, length uint32) error
}

func newMockRangeKernel() (*mockRangeKernel, *sqliteRangeLockState) {
	k := &mockRangeKernel{held: make(map[uint32]bool)}
	st := &sqliteRangeLockState{
		lockFn: func(exclusive bool, offset, length uint32) error {
			if k.lock != nil {
				if err := k.lock(exclusive, offset, length); err != nil {
					return err
				}
			}
			k.held[offset] = true
			return nil
		},
		unlockFn: func(offset, length uint32) error {
			if k.unlock != nil {
				if err := k.unlock(offset, length); err != nil {
					return err
				}
			}
			delete(k.held, offset)
			return nil
		},
	}
	return k, st
}

func TestSQLiteRangeLockStatePartialFailureAndRollbackRecovery(t *testing.T) {
	t.Parallel()
	verifySharedLockPendingUnlockFailure(t)
	verifyExclusiveRollbackRestoreFailure(t)
	verifyCheckReservedUnlockFailure(t)
}

func verifySharedLockPendingUnlockFailure(t *testing.T) {
	t.Helper()
	// Case 1: shared-range lock succeeds, releasing temporary pending byte fails.
	k, st := newMockRangeKernel()
	k.unlock = func(offset, _ uint32) error {
		if offset == sqlitePendingByte {
			return errors.New("injected pending unlock failure")
		}
		return nil
	}
	err := st.Lock(vfs.LockShared)
	if err == nil || errors.Is(err, vfs.ErrBusy) {
		t.Fatalf("Lock(LockShared) on pending-unlock failure = %v, want non-ErrBusy error", err)
	}
	if !st.pending || !st.shared {
		t.Fatalf("state after pending-unlock failure: pending=%v shared=%v, want true/true", st.pending, st.shared)
	}
	k.unlock = nil
	if err = st.Unlock(vfs.LockNone); err != nil {
		t.Fatalf("Unlock(LockNone) recovery: %v", err)
	}
	if len(k.held) != 0 || st.pending || st.shared {
		t.Fatalf("leaked kernel locks after recovery: held=%v state=%+v", k.held, st)
	}

	// Case 2: shared-range lock returns ErrBusy AND releasing pending byte fails.
	k.lock = func(_ bool, offset, _ uint32) error {
		if offset == sqliteSharedFirstByte {
			return vfs.ErrBusy
		}
		return nil
	}
	k.unlock = func(offset, _ uint32) error {
		if offset == sqlitePendingByte {
			return errors.New("injected pending unlock failure")
		}
		return nil
	}
	err = st.Lock(vfs.LockShared)
	if err == nil || errors.Is(err, vfs.ErrBusy) {
		t.Fatalf("Lock(LockShared) busy+unlock failure = %v, want non-ErrBusy error", err)
	}
	k.lock, k.unlock = nil, nil
	if err = st.Unlock(vfs.LockNone); err != nil || len(k.held) != 0 {
		t.Fatalf("Unlock(LockNone) after busy+unlock failure: err=%v held=%v", err, k.held)
	}
}

func verifyExclusiveRollbackRestoreFailure(t *testing.T) {
	t.Helper()
	k, st := newMockRangeKernel()
	if err := st.Lock(vfs.LockShared); err != nil {
		t.Fatalf("Lock(LockShared): %v", err)
	}
	// Clean ErrBusy contention preserves shared lock and releases temp pending.
	k.lock = func(exclusive bool, offset, _ uint32) error {
		if exclusive && offset == sqliteSharedFirstByte {
			return vfs.ErrBusy
		}
		return nil
	}
	if err := st.Lock(vfs.LockExclusive); !errors.Is(err, vfs.ErrBusy) {
		t.Fatalf("Lock(LockExclusive) clean contention = %v, want ErrBusy", err)
	}
	if !st.shared || st.pending || !k.held[sqliteSharedFirstByte] || k.held[sqlitePendingByte] {
		t.Fatalf("unexpected state after clean ErrBusy: held=%v state=%+v", k.held, st)
	}

	// Exclusive fails with ErrBusy AND restoring shared range ALSO fails (even
	// with ErrBusy) plus temp-pending unlock fails: must surface non-ErrBusy!
	k.lock = func(_ bool, offset, _ uint32) error {
		if offset == sqliteSharedFirstByte {
			return vfs.ErrBusy
		}
		return nil
	}
	k.unlock = func(offset, _ uint32) error {
		if offset == sqlitePendingByte {
			return errors.New("temp pending unlock failure")
		}
		return nil
	}
	err := st.Lock(vfs.LockExclusive)
	if err == nil || errors.Is(err, vfs.ErrBusy) {
		t.Fatalf("Lock(LockExclusive) failed shared restore = %v, want non-ErrBusy error", err)
	}
	if st.shared || !st.pending {
		t.Fatalf("state after failed shared restore: shared=%v pending=%v, want false/true", st.shared, st.pending)
	}
	k.lock, k.unlock = nil, nil
	if err = st.Unlock(vfs.LockNone); err != nil || len(k.held) != 0 {
		t.Fatalf("Unlock(LockNone) recovery: err=%v held=%v", err, k.held)
	}
}

func verifyCheckReservedUnlockFailure(t *testing.T) {
	t.Helper()
	// Exercise CheckReserved through modernc.org/sqlite/vfs's real
	// rwCheckReservedLock -> reserved() adapter via two independent VFS
	// registrations sharing a simulated Windows per-handle LockFileEx table.
	ctx := t.Context()
	dir := t.TempDir()
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dirInfo, err := os.Stat(canonDir)
	if err != nil {
		t.Fatalf("Stat(canonDir): %v", err)
	}
	baseVFS := &repCacheRootVFS{
		canonDir: canonDir,
		dbID:     "test-adapter-probe:" + canonDir,
		dirInfo:  dirInfo,
		dbs:      make(map[string]*repCacheHostDB),
		opening:  make(map[string]chan struct{}),
	}
	kernel := newSimWinLockTable()

	vfsAName, vfsAHandle, err := vfs.Register(&simWinAdapterVFS{repCacheRootVFS: baseVFS, kernel: kernel})
	if err != nil {
		t.Fatalf("vfs.Register(A): %v", err)
	}
	defer func() { _ = vfsAHandle.Close() }()

	vfsBName, vfsBHandle, err := vfs.Register(&simWinAdapterVFS{repCacheRootVFS: baseVFS, kernel: kernel})
	if err != nil {
		t.Fatalf("vfs.Register(B): %v", err)
	}
	defer func() { _ = vfsBHandle.Close() }()

	dbPath := filepath.Join(canonDir, "rep-cache.db")
	slashPath := filepath.ToSlash(dbPath)
	if slashPath[0] != '/' {
		slashPath = "/" + slashPath
	}
	dsnA := (&url.URL{Scheme: "file", Path: slashPath, RawQuery: "vfs=" + vfsAName}).String()
	dsnB := (&url.URL{Scheme: "file", Path: slashPath, RawQuery: "vfs=" + vfsBName}).String()

	dbA, err := sql.Open(defaultSQLiteDriverName, dsnA)
	if err != nil {
		t.Fatalf("sql.Open(A): %v", err)
	}
	defer func() { _ = dbA.Close() }()

	if _, err = dbA.ExecContext(ctx, "CREATE TABLE t(x INTEGER); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatalf("seed table on dbA: %v", err)
	}

	// Keep connA0 holding LockShared on vfsA (ls.shared >= 1) while planting a
	// rollback journal file so connA1's SELECT calls modernc's reserved() ->
	// CheckReserved() AND connA1's error cleanup never reaches Unlock(LockNone).
	txA0, err := dbA.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTx(txA0): %v", err)
	}
	defer func() { _ = txA0.Rollback() }()
	var got int
	if err = txA0.QueryRowContext(ctx, "SELECT x FROM t").Scan(&got); err != nil {
		t.Fatalf("txA0 SELECT: %v", err)
	}

	dbRoot, err := os.OpenRoot(canonDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	// Non-empty header triggers SQLite pager's hot-journal xCheckReservedLock check.
	if err = dbRoot.WriteFile("rep-cache.db-journal", make([]byte, 512), 0o600); err != nil {
		t.Fatalf("plant journal: %v", err)
	}

	kernel.failProbeUnlock.Store(true)
	connA1, err := dbA.Conn(ctx)
	if err != nil {
		t.Fatalf("dbA.Conn(connA1): %v", err)
	}
	defer func() { _ = connA1.Close() }()
	if err = connA1.QueryRowContext(ctx, "SELECT x FROM t").Scan(&got); err == nil {
		t.Fatal("connA1 SELECT succeeded despite injected CheckReserved probe unlock failure")
	}
	if !kernel.probeUnlockFailed.Load() {
		t.Fatal("expected CheckReserved probe unlock fault to fire through modernc adapter")
	}
	kernel.failProbeUnlock.Store(false)
	_ = dbRoot.Remove("rep-cache.db-journal")

	// While txA0 STILL holds LockShared on vfsA (so Unlock(LockNone) has NOT run
	// on vfsA), a writer on vfsB must be able to acquire LockReserved via BEGIN
	// IMMEDIATE, proving the closed probe handle did not strand sqliteReservedByte.
	dbB, err := sql.Open(defaultSQLiteDriverName, dsnB)
	if err != nil {
		t.Fatalf("sql.Open(B): %v", err)
	}
	defer func() { _ = dbB.Close() }()
	connB, err := dbB.Conn(ctx)
	if err != nil {
		t.Fatalf("dbB.Conn: %v", err)
	}
	defer func() { _ = connB.Close() }()
	if _, err = connB.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("dbB BEGIN IMMEDIATE blocked after CheckReserved probe unlock failure: %v", err)
	}
	_ = txA0.Rollback()
	if _, err = connB.ExecContext(ctx, "INSERT INTO t VALUES (2); COMMIT"); err != nil {
		t.Fatalf("dbB COMMIT: %v", err)
	}
}

type simWinRangeHold struct {
	handleID  int64
	exclusive bool
}

type simWinLockTable struct {
	mu                sync.Mutex
	nextHandleID      int64
	locks             map[uint32][]simWinRangeHold
	failProbeUnlock   atomic.Bool
	probeUnlockFailed atomic.Bool
}

func newSimWinLockTable() *simWinLockTable {
	return &simWinLockTable{locks: make(map[uint32][]simWinRangeHold)}
}

func (t *simWinLockTable) openHandle(isProbe bool) sqliteRangeProbe {
	t.mu.Lock()
	t.nextHandleID++
	id := t.nextHandleID
	t.mu.Unlock()

	return sqliteRangeProbe{
		lockFn: func(exclusive bool, offset, _ uint32) error {
			t.mu.Lock()
			defer t.mu.Unlock()
			for _, h := range t.locks[offset] {
				if h.handleID != id && (exclusive || h.exclusive) {
					return vfs.ErrBusy
				}
			}
			t.locks[offset] = append(t.locks[offset], simWinRangeHold{handleID: id, exclusive: exclusive})
			return nil
		},
		unlockFn: func(offset, _ uint32) error {
			if isProbe && offset == sqliteReservedByte && t.failProbeUnlock.Load() {
				t.probeUnlockFailed.Store(true)
				return errors.New("simulated UnlockFileEx failure on reserved probe handle")
			}
			t.mu.Lock()
			defer t.mu.Unlock()
			cur := t.locks[offset]
			for i, h := range cur {
				if h.handleID == id {
					t.locks[offset] = append(cur[:i], cur[i+1:]...)
					return nil
				}
			}
			return errors.New("range not locked by handle")
		},
		closeFn: func() error {
			t.mu.Lock()
			defer t.mu.Unlock()
			for off, cur := range t.locks {
				kept := cur[:0]
				for _, h := range cur {
					if h.handleID != id {
						kept = append(kept, h)
					}
				}
				t.locks[off] = kept
			}
			return nil
		},
	}
}

type simWinAdapterVFS struct {
	*repCacheRootVFS
	kernel *simWinLockTable
}

type simWinAdapterLocker struct {
	sqliteRangeLockState
	closeHandle func() error
}

func (l *simWinAdapterLocker) Close() error {
	return errors.Join(l.unlockAll(), l.closeHandle())
}

//nolint:ireturn // required by modernc.org/sqlite/vfs.LockOpener
func (v *simWinAdapterVFS) OpenLock(string) (vfs.Locker, error) {
	mainHandle := v.kernel.openHandle(false)
	lk := &simWinAdapterLocker{closeHandle: mainHandle.closeFn}
	lk.lockFn = mainHandle.lockFn
	lk.unlockFn = mainHandle.unlockFn
	lk.openProbeFn = func() (sqliteRangeProbe, error) {
		return v.kernel.openHandle(true), nil
	}
	return lk, nil
}

func TestRepCacheLiveConnectionRegularFileReplacementRejected(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	fs1, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, fs1)

	fs1, err = OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(fs1): %v", err)
	}
	defer func() { _ = fs1.Close() }()

	commitSingleFile := func(f *FS, base svn.Revnum, name, content string) error {
		tx, bErr := f.BeginTxn(ctx, base)
		if bErr != nil {
			return bErr
		}
		defer func() { _ = tx.Abort(ctx) }()
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			return rErr
		}
		if mErr := root.MakeFile(ctx, name); mErr != nil {
			return mErr
		}
		if aErr := root.ApplyText(ctx, name, strings.NewReader(content)); aErr != nil {
			return aErr
		}
		_, cErr := tx.Commit(ctx, nil, false)
		return cErr
	}

	if err = commitSingleFile(fs1, 0, "/r1.txt", "first revision\n"); err != nil {
		t.Fatalf("commit r1 on fs1: %v", err)
	}

	// Build a distinct valid regular SQLite file and atomically replace rep-cache.db
	// while fs1 retains its live pooled rep-cache connection.
	donorRepo := filepath.Join(t.TempDir(), "donor")
	donorFS, err := Create(ctx, donorRepo, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(donor): %v", err)
	}
	if err = commitSingleFile(donorFS, 0, "/donor.txt", "donor\n"); err != nil {
		testutil.Close(t, donorFS)
		t.Fatalf("commit donor: %v", err)
	}
	testutil.Close(t, donorFS)
	donorRoot, err := os.OpenRoot(filepath.Join(donorRepo, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(donor): %v", err)
	}
	replacementBytes, err := donorRoot.ReadFile("rep-cache.db")
	_ = donorRoot.Close()
	if err != nil {
		t.Fatalf("ReadFile(donor rep-cache.db): %v", err)
	}

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(repo db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if err = dbRoot.WriteFile("rep-cache.db.new", replacementBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(rep-cache.db.new): %v", err)
	}
	if err = dbRoot.Rename("rep-cache.db.new", "rep-cache.db"); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("platform disallows renaming over open rep-cache.db: %v", err)
		}
		t.Fatalf("Rename replacement over live rep-cache.db: %v", err)
	}

	// Second FS handle must reject reusing fs1's detached descriptor rather than
	// pairing the unlinked database inode with the replacement's journal path.
	fs2, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(fs2): %v", err)
	}
	defer func() { _ = fs2.Close() }()

	if err = commitSingleFile(fs2, 1, "/r2.txt", "second revision\n"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("fs2 Commit after regular-file replacement = %v, want ErrFSCorrupt", err)
	}
	afterFS2Bytes, err := dbRoot.ReadFile("rep-cache.db")
	if err != nil || !bytes.Equal(afterFS2Bytes, replacementBytes) {
		t.Fatalf("replacement rep-cache.db mutated after rejected fs2 reuse (err=%v)", err)
	}
	// Note: commitSingleFile published r2 before post-commit cacheReps returned ErrFSCorrupt;
	// verify fs1's retained connection also detects the replacement on r3.
	if err = commitSingleFile(fs1, 2, "/r3.txt", "third revision\n"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("fs1 Commit after regular-file replacement = %v, want ErrFSCorrupt", err)
	}

	if err = fs1.Close(); err != nil {
		t.Fatalf("fs1.Close: %v", err)
	}
	if err = fs2.Close(); err != nil {
		t.Fatalf("fs2.Close: %v", err)
	}

	// Once all handles to the detached inode are closed, a fresh FS opens the
	// replacement regular file cleanly.
	fs3, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(fs3): %v", err)
	}
	defer func() { _ = fs3.Close() }()
	if err = commitSingleFile(fs3, 3, "/r4.txt", "fourth revision\n"); err != nil {
		t.Fatalf("fs3 Commit on replacement rep-cache.db: %v", err)
	}
}

func TestRepCacheIdentitySwapAndRestoreCannotSplitVFS(t *testing.T) {
	// Not parallel: exercises package-level repCacheAfterOpenDirRootHook and
	// repCacheAfterRegisterVFSHook around openConfinedRepCacheDB.
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	fs1, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, fs1)

	fs1, err = OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(fs1): %v", err)
	}
	defer func() { _ = fs1.Close() }()

	tx1, err := fs1.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(fs1): %v", err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatalf("Root(fs1): %v", err)
	}
	if err = r1.MakeFile(ctx, "/r1.txt"); err != nil {
		t.Fatalf("MakeFile(fs1): %v", err)
	}
	if err = r1.ApplyText(ctx, "/r1.txt", strings.NewReader("r1\n")); err != nil {
		t.Fatalf("ApplyText(fs1): %v", err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(fs1): %v", err)
	}

	canonDB, err := canonicalizeRepCacheDir(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	origVFS := activeRepCacheVFSForRepo(canonDB)
	if origVFS == nil {
		t.Fatal("expected active repCacheRootVFS after fs1 commit")
	}
	// Direct guard: conflicting dbID with matching dirInfo on an active path is rejected.
	if _, acqErr := acquireRepoVFS(canonDB, origVFS.dbID+":foreign", origVFS.dirInfo); !errors.Is(acqErr, svn.ErrFSCorrupt) {
		t.Fatalf("acquireRepoVFS(conflicting dbID) = %v, want ErrFSCorrupt", acqErr)
	}

	// End-to-end swap-and-restore between opening dbRoot and VFS registration:
	// deriving dirInfo and dbID from the same dbRoot must keep fs2 bound to origVFS.
	movedDB := filepath.Join(filepath.Dir(canonDB), "db-moved")
	decoyDir := t.TempDir()
	swapped := false
	restoreDB := func() {
		if swapped {
			_ = os.Remove(canonDB)
			_ = os.Rename(movedDB, canonDB)
			swapped = false
		}
	}
	repCacheAfterOpenDirRootHook = func() {
		if swapped {
			return
		}
		if rErr := os.Rename(canonDB, movedDB); rErr != nil {
			return
		}
		if sErr := os.Symlink(decoyDir, canonDB); sErr != nil {
			_ = os.Rename(movedDB, canonDB)
			return
		}
		swapped = true
	}
	repCacheAfterRegisterVFSHook = restoreDB
	defer func() {
		repCacheAfterOpenDirRootHook = nil
		repCacheAfterRegisterVFSHook = nil
		restoreDB()
	}()

	fs2, err := OpenWithOptions(ctx, repoDir, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(fs2): %v", err)
	}
	defer func() { _ = fs2.Close() }()
	tx2, err := fs2.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(fs2): %v", err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatalf("Root(fs2): %v", err)
	}
	if err = r2.MakeFile(ctx, "/r2.txt"); err != nil {
		t.Fatalf("MakeFile(fs2): %v", err)
	}
	if err = r2.ApplyText(ctx, "/r2.txt", strings.NewReader("r2\n")); err != nil {
		t.Fatalf("ApplyText(fs2): %v", err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(fs2) across swap-and-restore: %v", err)
	}
	if gotVFS := activeRepCacheVFSForRepo(canonDB); gotVFS != origVFS {
		t.Fatalf("activeRepCacheVFSForRepo after swap-and-restore = %p, want %p", gotVFS, origVFS)
	}
}
