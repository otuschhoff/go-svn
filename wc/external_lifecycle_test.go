package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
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

	// Seed defining nodes:
	// - keep: normal dir with svn:externals (kept)
	// - inc: incomplete dir with svn:externals (kept per Apache STMT_SELECT_EXTERNAL_PROPERTIES)
	// - inc_noprops: incomplete dir with NULL properties (existing EXTERNALS kept until props arrive)
	// - inc_empty: incomplete dir with zero-length properties (existing EXTERNALS kept until props arrive)
	// - inc_cleared: incomplete dir with explicit empty skel '()' (cleared)
	// - excl/file/del/gone: non-normal or non-dir defining nodes (cleared)
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'keep',0,'',1,'keep',1,'normal','dir','(svn:externals 8 ^/a ext )')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'inc',0,'',1,'inc',1,'incomplete','dir','(svn:externals 8 ^/a ext )')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'inc_noprops',0,'',1,'inc_noprops',1,'incomplete','dir',NULL)`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'inc_empty',0,'',1,'inc_empty',1,'incomplete','dir',X'')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'inc_cleared',0,'',1,'inc_cleared',1,'incomplete','dir','()')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'excl',0,'',1,'excl',1,'excluded','dir')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'file',0,'',1,'file',1,'normal','file')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'del',0,'',1,'del',1,'normal','dir')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'del',1,'','base-deleted','dir')`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, def := range []string{"keep", "inc", "inc_noprops", "inc_empty", "inc_cleared", "excl", "file", "del", "gone"} {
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
	want := []string{"inc/ext", "inc_empty/ext", "inc_noprops/ext", "keep/ext"}
	if len(got) != len(want) {
		t.Fatalf("remaining externals = %+v, want %v", got, want)
	}
	for i, w := range want {
		if got[i].LocalPath != w {
			t.Fatalf("remaining[%d] = %q, want %q (all=%+v)", i, got[i].LocalPath, w, got)
		}
	}
}

func TestCollectExternalsPreservesTrackedFileExternalKind(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties) VALUES (1,'d',0,'',1,'d',1,'normal','dir','(svn:externals 17 ^/a/f.txt ext.txt )')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external) VALUES (1,'d/ext.txt',0,'d',1,'a/f.txt',1,'normal','file',1)`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.RefreshExternals(ctx, db.RootPath()); err != nil {
		t.Fatalf("RefreshExternals: %v", err)
	}
	got, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].LocalPath != "d/ext.txt" || got[0].Kind != svn.NodeFile {
		t.Fatalf("refreshed externals = %+v, want d/ext.txt with Kind=file", got)
	}
}

func TestRemoveFileExternalPreservesNodeOnFailure(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	filePath := filepath.Join(db.RootPath(), "ext.txt")
	if err := os.WriteFile(filePath, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'ext.txt',0,'',1,'a/ext.txt',1,'normal','file',1,6)`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	ext := External{
		LocalPath:           "ext.txt",
		ParentPath:          "",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeFile,
		DefinitionPath:      "",
		DefinitionReposPath: "a/ext.txt",
	}
	if err := db.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}

	// Cancel before removal: transaction must roll back so NODES still tracks
	// ext.txt and the file stays on disk for a clean retry.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.RemoveExternal(cancelCtx, ext, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("RemoveExternal(canceled) = %v, want context.Canceled", err)
	}
	if _, err := db.Info(ctx, filePath); err != nil {
		t.Fatalf("Info(ext.txt) after canceled removal = %v, want node preserved", err)
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("ext.txt unexpectedly deleted on canceled removal: %v", err)
	}

	// Retry with a live context must now complete cleanly.
	if err := db.RemoveExternal(ctx, ext, true); err != nil {
		t.Fatalf("retry RemoveExternal = %v, want nil", err)
	}
	if _, err := os.Stat(filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ext.txt still exists after retry removal: %v", err)
	}
	if _, err := db.Info(ctx, filePath); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("Info(ext.txt) after retry removal = %v, want ErrWCPathNotFound", err)
	}
}

