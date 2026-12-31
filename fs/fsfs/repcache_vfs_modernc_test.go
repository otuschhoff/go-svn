//go:build !gosvn_no_modernc && !js && !wasip1

package fsfs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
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
	testutil.Close(t, fsys)

	// Convert db/rep-cache.db to WAL mode using standard SQLite VFS and leave
	// an uncheckpointed WAL transaction on disk before reopening through fsfs.
	repCachePath := filepath.Join(repoDir, "db", "rep-cache.db")
	rawDB, err := sql.Open("sqlite", repCachePath)
	if err != nil {
		t.Fatalf("sql.Open(raw): %v", err)
	}
	rawDB.SetMaxOpenConns(1)
	var journalMode string
	if err = rawDB.QueryRowContext(ctx, "PRAGMA journal_mode=WAL;").Scan(&journalMode); err != nil || !strings.EqualFold(journalMode, "wal") {
		_ = rawDB.Close()
		t.Fatalf("PRAGMA journal_mode=WAL = (%q, %v)", journalMode, err)
	}
	if _, err = rawDB.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0;"); err != nil {
		_ = rawDB.Close()
		t.Fatalf("PRAGMA wal_autocheckpoint=0: %v", err)
	}
	if err = rawDB.Close(); err != nil {
		t.Fatalf("rawDB.Close: %v", err)
	}
	// Remove -shm if SQLite left one after clean close; header bytes 18/19 remain 2 (WAL).
	_ = os.Remove(repCachePath + "-shm")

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

	// Verify /dup.txt reused r1's representation from the migrated rep-cache.db.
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
		t.Fatalf("expected /dup.txt to share /first.txt representation: first=%+v dup=%+v", nFirst.Text, nDup.Text)
	}
}
