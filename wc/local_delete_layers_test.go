package wc

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestDeleteWithNotifySavepointRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	dir := filepath.Join(db.RootPath(), "dir")
	child := filepath.Join(dir, "child")
	if err := db.Mkdir(ctx, child, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,presence,kind,file_external) VALUES(1,'dir/file',0,'dir','normal','file',1);
INSERT INTO EXTERNALS(wc_id,local_relpath,parent_relpath,repos_id,presence,kind,def_local_relpath,def_repos_relpath)
VALUES(1,'dir/file','dir',1,'normal','file','dir','x'),(1,'dir/folder','dir',1,'normal','dir','dir','x')`); err != nil {
		t.Fatal(err)
	}
	checkExternals := func(want string) {
		t.Helper()
		var got string
		if err := db.sql.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM NODES WHERE file_external=1)||' '||(SELECT group_concat(local_relpath) FROM (SELECT local_relpath FROM EXTERNALS ORDER BY 1))`).Scan(&got); err != nil || got != want {
			t.Fatalf("externals: %q, want %q, %v", got, want, err)
		}
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER fail_delete AFTER DELETE ON NODES WHEN OLD.file_external IS NOT 1 BEGIN SELECT RAISE(FAIL, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	var events []notify.Notify
	record := func(n notify.Notify) { events = append(events, n) }
	opts := DeleteOptions{KeepLocal: true}
	err := db.DeleteWithNotify(ctx, dir, opts, record)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `delete working layers under "dir": `) || len(events) != 0 {
		t.Fatalf("delete failure: %v, events: %+v", err, events)
	}
	for _, name := range []string{dir, child} {
		if _, err = db.Info(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	checkExternals("1 dir/file,dir/folder")
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER fail_delete; BEGIN IMMEDIATE; ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err = db.DeleteWithNotify(ctx, dir, opts, record); err != nil {
		t.Fatal(err)
	}
	checkExternals("0 dir/folder") // The folder stays on disk.
	want := []notify.Notify{{Action: notify.ActionCommitDeleted, Path: dir}, {Action: notify.ActionCommitDeleted, Path: child}}
	if !slices.Equal(events, want) {
		t.Fatalf("delete notifications: %+v", events)
	}
	if _, err = os.Stat(child); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Info(ctx, child); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("child after delete: %v", err)
	}
}

func TestDeleteUnversionedGuards(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	opts := DeleteOptions{Force: true}
	if err := db.Delete(ctx, filepath.Join(db.RootPath(), ".svn", "wc.db"), opts); !errors.Is(err, svn.ErrReservedFilenameSpecified) {
		t.Fatalf("administrative path: %v", err)
	}
	if err := db.Delete(ctx, filepath.Join(db.RootPath(), "missing"), opts); !errors.Is(err, svn.ErrBadFilename) {
		t.Fatalf("missing target: %v", err)
	}
	outside := t.TempDir()
	name := filepath.Join(outside, "child")
	if err := os.WriteFile(name, nil, workingFileMode); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(db.RootPath(), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := db.Delete(ctx, filepath.Join(link, "child"), opts); !errors.Is(err, svn.ErrWCObstructedUpdate) {
		t.Fatalf("symlink ancestor: %v", err)
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatal(err)
	}
}