func TestRemoveFileExternalWorkQueueRecovery(t *testing.T) {
	t.Parallel()
	t.Run("directory_obstruction_returns_obstructed_even_with_force", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		vendorDir := filepath.Join(db.RootPath(), "vendor")
		targetPath := filepath.Join(vendorDir, "obstructed.txt")
		if err := os.MkdirAll(filepath.Join(targetPath, "child"), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'vendor/obstructed.txt',0,'vendor',1,'a/obstructed.txt',1,'normal','file',1,5)`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		ext := External{
			LocalPath:           "vendor/obstructed.txt",
			ParentPath:          "vendor",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "a/obstructed.txt",
		}
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}

		// A directory obstructing a file external returns typed
		// svn.ErrWCObstructedUpdate before SQLite commits (even with force=true),
		// preserving NODES, EXTERNALS, and leaving WORK_QUEUE empty.
		if err := db.RemoveExternal(ctx, ext, true); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(obstructed by non-empty dir, force=true) = %v, want ErrWCObstructedUpdate", err)
		}
		var queued int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after pre-commit failure = (%d, %v), want (0, nil)", queued, err)
		}
		if _, err := db.Info(ctx, targetPath); err != nil {
			t.Fatalf("Info(vendor/obstructed.txt) = %v, want NODES preserved", err)
		}
		if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 1 {
			t.Fatalf("EXTERNALS after directory obstruction = (%+v, %v), want retained", externals, extErr)
		}
	})

	t.Run("committed_workqueue_replay_removes_file_and_empty_parent", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		vendorDir := filepath.Join(db.RootPath(), "vendor")
		targetPath := filepath.Join(vendorDir, "ext.txt")
		if err := os.MkdirAll(vendorDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetPath, []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'vendor/ext.txt',0,'vendor',1,'a/ext.txt',1,'normal','file',1,4)`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		ext := External{
			LocalPath:           "vendor/ext.txt",
			ParentPath:          "vendor",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "a/ext.txt",
		}
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}

		workItems, err := db.buildFileExternalRemovalWork(ctx, ext)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.detachFileExternalMetadata(ctx, ext.LocalPath, workItems); err != nil {
			t.Fatal(err)
		}
		if err = db.RunWorkQueue(ctx); err != nil {
			t.Fatalf("RunWorkQueue = %v, want nil", err)
		}
		if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("vendor/ext.txt still exists after replay: %v", statErr)
		}
		if _, statErr := os.Stat(vendorDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("empty parent dir vendor still exists after replay: %v", statErr)
		}
		var queued int
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after replay = (%d, %v), want (0, nil)", queued, err)
		}
	})

	t.Run("remove_file_external_replays_only_its_own_work_items", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		vendorDir := filepath.Join(db.RootPath(), "vendor")
		targetPath := filepath.Join(vendorDir, "ext.txt")
		if err := os.MkdirAll(vendorDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetPath, []byte("ext\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		otherFile := filepath.Join(db.RootPath(), "other-subtree.txt")
		if err := os.WriteFile(otherFile, []byte("other\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'vendor/ext.txt',0,'vendor',1,'a/ext.txt',1,'normal','file',1,4)`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		// Seed a WORK_QUEUE item owned by another disjoint subtree lock.
		otherID, err := db.Enqueue(ctx, FileRemoveWork("other-subtree.txt"))
		if err != nil {
			t.Fatal(err)
		}
		ext := External{
			LocalPath:           "vendor/ext.txt",
			ParentPath:          "vendor",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "a/ext.txt",
		}
		if err = db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}

		// RemoveExternal must replay only its own work items and leave the
		// disjoint subtree's WORK_QUEUE item and file untouched.
		if err = db.RemoveExternal(ctx, ext, true); err != nil {
			t.Fatalf("RemoveExternal = %v, want nil", err)
		}
		if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("vendor/ext.txt still exists: %v", statErr)
		}
		if _, statErr := os.Stat(vendorDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("empty parent dir vendor still exists: %v", statErr)
		}
		if got := string(testutil.ReadFile(t, otherFile)); got != "other\n" {
			t.Fatalf("other-subtree.txt = %q, want preserved", got)
		}
		var remaining int
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE WHERE id = ?`, otherID).Scan(&remaining); err != nil || remaining != 1 {
			t.Fatalf("other WORK_QUEUE item count = (%d, %v), want (1, nil)", remaining, err)
		}
	})
}

func TestRemoveExternalUnderFileAncestorAndSymlinkGuard(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	replacement := filepath.Join(db.RootPath(), "replaced")
	if err := os.WriteFile(replacement, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'replaced',0,'',1,'replaced',1,'normal','file')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'replaced/fext',0,'replaced',1,'a/fext',1,'normal','file',1,3)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'replaced/vendor/fext',0,'replaced/vendor',1,'a/fext',1,'normal','file',1,3)`); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []External{
		{LocalPath: "replaced/dext", ParentPath: "replaced", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "replaced", DefinitionReposPath: "a"},
		{LocalPath: "replaced/fext", ParentPath: "replaced", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "replaced", DefinitionReposPath: "a/fext"},
		{LocalPath: "replaced/vendor/ext", ParentPath: "replaced/vendor", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "replaced", DefinitionReposPath: "a"},
		{LocalPath: "replaced/vendor/fext", ParentPath: "replaced/vendor", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "replaced", DefinitionReposPath: "a/fext"},
	} {
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err := db.RemoveExternal(ctx, ext, false); err != nil {
			t.Fatalf("RemoveExternal(%s) under file ancestor = %v, want nil", ext.LocalPath, err)
		}
	}
	if got := string(testutil.ReadFile(t, replacement)); got != "keep me\n" {
		t.Fatalf("replacement file contents = %q, want preserved", got)
	}
	if externals, err := db.Externals(ctx); err != nil || len(externals) != 0 {
		t.Fatalf("Externals() = (%+v, %v), want empty", externals, err)
	}
	// ExternalPath returns the validated full path when a regular file occupies
	// an ancestor so probing callers (copy, relocate, include-externals commit)
	// skip absent externals cleanly instead of aborting.
	wantFull := filepath.Join(db.RootPath(), "replaced", "vendor", "ext")
	if gotFull, err := db.ExternalPath("replaced/vendor/ext"); err != nil || gotFull != wantFull {
		t.Fatalf("ExternalPath(file ancestor) = (%q, %v), want (%q, nil)", gotFull, err, wantFull)
	}

	// Path-traversal and .svn components must be rejected even when an earlier
	// prefix is missing or a regular file, so .svn/tmp cannot be touched.
	svnTmp := filepath.Join(db.RootPath(), ".svn", "tmp")
	if err := os.MkdirAll(svnTmp, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"missing/../.svn/tmp/item", "replaced/../.svn/tmp/item", "missing/.svn/item"} {
		if _, err := db.ExternalPath(bad); !errors.Is(err, svn.ErrBadFilename) {
			t.Fatalf("ExternalPath(%q) = %v, want ErrBadFilename", bad, err)
		}
		badExt := External{LocalPath: bad, ParentPath: "missing", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "a"}
		if err := db.RemoveExternal(ctx, badExt, false); !errors.Is(err, svn.ErrBadFilename) {
			t.Fatalf("RemoveExternal(%q) = %v, want ErrBadFilename", bad, err)
		}
	}
	if _, err := os.Stat(svnTmp); err != nil {
		t.Fatalf(".svn/tmp was unexpectedly affected: %v", err)
	}

	// Symlink ancestors must still be rejected with ErrWCObstructedUpdate, and
	// directory externals must retire their EXTERNALS row without following the
	// symlink so --set-depth exclude does not leave a stale registration behind.
	linkTarget := t.TempDir()
	if err := os.Symlink(linkTarget, filepath.Join(db.RootPath(), "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := db.ExternalPath("link/ext"); !errors.Is(err, svn.ErrWCObstructedUpdate) {
		t.Fatalf("ExternalPath(symlink ancestor) = %v, want ErrWCObstructedUpdate", err)
	}
	symExt := External{LocalPath: "link/ext", ParentPath: "link", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "link", DefinitionReposPath: "a"}
	if err := db.RegisterExternal(ctx, symExt); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveExternal(ctx, symExt, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
		t.Fatalf("RemoveExternal(symlink ancestor) = %v, want ErrWCObstructedUpdate", err)
	}
	if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after dir symlink obstruction = (%+v, %v), want retired", externals, extErr)
	}
	if _, statErr := os.Stat(linkTarget); statErr != nil {
		t.Fatalf("symlink target unexpectedly affected: %v", statErr)
	}
}

func TestRemoveFileExternalNotPresentPreservesUnversionedReplacement(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	// Present unversioned file with a not-present non-external node: must NOT unlink it.
	unversioned := filepath.Join(db.RootPath(), "kept.txt")
	if err := os.WriteFile(unversioned, []byte("user replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'kept.txt',0,'',1,'kept.txt',1,'not-present','file')`); err != nil {
		t.Fatal(err)
	}
	keptExt := External{LocalPath: "kept.txt", ParentPath: "", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "", DefinitionReposPath: "a/kept.txt"}
	if err := db.RegisterExternal(ctx, keptExt); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveExternal(ctx, keptExt, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
		t.Fatalf("RemoveExternal(not-present + unversioned file) = %v, want ErrWCObstructedUpdate", err)
	}
	if got := string(testutil.ReadFile(t, unversioned)); got != "user replacement\n" {
		t.Fatalf("unversioned replacement file = %q, want preserved", got)
	}

	// Missing on disk with a not-present non-external node AND an unrelated
	// ACTUAL_NODE row (e.g. a tree conflict): clear the stale EXTERNALS row
	// while preserving ACTUAL_NODE intact.
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'absent.txt',0,'',1,'absent.txt',1,'not-present','file')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id,local_relpath,parent_relpath,changelist) VALUES (1,'absent.txt','','keep-conflict')`); err != nil {
		t.Fatal(err)
	}
	absentExt := External{LocalPath: "absent.txt", ParentPath: "", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "", DefinitionReposPath: "a/absent.txt"}
	if err := db.RegisterExternal(ctx, absentExt); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveExternal(ctx, absentExt, false); err != nil {
		t.Fatalf("RemoveExternal(not-present + missing) = %v, want nil", err)
	}
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range externals {
		if ext.LocalPath == "absent.txt" {
			t.Fatalf("stale absent.txt registration was not cleared: %+v", externals)
		}
	}
	var actualCount int
	if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM ACTUAL_NODE WHERE wc_id=1 AND local_relpath='absent.txt'`).Scan(&actualCount); err != nil || actualCount != 1 {
		t.Fatalf("ACTUAL_NODE count for non-external absent.txt = (%d, %v), want (1, nil)", actualCount, err)
	}
}

