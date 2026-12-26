package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestInstallFileExternalRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.Externals(canceled); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct cancellation, got %v", err)
	}
	if err := db.recordUpdateExternals(ctx, "", "trunk", []byte(`'local \'file' -r 7 https://example.test/file@8`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER reject_external BEFORE UPDATE ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'reject external'); END`); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(db.RootPath(), "local 'file")
	err := db.InstallFileExternal(ctx, target, db.RepositoryRoot(), db.RepositoryUUID(), "file", 7, nil, []byte("base"), 7, time.Time{}, "", false)
	if err == nil || errors.Unwrap(err) == nil || !strings.Contains(err.Error(), "update file external registration") {
		t.Fatalf("expected wrapped registration failure, got %v", err)
	}
	if _, err = db.Info(ctx, target); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("node after rollback: %v", err)
	}
	entries, err := db.Externals(ctx)
	if err != nil || len(entries) != 1 || entries[0].Kind != svn.NodeDir || entries[0].OperativeRevision != 7 || entries[0].PegRevision != 7 {
		t.Fatalf("legacy registration after rollback = %+v, %v", entries, err)
	}
}

func TestFileExternalLocalEdits(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	if err := db.recordUpdateExternals(ctx, "", "trunk", []byte(`-r2 ^/file@HEAD vendor/file`)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(db.RootPath(), "vendor", "file")
	install := func(rev svn.Revnum, text string) {
		t.Helper()
		if err := db.InstallFileExternal(ctx, target, db.RepositoryRoot(), db.RepositoryUUID(), "/file", rev, nil, []byte(text), rev, time.Time{}, "", false); err != nil {
			t.Fatal(err)
		}
	}
	const base = "one\ntwo\nthree\n"
	install(1, base)
	if err := os.WriteFile(target, []byte("mine\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	install(1, base)
	install(2, "one\ntwo\ntheirs\n")
	entries, err := db.Externals(ctx)
	if err != nil || len(entries) != 1 || entries[0].Kind != svn.NodeFile || entries[0].Peg.Kind != svn.RevisionHead || entries[0].PegRevision != svn.InvalidRevnum {
		t.Fatalf("registration = %+v, %v", entries, err)
	}
	if err = db.RemoveExternal(ctx, entries[0], false); !errors.Is(err, svn.ErrWCLeftLocalMod) {
		t.Fatalf("removing modified external: %v", err)
	}
	if got := string(testutil.ReadFile(t, target)); got != "mine\ntwo\ntheirs\n" {
		t.Fatalf("merged external = %q", got)
	}
	if _, err = db.Info(ctx, target); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("the edited file is still an external: %v", err)
	}
	if entries, err = db.Externals(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("registrations after removal = %+v, %v", entries, err)
	}
	if err = os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err = db.recordUpdateExternals(ctx, "", "trunk", []byte(`-r2 ^/file@HEAD vendor/file`)); err != nil {
		t.Fatal(err)
	}
	install(1, base)
	if err = os.WriteFile(target, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if entries, err = db.Externals(ctx); err != nil || len(entries) != 1 {
		t.Fatalf("registration = %+v, %v", entries, err)
	}
	if err = db.RemoveExternal(ctx, entries[0], true); err != nil {
		t.Fatal(err)
	}
	if entries, err = db.Externals(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("registrations after forced removal = %+v, %v", entries, err)
	}
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file after forced removal: %v", err)
	}
	if _, err = os.Lstat(filepath.Dir(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty parent directory after removal: %v", err)
	}
}

func TestRemoveDirectoryExternalPreservesUnversionedFiles(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	ctx, root := t.Context(), db.RootPath()
	if err := RemoveDirectoryExternal(ctx, root); !errors.Is(err, svn.ErrClientModified) {
		t.Errorf("incomplete directory external: %v", err)
	}
	_, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE local_relpath=''`)
	testutil.Close(t, db)
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "local")
	if err = os.WriteFile(local, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = RemoveDirectoryExternal(ctx, root); !errors.Is(err, svn.ErrWCLeftLocalMod) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, ".svn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("administrative directory after removal: %v", err)
	}
	if got := string(testutil.ReadFile(t, local)); got != "keep" {
		t.Fatalf("unversioned file = %q", got)
	}
}

func TestHoldsOnlyCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	database := &Database{wcRoot: t.TempDir()}
	if _, err := database.holdsOnly(ctx, "", []string{"a"}); err != context.Canceled { //nolint:errorlint // must not be wrapped
		t.Fatalf("got %v, want the bare context error", err)
	}
}

func TestCollectExternalsClearsNonNormalOrReplacedDefiningNodes(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	// Seed four defining nodes: normal dir (kept), excluded dir (cleared),
	// dir replaced by a file (cleared), and locally deleted dir (cleared).
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'keep',0,'',1,'keep',1,'normal','dir','(svn:externals 8 ^/a ext )')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'excl',0,'',1,'excl',1,'excluded','dir')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'file',0,'',1,'file',1,'normal','file')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'del',0,'',1,'del',1,'normal','dir')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'del',1,'','base-deleted','dir')`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, def := range []string{"keep", "excl", "file", "del", "gone"} {
		ext := External{
			LocalPath:           def + "/ext",
			ParentPath:          def,
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      def,
			DefinitionReposPath: "a",
		}
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatalf("RegisterExternal(%s): %v", def, err)
		}
	}

	if err := db.RefreshExternals(ctx, db.RootPath()); err != nil {
		t.Fatalf("RefreshExternals: %v", err)
	}
	got, err := db.Externals(ctx)
	if err != nil {
		t.Fatalf("Externals: %v", err)
	}
	if len(got) != 1 || got[0].LocalPath != "keep/ext" {
		t.Fatalf("remaining externals = %+v, want only keep/ext", got)
	}
}
