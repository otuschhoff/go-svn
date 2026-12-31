//go:build !gosvn_no_modernc && !js && !wasip1

package fsfs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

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

	if _, _, oErr := repCacheVFSInstance.Open(externalSuperJournal, vfs.OpenReadOnly); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Open(external super-journal) = %v, want ErrFSCorrupt", oErr)
	}
	if _, aErr := repCacheVFSInstance.Access(externalSuperJournal, vfs.AccessExists); !errors.Is(aErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Access(external super-journal) = %v, want ErrFSCorrupt", aErr)
	}
	if dErr := repCacheVFSInstance.Delete(externalSuperJournal, false); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Delete(external super-journal) = %v, want ErrFSCorrupt", dErr)
	}
	gotKeep, err := outsideRoot.ReadFile(mjName)
	if err != nil || string(gotKeep) != "keep" {
		t.Fatalf("external super-journal after Delete = %q (err=%v), want 'keep'", gotKeep, err)
	}

	// 2. Concurrent commits via real path and symlinked repository alias resolve to
	// the same canonical FullPathname and serialize cleanly without F_SETLK clobbering.
	verifyRepCacheAliasConcurrentCommits(ctx, t, fsReal, realRepo, filepath.Join(baseTmp, "alias-repo"))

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

	// 4. Renaming <repo>/db and replacing it with a symlink to outsideDir after
	// allowDir registration is caught by openVerifiedAllowedRoot's fstatat(".")
	// os.SameFile check before Open/Delete/Access can touch outsideDir.
	verifyRepCacheParentDBSwapRejected(t, realRepo, outsideDir, outsideRoot)
}

func verifyRepCacheParentDBSwapRejected(t *testing.T, realRepo, outsideDir string, outsideRoot *os.Root) {
	t.Helper()
	if err := outsideRoot.WriteFile("rep-cache.db-journal", []byte("do-not-delete"), 0o600); err != nil {
		t.Fatalf("WriteFile(outside journal): %v", err)
	}
	dbDir := filepath.Join(realRepo, "db")
	canonDB, err := canonicalizeRepCacheDir(dbDir)
	if err != nil {
		t.Fatalf("canonicalizeRepCacheDir: %v", err)
	}
	movedDB := filepath.Join(filepath.Dir(canonDB), "db-moved")
	if err = os.Rename(canonDB, movedDB); err != nil {
		t.Fatalf("Rename(db): %v", err)
	}
	defer func() {
		_ = os.Remove(canonDB)
		_ = os.Rename(movedDB, canonDB)
	}()
	if symErr := os.Symlink(outsideDir, canonDB); symErr != nil {
		return
	}
	swappedJournal := filepath.Join(canonDB, "rep-cache.db-journal")
	if _, _, oErr := repCacheVFSInstance.Open(swappedJournal, vfs.OpenReadOnly); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Open after <repo>/db swap = %v, want ErrFSCorrupt", oErr)
	}
	if dErr := repCacheVFSInstance.Delete(swappedJournal, false); !errors.Is(dErr, svn.ErrFSCorrupt) {
		t.Fatalf("VFS.Delete after <repo>/db swap = %v, want ErrFSCorrupt", dErr)
	}
	gotJournal, err := outsideRoot.ReadFile("rep-cache.db-journal")
	if err != nil || string(gotJournal) != "do-not-delete" {
		t.Fatalf("outside journal after <repo>/db swap = %q (err=%v)", gotJournal, err)
	}
}

func verifyRepCacheAliasConcurrentCommits(ctx context.Context, t *testing.T, fsReal *FS, realRepo, aliasRepo string) {
	t.Helper()
	if symErr := os.Symlink(realRepo, aliasRepo); symErr != nil {
		return
	}
	fsAlias, err := OpenWithOptions(ctx, aliasRepo, OpenOptions{KeepRepCacheOpen: true})
	if err != nil {
		t.Fatalf("OpenWithOptions(alias): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsAlias) })

	pReal, fErr1 := repCacheVFSInstance.FullPathname(filepath.Join(realRepo, "db", "rep-cache.db"))
	pAlias, fErr2 := repCacheVFSInstance.FullPathname(filepath.Join(aliasRepo, "db", "rep-cache.db"))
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