func TestRemoveExternalDoesNotPruneAboveDefiningDir(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	// Create empty unversioned parent "a", while defining dir "a/b" is missing.
	aboveDir := filepath.Join(db.RootPath(), "a")
	if err := os.MkdirAll(aboveDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ext := External{
		LocalPath:           "a/b/ext",
		ParentPath:          "a/b",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "a/b",
		DefinitionReposPath: "lib",
	}
	if err := db.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveExternal(ctx, ext, false); err != nil {
		t.Fatalf("RemoveExternal(a/b/ext) = %v, want nil", err)
	}
	if _, err := os.Stat(aboveDir); err != nil {
		t.Fatalf("ancestor directory above defining dir was pruned: %v", err)
	}
}

func TestRemoveExternalPreservesObstructedNormalVersionedFile(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	// Seed a normal versioned file "r" that is obstructed on disk by an empty
	// directory, plus a stale external registration "r/ext".
	obstructDir := filepath.Join(db.RootPath(), "r")
	if err := os.Mkdir(obstructDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'r',0,'',1,'r',1,'normal','file')`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	ext := External{
		LocalPath:           "r/ext",
		ParentPath:          "r",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "r",
		DefinitionReposPath: "lib",
	}
	if err := db.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveExternal(ctx, ext, false); err != nil {
		t.Fatalf("RemoveExternal(stale r/ext under obstructed normal file) = %v, want nil", err)
	}
	// The stale registration must be cleared while the obstructing directory
	// at normal versioned file "r" stays untouched (not turned into missing).
	if externals, err := db.Externals(ctx); err != nil || len(externals) != 0 {
		t.Fatalf("Externals() = (%+v, %v), want empty", externals, err)
	}
	stat, err := os.Lstat(obstructDir)
	if err != nil || !stat.IsDir() {
		t.Fatalf("obstructing dir at normal file r = (%v, %v), want preserved directory", stat, err)
	}
}

func TestRemoveEmptyParentsLocksEnclosingExternalWC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		registerEnclosing bool
		lockInner         bool
		forbidInnerTouch  bool
		wantExists        bool
	}{
		{"enclosing_wc_locked_skips_pruning", true, true, false, true},
		{"enclosing_wc_unlocked_prunes_deleted_dir", true, false, false, false},
		{"independent_replacement_wc_keep_local_deleted_dir_untouched", false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outer := createTestWorkingCopy(t)
			defer testutil.Close(t, outer)
			ctx := t.Context()

			if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
				t.Fatal(err)
			}
			innerRoot := filepath.Join(outer.RootPath(), "ext")
			inner, err := Create(ctx, innerRoot, CreateOptions{
				RepositoryRoot: outer.RepositoryRoot(),
				RepositoryUUID: "uuid-inner",
				RepositoryPath: "ext",
				Revision:       1,
				Depth:          svn.DepthInfinity,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'d',0,'',1,'ext/d',1,'normal','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'d',1,'','base-deleted','dir')`,
			} {
				if _, err = inner.sql.ExecContext(ctx, stmt); err != nil {
					_ = inner.Close()
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			if tc.lockInner {
				if _, err = inner.sql.ExecContext(ctx, `INSERT INTO WC_LOCK VALUES(1,'',-1)`); err != nil {
					_ = inner.Close()
					t.Fatal(err)
				}
			}
			if tc.forbidInnerTouch {
				if _, err = inner.sql.ExecContext(ctx, `CREATE TRIGGER forbid_lock BEFORE INSERT ON WC_LOCK BEGIN SELECT RAISE(ABORT, 'independent wc locked'); END`); err != nil {
					_ = inner.Close()
					t.Fatal(err)
				}
			}
			if err = inner.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.registerEnclosing {
				if err = outer.RegisterExternal(ctx, External{
					LocalPath:           "ext",
					ParentPath:          "",
					RepositoryID:        1,
					Presence:            PresenceNormal,
					Kind:                svn.NodeDir,
					DefinitionPath:      "",
					DefinitionReposPath: "ext",
				}); err != nil {
					t.Fatal(err)
				}
			}

			innerDeletedDir := filepath.Join(innerRoot, "d")
			if err = os.MkdirAll(innerDeletedDir, 0o750); err != nil {
				t.Fatal(err)
			}
			ext := External{
				LocalPath:           "ext/d/in",
				ParentPath:          "ext/d",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                svn.NodeDir,
				DefinitionPath:      "",
				DefinitionReposPath: "a",
			}
			if err = outer.RegisterExternal(ctx, ext); err != nil {
				t.Fatal(err)
			}
			if err = outer.RemoveExternal(ctx, ext, false); err != nil {
				t.Fatalf("RemoveExternal(ext/d/in) = %v, want nil", err)
			}
			_, statErr := os.Stat(innerDeletedDir)
			exists := statErr == nil
			if exists != tc.wantExists {
				t.Fatalf("inner dir ext/d exists = %t (err=%v), want %t", exists, statErr, tc.wantExists)
			}
		})
	}

	t.Run("higher_independent_wc_blocks_pruning_below_registered_enclosing", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		// Higher ancestor "a" is an independent replacement WC (unregistered),
		// while "a/enc" is still registered in outer's EXTERNALS and has a
		// --keep-local deleted directory "a/enc/d".
		higherRoot := filepath.Join(outer.RootPath(), "a")
		higher, err := Create(ctx, higherRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-higher",
			RepositoryPath: "a",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		testutil.Close(t, higher)

		encRoot := filepath.Join(higherRoot, "enc")
		enc, err := Create(ctx, encRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: "uuid-enc",
			RepositoryPath: "enc",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'d',0,'',1,'enc/d',1,'normal','dir')`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'d',1,'','base-deleted','dir')`,
			`CREATE TRIGGER forbid_lock BEFORE INSERT ON WC_LOCK BEGIN SELECT RAISE(ABORT, 'should not lock below higher independent wc'); END`,
		} {
			if _, err = enc.sql.ExecContext(ctx, stmt); err != nil {
				_ = enc.Close()
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		testutil.Close(t, enc)

		if err = outer.RegisterExternal(ctx, External{
			LocalPath:           "a/enc",
			ParentPath:          "a",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "enc",
		}); err != nil {
			t.Fatal(err)
		}
		deletedDir := filepath.Join(encRoot, "d")
		if err = os.MkdirAll(deletedDir, 0o750); err != nil {
			t.Fatal(err)
		}
		ext := External{
			LocalPath:           "a/enc/d/in",
			ParentPath:          "a/enc/d",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "lib",
		}
		if err = outer.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err = outer.RemoveExternal(ctx, ext, false); err != nil {
			t.Fatalf("RemoveExternal(a/enc/d/in) = %v, want nil", err)
		}
		if stat, statErr := os.Stat(deletedDir); statErr != nil || !stat.IsDir() {
			t.Fatalf("a/enc/d = (%v, %v), want preserved because higher ancestor a is independent WC", stat, statErr)
		}
	})
}

func TestRemoveEditedFileExternalDetachesAtomically(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	filePath := filepath.Join(db.RootPath(), "edited.txt")
	if err := os.WriteFile(filePath, []byte("locally edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'edited.txt',0,'',1,'a/edited.txt',1,'normal','file',1,5)`,
		`INSERT INTO ACTUAL_NODE (wc_id,local_relpath,parent_relpath,properties) VALUES (1,'edited.txt','','(k 1 v )')`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	ext := External{LocalPath: "edited.txt", ParentPath: "", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "", DefinitionReposPath: "a/edited.txt"}
	if err := db.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}

	if err := db.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCLeftLocalMod) {
		t.Fatalf("RemoveExternal(edited file) = %v, want ErrWCLeftLocalMod", err)
	}
	if got := string(testutil.ReadFile(t, filePath)); got != "locally edited\n" {
		t.Fatalf("edited file contents = %q, want preserved", got)
	}
	if _, err := db.Info(ctx, filePath); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("Info(edited.txt) = %v, want ErrWCPathNotFound", err)
	}
	if externals, err := db.Externals(ctx); err != nil || len(externals) != 0 {
		t.Fatalf("Externals() after edited file detach = (%+v, %v), want empty", externals, err)
	}
}

func TestRemoveFileExternalRejectsObstructingEmptyDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		scheduleDelete bool
	}{
		{"normal_file_external", false},
		{"scheduled_deleted_keep_local", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := createTestWorkingCopy(t)
			defer testutil.Close(t, db)
			ctx := t.Context()

			// Replace the tracked file external on disk with an empty directory.
			dirPath := filepath.Join(db.RootPath(), "obstruct.txt")
			if err := os.Mkdir(dirPath, 0o750); err != nil {
				t.Fatal(err)
			}
			stmts := []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'obstruct.txt',0,'',1,'a/obstruct.txt',1,'normal','file',1,5)`,
			}
			if tc.scheduleDelete {
				stmts = append(stmts, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'obstruct.txt',1,'','base-deleted','file')`)
			}
			for _, stmt := range stmts {
				if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			ext := External{
				LocalPath:           "obstruct.txt",
				ParentPath:          "",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                svn.NodeFile,
				DefinitionPath:      "",
				DefinitionReposPath: "a/obstruct.txt",
			}
			if err := db.RegisterExternal(ctx, ext); err != nil {
				t.Fatal(err)
			}

			if err := db.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
				t.Fatalf("RemoveExternal(obstructing empty dir) = %v, want ErrWCObstructedUpdate", err)
			}
			stat, err := os.Lstat(dirPath)
			if err != nil || !stat.IsDir() {
				t.Fatalf("obstructing empty dir = (%v, %v), want preserved directory", stat, err)
			}
			if _, err = db.Info(ctx, dirPath); err != nil {
				t.Fatalf("Info(obstruct.txt) = %v, want NODES metadata preserved", err)
			}
			if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 1 {
				t.Fatalf("Externals() = (%+v, %v), want registration preserved", externals, extErr)
			}
		})
	}
}

func TestRemoveExternalRejectsSymlinkedEnclosingAdminDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		symlinkDB bool
	}{
		{name: "symlinked_enclosing_admin_dir", symlinkDB: false},
		{name: "symlinked_enclosing_wc_db", symlinkDB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outer := createTestWorkingCopy(t)
			defer testutil.Close(t, outer)
			outside := createTestWorkingCopy(t)
			defer testutil.Close(t, outside)
			ctx := t.Context()

			if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
				t.Fatal(err)
			}
			if _, err := outside.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
				t.Fatal(err)
			}
			// Trigger on outside's WC_LOCK fails loudly if anything opens
			// outside's wc.db writable and tries to lock it via the symlink.
			if _, err := outside.sql.ExecContext(ctx, `CREATE TRIGGER forbid_lock BEFORE INSERT ON WC_LOCK BEGIN SELECT RAISE(ABORT, 'outside wc touched'); END`); err != nil {
				t.Fatal(err)
			}

			parentDir := filepath.Join(outer.RootPath(), "parent")
			subDir := filepath.Join(parentDir, "sub")
			if err := os.MkdirAll(subDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if tc.symlinkDB {
				parentAdmin := filepath.Join(parentDir, adminDirName)
				if err := os.MkdirAll(parentAdmin, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside.RootPath(), adminDirName, wcDBFileName), filepath.Join(parentAdmin, wcDBFileName)); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			} else if err := os.Symlink(filepath.Join(outside.RootPath(), adminDirName), filepath.Join(parentDir, adminDirName)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			if err := outer.RegisterExternal(ctx, External{
				LocalPath:           "parent",
				ParentPath:          "",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                svn.NodeDir,
				DefinitionPath:      "",
				DefinitionReposPath: "parent",
			}); err != nil {
				t.Fatal(err)
			}
			ext := External{
				LocalPath:           "parent/sub/ext",
				ParentPath:          "parent/sub",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                svn.NodeDir,
				DefinitionPath:      "",
				DefinitionReposPath: "a",
			}
			if err := outer.RegisterExternal(ctx, ext); err != nil {
				t.Fatal(err)
			}

			err := outer.RemoveExternal(ctx, ext, false)
			if !errors.Is(err, ErrExternalParentCleanup) || !errors.Is(err, svn.ErrWCObstructedUpdate) {
				t.Fatalf("RemoveExternal(%s) = %v, want ErrExternalParentCleanup + ErrWCObstructedUpdate", tc.name, err)
			}
			if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 1 || externals[0].LocalPath != "parent" {
				t.Fatalf("EXTERNALS after %s = (%+v, %v), want only parent kept", tc.name, externals, extErr)
			}
			if _, statErr := os.Stat(subDir); statErr != nil {
				t.Fatalf("parent/sub unexpectedly removed across symlinked boundary: %v", statErr)
			}
		})
	}

	t.Run("symlinked_dir_external_wc_db", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		outside := createTestWorkingCopy(t)
		defer testutil.Close(t, outside)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		if _, err := outside.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		if _, err := outside.sql.ExecContext(ctx, `CREATE TRIGGER forbid_lock BEFORE INSERT ON WC_LOCK BEGIN SELECT RAISE(ABORT, 'outside wc touched'); END`); err != nil {
			t.Fatal(err)
		}
		extAdmin := filepath.Join(outer.RootPath(), "ext", adminDirName)
		if err := os.MkdirAll(extAdmin, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside.RootPath(), adminDirName, wcDBFileName), filepath.Join(extAdmin, wcDBFileName)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		ext := External{
			LocalPath:           "ext",
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "a",
		}
		if err := outer.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err := outer.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(dir external with symlinked wc.db) = %v, want ErrWCObstructedUpdate", err)
		}
	})
}

func TestRemoveExternalRestoresTrackedFileExternalOnSymlinkObstruction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		localPath   string
		parentPath  string
		symlinkRel  string
		seedNode    bool
		wantRestore bool
	}{
		{
			name:        "tracked_file_replaced_by_symlink",
			localPath:   "fext.txt",
			parentPath:  "",
			symlinkRel:  "fext.txt",
			seedNode:    true,
			wantRestore: true,
		},
		{
			name:        "tracked_file_ancestor_replaced_by_symlink",
			localPath:   "sub/fext.txt",
			parentPath:  "sub",
			symlinkRel:  "sub",
			seedNode:    true,
			wantRestore: true,
		},
		{
			name:        "retired_untracked_file_external_not_resurrected",
			localPath:   "retired.txt",
			parentPath:  "",
			symlinkRel:  "retired.txt",
			seedNode:    false,
			wantRestore: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := createTestWorkingCopy(t)
			defer testutil.Close(t, db)
			ctx := t.Context()

			if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
				t.Fatal(err)
			}
			if tc.seedNode {
				if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,?,0,?,1,'a/fext.txt',1,'normal','file',1,5)`, tc.localPath, tc.parentPath); err != nil {
					t.Fatal(err)
				}
			}
			linkPath := filepath.Join(db.RootPath(), filepath.FromSlash(tc.symlinkRel))
			if err := os.Symlink(t.TempDir(), linkPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			// Do NOT pre-register in EXTERNALS to simulate collectExternals
			// having already cleared the dropped registration before RemoveExternal.
			ext := External{
				LocalPath:           tc.localPath,
				ParentPath:          tc.parentPath,
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                svn.NodeFile,
				DefinitionPath:      "",
				DefinitionReposPath: "a/fext.txt",
			}

			if err := db.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
				t.Fatalf("RemoveExternal(symlink obstruction) = %v, want ErrWCObstructedUpdate", err)
			}
			externals, err := db.Externals(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if wantLen := map[bool]int{true: 1, false: 0}[tc.wantRestore]; len(externals) != wantLen {
				t.Fatalf("Externals() = %+v, want len %d", externals, wantLen)
			}
			if !tc.seedNode {
				return
			}
			// Once the symlink obstruction is removed, a retry must detach both
			// NODES and EXTERNALS cleanly.
			if err = os.Remove(linkPath); err != nil {
				t.Fatal(err)
			}
			if err = db.RemoveExternal(ctx, ext, false); err != nil {
				t.Fatalf("retry RemoveExternal after symlink removal = %v, want nil", err)
			}
			if externals, err = db.Externals(ctx); err != nil || len(externals) != 0 {
				t.Fatalf("Externals() after retry = (%+v, %v), want empty", externals, err)
			}
			if _, infoErr := db.Info(ctx, filepath.Join(db.RootPath(), filepath.FromSlash(tc.localPath))); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
				t.Fatalf("Info(%s) after retry = %v, want ErrWCPathNotFound", tc.localPath, infoErr)
			}
		})
	}
}

func TestRemoveDirectoryExternalDetachedPermissionErrorUnregisters(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory permission enforcement required")
	}
	outer := createTestWorkingCopy(t)
	defer testutil.Close(t, outer)
	ctx := t.Context()

	if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	parentDir := filepath.Join(outer.RootPath(), "parent")
	extRoot := filepath.Join(parentDir, "ext")
	inner, err := Create(ctx, extRoot, CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-inner",
		RepositoryPath: "lib",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		_ = inner.Close()
		t.Fatal(err)
	}
	if err = inner.Close(); err != nil {
		t.Fatal(err)
	}

	ext := External{
		LocalPath:           "parent/ext",
		ParentPath:          "parent",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "",
		DefinitionReposPath: "lib",
	}
	if err = outer.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}

	// Make parent read-only so RemoveDirectoryExternal deletes parent/ext/.svn
	// (detaching the external) and then fails to remove parent/ext itself.
	if err = os.Chmod(parentDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o750) })

	err = outer.RemoveExternal(ctx, ext, false)
	if !errors.Is(err, ErrExternalDetached) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RemoveExternal(read-only parent) = %v, want ErrExternalDetached + ErrPermission", err)
	}
	if _, statErr := os.Stat(filepath.Join(extRoot, adminDirName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("parent/ext/.svn still exists: %v", statErr)
	}
	if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after detached permission error = (%+v, %v), want empty", externals, extErr)
	}
}

func TestRemoveExternalDeleteFailurePreventsDetachment(t *testing.T) {
	t.Parallel()
	outer := createTestWorkingCopy(t)
	defer testutil.Close(t, outer)
	ctx := t.Context()

	if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	extRoot := filepath.Join(outer.RootPath(), "ext")
	inner, err := Create(ctx, extRoot, CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-inner",
		RepositoryPath: "lib",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		_ = inner.Close()
		t.Fatal(err)
	}
	if err = inner.Close(); err != nil {
		t.Fatal(err)
	}

	ext := External{
		LocalPath:           "ext",
		ParentPath:          "",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "",
		DefinitionReposPath: "lib",
	}
	if err = outer.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if _, err = outer.sql.ExecContext(ctx, `CREATE TRIGGER reject_ext_delete BEFORE DELETE ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'delete blocked'); END`); err != nil {
		t.Fatal(err)
	}

	// Because EXTERNALS is retired BEFORE destructive detachment, a DELETE
	// failure leaves nested .svn and EXTERNALS intact rather than detaching
	// the working copy while keeping a stale EXTERNALS row behind.
	err = outer.RemoveExternal(ctx, ext, false)
	if err == nil || !strings.Contains(err.Error(), "delete blocked") || errors.Is(err, ErrExternalDetached) {
		t.Fatalf("RemoveExternal(delete SQL failure) = %v, want non-detached delete blocked error", err)
	}
	if _, statErr := os.Stat(filepath.Join(extRoot, adminDirName, wcDBFileName)); statErr != nil {
		t.Fatalf("ext/.svn/wc.db was detached despite DELETE failure: %v", statErr)
	}
	if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 1 {
		t.Fatalf("EXTERNALS after DELETE failure = (%+v, %v), want preserved", externals, extErr)
	}
}

func TestRestoreExternalProtectsIncompleteNodes(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'incdir',0,'',1,'incdir',1,'incomplete','dir')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'absentdir',0,'',1,'absentdir',1,'not-present','dir')`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, path := range []string{"incdir", "absentdir"} {
		ext := External{
			LocalPath:           path,
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "lib",
		}
		if err := db.RestoreExternal(ctx, ext); err != nil {
			t.Fatalf("RestoreExternal(%s): %v", path, err)
		}
	}
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "absentdir" {
		t.Fatalf("Externals() = %+v, want only absentdir (incomplete node incdir must be protected)", externals)
	}
}

func TestRemoveExternalStopsPruningAtReplacementWCOnDefinitionPath(t *testing.T) {
	t.Parallel()
	for _, kind := range []svn.NodeKind{svn.NodeDir, svn.NodeFile} {
		t.Run(kind.String(), func(t *testing.T) {
			t.Parallel()
			outer := createTestWorkingCopy(t)
			defer testutil.Close(t, outer)
			ctx := t.Context()

			// Outer WC has deleted defining directory "def".
			for _, stmt := range []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'def',0,'',1,'def',1,'normal','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'def',1,'','base-deleted','dir')`,
			} {
				if _, err := outer.sql.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			// Replace "def" on disk with an independent WC owning a normal empty
			// directory "def/sub".
			defRoot := filepath.Join(outer.RootPath(), "def")
			repl, err := Create(ctx, defRoot, CreateOptions{
				RepositoryRoot: "file:///other-repo",
				RepositoryUUID: "uuid-replacement",
				RepositoryPath: "def",
				Revision:       1,
				Depth:          svn.DepthInfinity,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'sub',0,'',1,'def/sub',1,'normal','dir')`,
			} {
				if _, err = repl.sql.ExecContext(ctx, stmt); err != nil {
					_ = repl.Close()
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			if err = repl.Close(); err != nil {
				t.Fatal(err)
			}
			subDir := filepath.Join(defRoot, "sub")
			if err = os.MkdirAll(subDir, 0o750); err != nil {
				t.Fatal(err)
			}

			ext := External{
				LocalPath:           "def/sub/ext",
				ParentPath:          "def/sub",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                kind,
				DefinitionPath:      "def",
				DefinitionReposPath: "lib/ext",
			}
			if kind == svn.NodeFile {
				if err = os.WriteFile(filepath.Join(subDir, "ext"), []byte("old\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err = outer.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'def/sub/ext',0,'def/sub',1,'lib/ext',1,'normal','file',1,4)`); err != nil {
					t.Fatal(err)
				}
			}
			if err = outer.RegisterExternal(ctx, ext); err != nil {
				t.Fatal(err)
			}
			if err = outer.RemoveExternal(ctx, ext, true); err != nil {
				t.Fatalf("RemoveExternal(%s) = %v, want nil", kind, err)
			}
			// Both def/sub and def belong to the replacement WC and must survive.
			if stat, statErr := os.Stat(subDir); statErr != nil || !stat.IsDir() {
				t.Fatalf("replacement WC dir def/sub = (%v, %v), want preserved", stat, statErr)
			}
			if stat, statErr := os.Stat(filepath.Join(defRoot, adminDirName, wcDBFileName)); statErr != nil || !stat.Mode().IsRegular() {
				t.Fatalf("replacement WC def/.svn/wc.db = (%v, %v), want preserved", stat, statErr)
			}
		})
	}

	// Also verify a replacement WC rooted ABOVE DefinitionPath (at "a", while
	// the old external was defined on deleted "a/b") is found, locked, and
	// prevents pruning normal directories "a/b/sub" and "a/b" inside "a".
	for _, kind := range []svn.NodeKind{svn.NodeDir, svn.NodeFile} {
		t.Run("above_def_"+kind.String(), func(t *testing.T) {
			t.Parallel()
			outer := createTestWorkingCopy(t)
			defer testutil.Close(t, outer)
			ctx := t.Context()

			for _, stmt := range []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'a',0,'',1,'a',1,'normal','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'a',1,'','base-deleted','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'a/b',0,'a',1,'a/b',1,'normal','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'a/b',1,'a','base-deleted','dir')`,
			} {
				if _, err := outer.sql.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			replRoot := filepath.Join(outer.RootPath(), "a")
			repl, err := Create(ctx, replRoot, CreateOptions{
				RepositoryRoot: "file:///other-repo",
				RepositoryUUID: "uuid-replacement-above",
				RepositoryPath: "a",
				Revision:       1,
				Depth:          svn.DepthInfinity,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, stmt := range []string{
				`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'b',0,'',1,'a/b',1,'normal','dir')`,
				`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'b/sub',0,'b',1,'a/b/sub',1,'normal','dir')`,
			} {
				if _, err = repl.sql.ExecContext(ctx, stmt); err != nil {
					_ = repl.Close()
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			if err = repl.Close(); err != nil {
				t.Fatal(err)
			}
			subDir := filepath.Join(replRoot, "b", "sub")
			if err = os.MkdirAll(subDir, 0o750); err != nil {
				t.Fatal(err)
			}

			ext := External{
				LocalPath:           "a/b/sub/ext",
				ParentPath:          "a/b/sub",
				RepositoryID:        1,
				Presence:            PresenceNormal,
				Kind:                kind,
				DefinitionPath:      "a/b",
				DefinitionReposPath: "lib/ext",
			}
			if kind == svn.NodeFile {
				if err = os.WriteFile(filepath.Join(subDir, "ext"), []byte("old\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err = outer.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'a/b/sub/ext',0,'a/b/sub',1,'lib/ext',1,'normal','file',1,4)`); err != nil {
					t.Fatal(err)
				}
			}
			if err = outer.RegisterExternal(ctx, ext); err != nil {
				t.Fatal(err)
			}
			if err = outer.RemoveExternal(ctx, ext, true); err != nil {
				t.Fatalf("RemoveExternal(above_def %s) = %v, want nil", kind, err)
			}
			if stat, statErr := os.Stat(subDir); statErr != nil || !stat.IsDir() {
				t.Fatalf("replacement WC dir a/b/sub = (%v, %v), want preserved", stat, statErr)
			}
			if stat, statErr := os.Stat(filepath.Join(replRoot, "b")); statErr != nil || !stat.IsDir() {
				t.Fatalf("replacement WC dir a/b = (%v, %v), want preserved", stat, statErr)
			}
		})
	}
}

func TestRemoveDirectoryExternalProtectsIndependentReplacementWC(t *testing.T) {
	t.Parallel()
	t.Run("independent_replacement_wc_preserved", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		// Replace deleted "def" with an independent WC (NOT registered in
		// outer's EXTERNALS) containing a clean nested WC at "def/nested".
		defRoot := filepath.Join(outer.RootPath(), "def")
		repl, err := Create(ctx, defRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-repl",
			RepositoryPath: "def",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		testutil.Close(t, repl)

		nestedRoot := filepath.Join(defRoot, "nested")
		nested, err := Create(ctx, nestedRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-nested",
			RepositoryPath: "lib",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = nested.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = nested.Close()
			t.Fatal(err)
		}
		testutil.Close(t, nested)

		ext := External{
			LocalPath:           "def/nested",
			ParentPath:          "def",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "def",
			DefinitionReposPath: "lib",
		}
		if err = outer.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}

		if err = outer.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(nested inside independent replacement WC) = %v, want ErrWCObstructedUpdate", err)
		}
		if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 0 {
			t.Fatalf("EXTERNALS = (%+v, %v), want retired", externals, extErr)
		}
		if _, statErr := os.Stat(filepath.Join(nestedRoot, adminDirName, wcDBFileName)); statErr != nil {
			t.Fatalf("independent nested WC .svn/wc.db was detached: %v", statErr)
		}
	})

	t.Run("registered_enclosing_dir_external_still_detaches", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		enclosingRoot := filepath.Join(outer.RootPath(), "enc")
		enc, err := Create(ctx, enclosingRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: "uuid-enc",
			RepositoryPath: "enc",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = enc.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = enc.Close()
			t.Fatal(err)
		}
		testutil.Close(t, enc)

		innerRoot := filepath.Join(enclosingRoot, "inner")
		inner, err := Create(ctx, innerRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: "uuid-inner",
			RepositoryPath: "inner",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = inner.Close()
			t.Fatal(err)
		}
		testutil.Close(t, inner)

		encExt := External{LocalPath: "enc", ParentPath: "", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "enc"}
		innerExt := External{LocalPath: "enc/inner", ParentPath: "enc", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "inner"}
		if err = outer.RegisterExternal(ctx, encExt); err != nil {
			t.Fatal(err)
		}
		if err = outer.RegisterExternal(ctx, innerExt); err != nil {
			t.Fatal(err)
		}
		if err = outer.RemoveExternal(ctx, innerExt, false); err != nil {
			t.Fatalf("RemoveExternal(legitimate nested external inside registered dir external) = %v, want nil", err)
		}
		if _, statErr := os.Stat(innerRoot); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("enc/inner still exists after legitimate removal: %v", statErr)
		}
	})

	t.Run("registered_enclosing_replaced_by_different_repo_wc_preserved", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		// enc is registered in outer's EXTERNALS pointing to ^/enc, but on disk
		// it was replaced by an independent WC from file:///other-repo containing
		// an unrelated nested WC at enc/inner.
		enclosingRoot := filepath.Join(outer.RootPath(), "enc")
		enc, err := Create(ctx, enclosingRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-other",
			RepositoryPath: "unrelated-enc",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		testutil.Close(t, enc)

		innerRoot := filepath.Join(enclosingRoot, "inner")
		inner, err := Create(ctx, innerRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-other-inner",
			RepositoryPath: "unrelated-inner",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = inner.Close()
			t.Fatal(err)
		}
		testutil.Close(t, inner)

		encExt := External{LocalPath: "enc", ParentPath: "", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "enc"}
		innerExt := External{LocalPath: "enc/inner", ParentPath: "enc", RepositoryID: 1, Presence: PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "inner"}
		if err = outer.RegisterExternal(ctx, encExt); err != nil {
			t.Fatal(err)
		}
		if err = outer.RegisterExternal(ctx, innerExt); err != nil {
			t.Fatal(err)
		}
		if err = outer.RemoveExternal(ctx, innerExt, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(inside URL-mismatched enclosing WC) = %v, want ErrWCObstructedUpdate", err)
		}
		if _, statErr := os.Stat(filepath.Join(innerRoot, adminDirName, wcDBFileName)); statErr != nil {
			t.Fatalf("unrelated nested WC inside replacement enclosing WC was detached: %v", statErr)
		}
	})

	t.Run("detached_child_retry_respects_ancestor_externals_ownership", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		// Unregistered replacement WC at "enc" owns "inner" in its OWN
		// EXTERNALS table pointing to the same URL as outer's stale "enc/inner".
		encRoot := filepath.Join(outer.RootPath(), "enc")
		enc, err := Create(ctx, encRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: outer.RepositoryUUID(),
			RepositoryPath: "other-enc",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = enc.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = enc.Close()
			t.Fatal(err)
		}
		if err = enc.RegisterExternal(ctx, External{
			LocalPath:           "inner",
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "inner",
		}); err != nil {
			_ = enc.Close()
			t.Fatal(err)
		}
		testutil.Close(t, enc)

		innerRoot := filepath.Join(encRoot, "inner")
		inner, err := Create(ctx, innerRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: outer.RepositoryUUID(),
			RepositoryPath: "inner",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = inner.Close()
			t.Fatal(err)
		}
		testutil.Close(t, inner)

		ext := External{
			LocalPath:           "enc/inner",
			ParentPath:          "enc",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "inner",
		}
		if err = outer.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err = outer.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(child owned by ancestor EXTERNALS) = %v, want ErrWCObstructedUpdate", err)
		}
		if _, statErr := os.Stat(filepath.Join(innerRoot, adminDirName, wcDBFileName)); statErr != nil {
			t.Fatalf("child external owned by ancestor WC was detached: %v", statErr)
		}
	})

	t.Run("child_under_ancestor_registered_dir_external", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		encRoot := filepath.Join(outer.RootPath(), "enc")
		enc, err := Create(ctx, encRoot, CreateOptions{
			RepositoryRoot: "file:///other-repo",
			RepositoryUUID: "uuid-other",
			RepositoryPath: "trunk",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = enc.RegisterExternal(ctx, External{
			LocalPath:           "sub",
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "sub",
		}); err != nil {
			_ = enc.Close()
			t.Fatal(err)
		}
		testutil.Close(t, enc)

		childRoot := filepath.Join(encRoot, "sub", "child")
		child, err := Create(ctx, childRoot, CreateOptions{
			RepositoryRoot: outer.RepositoryRoot(),
			RepositoryUUID: outer.RepositoryUUID(),
			RepositoryPath: "child",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = child.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			_ = child.Close()
			t.Fatal(err)
		}
		testutil.Close(t, child)

		ext := External{
			LocalPath:           "enc/sub/child",
			ParentPath:          "enc/sub",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "child",
		}
		if err = outer.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		if err = outer.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrWCObstructedUpdate) {
			t.Fatalf("RemoveExternal(child under ancestor EXTERNALS dir) = %v, want ErrWCObstructedUpdate", err)
		}
		if _, statErr := os.Stat(filepath.Join(childRoot, adminDirName, wcDBFileName)); statErr != nil {
			t.Fatalf("child under ancestor registered dir external was detached: %v", statErr)
		}
	})
}

func TestRemoveExcludedExternalsRetriesFailedRestore(t *testing.T) {
	t.Parallel()
	outer := createTestWorkingCopy(t)
	defer testutil.Close(t, outer)
	ctx := t.Context()

	if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	// Seed an earlier clean external "e/a_clean" and a locked external "e/b_locked".
	cleanRoot := filepath.Join(outer.RootPath(), "e", "a_clean")
	clean, err := Create(ctx, cleanRoot, CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-clean",
		RepositoryPath: "lib",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = clean.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		_ = clean.Close()
		t.Fatal(err)
	}
	testutil.Close(t, clean)

	lockedRoot := filepath.Join(outer.RootPath(), "e", "b_locked")
	locked, err := Create(ctx, lockedRoot, CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-locked",
		RepositoryPath: "lib",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO WC_LOCK VALUES(1,'',-1)`,
	} {
		if _, err = locked.sql.ExecContext(ctx, stmt); err != nil {
			_ = locked.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	testutil.Close(t, locked)

	for _, name := range []string{"e/a_clean", "e/b_locked"} {
		if err = outer.RegisterExternal(ctx, External{
			LocalPath:           name,
			ParentPath:          "e",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "e",
			DefinitionReposPath: "lib",
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Block INSERT on EXTERNALS so RemoveExternal's RestoreExternal fails with
	// ErrExternalRestore, and removeExcludedExternals retries RestoreExternal
	// (joining the retry failure) without re-registering e/a_clean.
	if _, err = outer.sql.ExecContext(ctx, `CREATE TRIGGER reject_restore BEFORE INSERT ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'restore blocked'); END`); err != nil {
		t.Fatal(err)
	}

	_, err = outer.removeExcludedExternals(ctx, nil, "e", nil)
	if !errors.Is(err, ErrExternalRestore) || !errors.Is(err, svn.ErrWCLocked) {
		t.Fatalf("removeExcludedExternals = %v, want ErrExternalRestore + ErrWCLocked", err)
	}
	if strings.Count(err.Error(), "restore blocked") < 2 {
		t.Fatalf("expected removeExcludedExternals to retry RestoreExternal before returning, got: %v", err)
	}
	if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS = (%+v, %v), want e/a_clean not re-registered", externals, extErr)
	}
}

func TestBuildFileExternalRemovalWorkPropagatesBoundaryError(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory permission enforcement required")
	}
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	blockedDir := filepath.Join(db.RootPath(), "blocked")
	if err := os.Mkdir(blockedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o750) })

	ext := External{
		LocalPath:           "blocked/fext.txt",
		ParentPath:          "blocked",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeFile,
		DefinitionPath:      "",
		DefinitionReposPath: "a/fext.txt",
	}
	if _, err := db.buildFileExternalRemovalWork(ctx, ext); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("buildFileExternalRemovalWork(unsearchable dir) = %v, want ErrPermission", err)
	}
}

func TestConcurrentFileExternalRemovalsAcrossHandlesDoNotSQLiteBusy(t *testing.T) {
	t.Parallel()
	db1 := createTestWorkingCopy(t)
	defer testutil.Close(t, db1)
	ctx := t.Context()

	if _, err := db1.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(ctx, db1.RootPath(), Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db2)
	db3, err := Open(ctx, db1.RootPath(), Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db3)

	const count = 8
	exts := make([]External, 0, count)
	for i := range count {
		dir := string(rune('a' + i))
		rel := dir + "/fext.txt"
		full := filepath.Join(db1.RootPath(), dir, "fext.txt")
		if err = os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(full, []byte("orig\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err = db1.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,?,0,?,1,?,1,'normal','file',1,5)`, rel, dir, "lib/"+rel); err != nil {
			t.Fatal(err)
		}
		ext := External{
			LocalPath:           rel,
			ParentPath:          dir,
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "lib/" + rel,
		}
		if err = db1.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		exts = append(exts, ext)
	}

	// Race two disjoint handles removing half of the file externals each while
	// a third handle concurrently runs RunWorkQueue: write-locked savepoints
	// must avoid SQLITE_BUSY upgrades and keep in-flight work items isolated.
	start := make(chan struct{})
	errs := make(chan error, 3)
	go func() {
		<-start
		for _, ext := range exts[:count/2] {
			if rmErr := db1.RemoveExternal(ctx, ext, true); rmErr != nil {
				errs <- rmErr
				return
			}
		}
		errs <- nil
	}()
	go func() {
		<-start
		for _, ext := range exts[count/2:] {
			if rmErr := db2.RemoveExternal(ctx, ext, true); rmErr != nil {
				errs <- rmErr
				return
			}
		}
		errs <- nil
	}()
	go func() {
		<-start
		for range count {
			if wqErr := db3.RunWorkQueue(ctx); wqErr != nil {
				errs <- wqErr
				return
			}
		}
		errs <- nil
	}()
	close(start)
	for range 3 {
		if runErr := <-errs; runErr != nil {
			t.Fatalf("concurrent file-external removal error = %v, want nil", runErr)
		}
	}
	if remaining, extErr := db1.Externals(ctx); extErr != nil || len(remaining) != 0 {
		t.Fatalf("remaining EXTERNALS = (%+v, %v), want empty", remaining, extErr)
	}
	for i := range count {
		dir := filepath.Join(db1.RootPath(), string(rune('a'+i)))
		if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("empty parent dir %s still exists: %v", dir, statErr)
		}
	}
}

func TestRemoveFileExternalDeleteQueueFailureSelfHealsOnRetry(t *testing.T) {
	t.Parallel()

	t.Run("completed_zero_after_unlink_rolls_back_and_self_heals", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		vendorDir := filepath.Join(db.RootPath(), "vendor")
		targetPath := filepath.Join(vendorDir, "ext.txt")
		if err := os.MkdirAll(vendorDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetPath, []byte("orig\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'vendor/ext.txt',0,'vendor',1,'lib/ext.txt',1,'normal','file',1,5)`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		ext := External{
			LocalPath:           "vendor/ext.txt",
			ParentPath:          "vendor",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "lib/ext.txt",
		}
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		// Delete EXTERNALS right before RemoveExternal (simulating
		// collectExternals having already cleared the dropped row):
		// detachAndReplayFileExternal must durably persist EXTERNALS via
		// RestoreExternal BEFORE beginImmediate so rollback leaves BOTH
		// NODES (file_external=1) and EXTERNALS intact for crash recovery.
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=1 AND local_relpath='vendor/ext.txt'`); err != nil {
			t.Fatal(err)
		}
		// Fail DELETE FROM WORK_QUEUE right after file-remove unlinks ext.txt
		// (completed == 0): rollback leaves NODES and EXTERNALS intact with an
		// empty WORK_QUEUE and ErrExternalDetached unset.
		if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER fail_wq_delete BEFORE DELETE ON WORK_QUEUE BEGIN SELECT RAISE(ABORT, 'wq delete blocked'); END`); err != nil {
			t.Fatal(err)
		}

		err := db.RemoveExternal(ctx, ext, true)
		if err == nil || !strings.Contains(err.Error(), "wq delete blocked") || errors.Is(err, ErrExternalDetached) {
			t.Fatalf("RemoveExternal(WORK_QUEUE delete failure) = %v, want non-detached wq delete blocked", err)
		}
		if _, statErr := os.Stat(targetPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected vendor/ext.txt already unlinked before queue delete failed: %v", statErr)
		}
		if info, infoErr := db.Info(ctx, targetPath); infoErr != nil || !info.FileExternal {
			t.Fatalf("Info(vendor/ext.txt) after rollback = (%+v, %v), want file_external=1 preserved for retry", info, infoErr)
		}
		if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 1 {
			t.Fatalf("EXTERNALS after rollback = (%+v, %v), want preserved for retry", externals, extErr)
		}
		var queued int
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after rollback = (%d, %v), want (0, nil)", queued, err)
		}

		// Drop the trigger and retry: RemoveExternal sees missing == true,
		// cleanly detaches NODES + EXTERNALS, and prunes empty parent vendor/.
		if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER fail_wq_delete`); err != nil {
			t.Fatal(err)
		}
		if err = db.RemoveExternal(ctx, ext, true); err != nil {
			t.Fatalf("retry RemoveExternal = %v, want nil", err)
		}
		if _, infoErr := db.Info(ctx, targetPath); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
			t.Fatalf("Info(vendor/ext.txt) after retry = %v, want ErrWCPathNotFound", infoErr)
		}
		if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 0 {
			t.Fatalf("EXTERNALS after retry = (%+v, %v), want empty", externals, extErr)
		}
		if _, statErr := os.Stat(vendorDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("empty parent vendor still exists after retry: %v", statErr)
		}
	})

	t.Run("completed_gt_zero_commits_partial_detachment_and_retains_remaining_work", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		vendorDir := filepath.Join(db.RootPath(), "vendor")
		targetPath := filepath.Join(vendorDir, "ext.txt")
		if err := os.MkdirAll(vendorDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetPath, []byte("orig\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'vendor/ext.txt',0,'vendor',1,'lib/ext.txt',1,'normal','file',1,5)`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		ext := External{
			LocalPath:           "vendor/ext.txt",
			ParentPath:          "vendor",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "lib/ext.txt",
		}
		if err := db.RegisterExternal(ctx, ext); err != nil {
			t.Fatal(err)
		}
		// Allow item 0 (file-remove, completed == 1) to delete its queue row
		// and fail only on item 1 (dir-remove): detachment commits with the
		// remaining dir-remove work item retained and ErrExternalDetached set.
		if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER fail_dir_wq_delete BEFORE DELETE ON WORK_QUEUE WHEN instr(CAST(OLD.work AS TEXT), 'dir-remove') > 0 BEGIN SELECT RAISE(ABORT, 'dir-remove wq delete blocked'); END`); err != nil {
			t.Fatal(err)
		}

		err := db.RemoveExternal(ctx, ext, true)
		if !errors.Is(err, ErrExternalDetached) || !strings.Contains(err.Error(), "dir-remove wq delete blocked") {
			t.Fatalf("RemoveExternal(second-item queue delete failure) = %v, want ErrExternalDetached + dir-remove wq delete blocked", err)
		}
		if _, infoErr := db.Info(ctx, targetPath); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
			t.Fatalf("Info(vendor/ext.txt) after partial commit = %v, want ErrWCPathNotFound", infoErr)
		}
		if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 0 {
			t.Fatalf("EXTERNALS after partial commit = (%+v, %v), want empty", externals, extErr)
		}
		var queued int
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 1 {
			t.Fatalf("WORK_QUEUE count after partial commit = (%d, %v), want (1, nil)", queued, err)
		}

		// Dropping the trigger and draining WORK_QUEUE finishes cleanup cleanly.
		if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER fail_dir_wq_delete`); err != nil {
			t.Fatal(err)
		}
		if err = db.RunWorkQueue(ctx); err != nil {
			t.Fatalf("RunWorkQueue after partial commit = %v, want nil", err)
		}
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after drain = (%d, %v), want (0, nil)", queued, err)
		}
	})
}

func TestExternalMethodsRejectNilOrZeroDatabase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ext := External{LocalPath: "ext", Kind: svn.NodeDir}
	for _, tc := range []struct {
		name string
		db   *Database
	}{
		{"nil", nil},
		{"zero", &Database{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.db.RegisterExternal(ctx, ext); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("RegisterExternal = %v, want ErrIncorrectParams", err)
			}
			if err := tc.db.RestoreExternal(ctx, ext); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("RestoreExternal = %v, want ErrIncorrectParams", err)
			}
			if err := tc.db.RemoveExternal(ctx, ext, false); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("RemoveExternal = %v, want ErrIncorrectParams", err)
			}
			if err := tc.db.RemoveExternalWithEnclosing(ctx, ext, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
				t.Fatalf("RemoveExternalWithEnclosing = %v, want ErrIncorrectParams", err)
			}
		})
	}
	var nilDB *Database
	if _, err := nilDB.ExternalPath("ext"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("(*Database)(nil).ExternalPath = %v, want ErrIncorrectParams", err)
	}
}

func TestRemoveDirectoryExternalWaitsForBeginImmediateRollback(t *testing.T) {
	t.Parallel()
	outer := createTestWorkingCopy(t)
	defer testutil.Close(t, outer)
	ctx := t.Context()

	if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	extRoot := filepath.Join(outer.RootPath(), "ext")
	inner, err := Create(ctx, extRoot, CreateOptions{
		RepositoryRoot: outer.RepositoryRoot(),
		RepositoryUUID: "uuid-ext",
		RepositoryPath: "ext",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = inner.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		_ = inner.Close()
		t.Fatal(err)
	}
	testutil.Close(t, inner)

	ext := External{
		LocalPath:           "ext",
		ParentPath:          "",
		RepositoryID:        1,
		Presence:            PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "",
		DefinitionReposPath: "ext",
	}
	if err = outer.RegisterExternal(ctx, ext); err != nil {
		t.Fatal(err)
	}

	// Hold BEGIN IMMEDIATE on outer: RemoveExternal must block on txGate so its
	// EXTERNALS deletion cannot join the transaction and get rolled back after
	// ext/.svn is deleted.
	if err = outer.beginImmediate(ctx); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- outer.RemoveExternal(ctx, ext, false)
	}()
	<-started
	time.Sleep(25 * time.Millisecond)
	select {
	case rmErr := <-done:
		outer.rollbackImmediate(ctx)
		t.Fatalf("RemoveExternal completed while BEGIN IMMEDIATE was active: %v", rmErr)
	default:
	}
	outer.rollbackImmediate(ctx)
	if rmErr := <-done; rmErr != nil {
		t.Fatalf("RemoveExternal after rollback = %v, want nil", rmErr)
	}
	if _, statErr := os.Stat(extRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ext still exists after removal: %v", statErr)
	}
	if externals, extErr := outer.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after removal = (%+v, %v), want empty", externals, extErr)
	}
}

func TestMatchesExternalIdentitySiblingRepoPegHistory(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)

	// Sibling repository peg-history external with caller-resolved OperativeURL:
	// -r1 ^/../library/renamed@2 resolved through peg history to file:///tmp/library/orig.
	siblingExt := External{
		LocalPath:           "enc",
		Kind:                svn.NodeDir,
		DefinitionReposPath: "../library/renamed",
		Operative:           svn.Revision{Kind: svn.RevisionNumber, Number: 1},
		Peg:                 svn.Revision{Kind: svn.RevisionNumber, Number: 2},
		OperativeURL:        "file:///tmp/library/orig",
	}
	if !db.matchesExternalIdentity(wcIdentity{url: "file:///tmp/library/orig"}, siblingExt) {
		t.Fatal("matchesExternalIdentity rejected verified sibling-repo peg-history OperativeURL")
	}
	if db.matchesExternalIdentity(wcIdentity{url: "file:///tmp/library/other"}, siblingExt) {
		t.Fatal("matchesExternalIdentity accepted unrelated URL in same sibling repository")
	}
	// Without a caller-resolved OperativeURL, a mismatched URL in the same
	// repository must NOT be trusted.
	unresolvedExt := siblingExt
	unresolvedExt.OperativeURL = ""
	if db.matchesExternalIdentity(wcIdentity{url: "file:///tmp/library/orig"}, unresolvedExt) {
		t.Fatal("matchesExternalIdentity accepted unresolved peg-history URL mismatch")
	}
	// Full-URL external pointing to a different repository with verified OperativeURL.
	fullURLExt := External{
		LocalPath:           "enc-http",
		Kind:                svn.NodeDir,
		DefinitionReposPath: "https://example.test/library/renamed",
		Operative:           svn.Revision{Kind: svn.RevisionNumber, Number: 1},
		Peg:                 svn.Revision{Kind: svn.RevisionNumber, Number: 2},
		OperativeURL:        "https://example.test/library/orig",
	}
	if !db.matchesExternalIdentity(wcIdentity{url: "https://example.test/library/orig"}, fullURLExt) {
		t.Fatal("matchesExternalIdentity rejected verified full-URL peg-history OperativeURL")
	}
	if db.matchesExternalIdentity(wcIdentity{url: "https://evil.example/other/orig"}, fullURLExt) {
		t.Fatal("matchesExternalIdentity accepted unrelated replacement repository for full-URL external")
	}
}

func TestInstallFileExternalRejectsOverlappingPendingWorkAndPreservesSiblingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)

	if err := os.MkdirAll(filepath.Join(db.RootPath(), "vendor"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(db.RootPath(), "other"), 0o750); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(db.RootPath(), "other", "keep.txt")
	if err := os.WriteFile(siblingFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'vendor',0,'',1,'trunk/vendor',1,'normal','dir')`); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(db.RootPath(), "vendor", "ext.txt")
	if err := db.RegisterExternal(ctx, External{
		LocalPath: "vendor/ext.txt", ParentPath: "vendor", RepositoryID: 1,
		Presence: PresenceNormal, Kind: svn.NodeFile, DefinitionPath: "", DefinitionReposPath: "lib/ext.txt",
	}); err != nil {
		t.Fatal(err)
	}

	// Overlapping work items (exact path and ancestor dir) must fail with
	// ErrWCCleanupRequired before mutating NODES or disk.
	for _, tc := range []struct {
		name string
		item *skel.Node
	}{
		{name: "same_file", item: FileRemoveWork("vendor/ext.txt")},
		{name: "ancestor_dir", item: DirectoryRemoveWork("vendor", false)},
	} {
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM WORK_QUEUE`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Enqueue(ctx, tc.item); err != nil {
			t.Fatal(err)
		}
		err := db.InstallFileExternal(ctx, extPath, db.RepositoryRoot(), db.RepositoryUUID(), "lib/ext.txt", 1, nil, []byte("v1\n"), 1, time.Time{}, "alice", false)
		if !errors.Is(err, svn.ErrWCCleanupRequired) {
			t.Fatalf("InstallFileExternal(%s pending work) = %v, want ErrWCCleanupRequired", tc.name, err)
		}
		if _, statErr := os.Stat(extPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("InstallFileExternal(%s) created file despite pending work: %v", tc.name, statErr)
		}
	}

	// Disjoint sibling work item must be left untouched while vendor/ext.txt installs.
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM WORK_QUEUE`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Enqueue(ctx, FileRemoveWork("other/keep.txt")); err != nil {
		t.Fatal(err)
	}
	if err := db.InstallFileExternal(ctx, extPath, db.RepositoryRoot(), db.RepositoryUUID(), "lib/ext.txt", 1, nil, []byte("v1\n"), 1, time.Time{}, "alice", false); err != nil {
		t.Fatalf("InstallFileExternal with disjoint sibling work = %v, want nil", err)
	}
	if got, err := os.ReadFile(extPath); err != nil || string(got) != "v1\n" { //nolint:gosec // test temp directory path
		t.Fatalf("vendor/ext.txt = (%q, %v), want v1", got, err)
	}
	if got, err := os.ReadFile(siblingFile); err != nil || string(got) != "keep\n" { //nolint:gosec // test temp directory path
		t.Fatalf("sibling other/keep.txt = (%q, %v), want preserved", got, err)
	}
	var remaining int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("remaining sibling WORK_QUEUE count = (%d, %v), want (1, nil)", remaining, err)
	}
}

func TestRemoveExternalRestoreFailureMarksErrExternalRestore(t *testing.T) {
	t.Parallel()
	t.Run("obstructed_file_external", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		obstructDir := filepath.Join(db.RootPath(), "fext.txt")
		if err := os.Mkdir(obstructDir, 0o750); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external,translated_size) VALUES (1,'fext.txt',0,'',1,'a/fext.txt',1,'normal','file',1,5)`,
			`CREATE TRIGGER reject_ext_restore BEFORE INSERT ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'restore blocked'); END`,
		} {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		ext := External{
			LocalPath:           "fext.txt",
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeFile,
			DefinitionPath:      "",
			DefinitionReposPath: "a/fext.txt",
		}
		err := db.RemoveExternal(ctx, ext, false)
		if !errors.Is(err, ErrExternalRestore) || !errors.Is(err, svn.ErrWCObstructedUpdate) || !strings.Contains(err.Error(), "restore blocked") {
			t.Fatalf("RemoveExternal(obstructed file + restore failure) = %v, want ErrExternalRestore + ErrWCObstructedUpdate + restore blocked", err)
		}
	})

	t.Run("locked_dir_external", func(t *testing.T) {
		t.Parallel()
		outer := createTestWorkingCopy(t)
		defer testutil.Close(t, outer)
		ctx := t.Context()

		if _, err := outer.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		extRoot := filepath.Join(outer.RootPath(), "locked")
		inner, err := Create(ctx, extRoot, CreateOptions{
			RepositoryRoot: "file:///repo",
			RepositoryUUID: "uuid-inner",
			RepositoryPath: "lib",
			Revision:       1,
			Depth:          svn.DepthInfinity,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
			`INSERT INTO WC_LOCK VALUES(1,'',-1)`,
		} {
			if _, err = inner.sql.ExecContext(ctx, stmt); err != nil {
				_ = inner.Close()
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		if err = inner.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err = outer.sql.ExecContext(ctx, `CREATE TRIGGER reject_ext_restore BEFORE INSERT ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'restore blocked'); END`); err != nil {
			t.Fatal(err)
		}
		ext := External{
			LocalPath:           "locked",
			ParentPath:          "",
			RepositoryID:        1,
			Presence:            PresenceNormal,
			Kind:                svn.NodeDir,
			DefinitionPath:      "",
			DefinitionReposPath: "lib",
		}
		err = outer.RemoveExternal(ctx, ext, false)
		if !errors.Is(err, ErrExternalRestore) || !errors.Is(err, svn.ErrWCLocked) || !strings.Contains(err.Error(), "restore blocked") {
			t.Fatalf("RemoveExternal(locked dir + restore failure) = %v, want ErrExternalRestore + ErrWCLocked + restore blocked", err)
		}
	})
}
