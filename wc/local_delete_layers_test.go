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
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER fail_delete AFTER DELETE ON NODES BEGIN SELECT RAISE(FAIL, 'blocked'); END`); err != nil {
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
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER fail_delete; BEGIN IMMEDIATE; ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err = db.DeleteWithNotify(ctx, dir, opts, record); err != nil {
		t.Fatal(err)
	}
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
	if err := db.Delete(ctx, filepath.Join(db.RootPath(), "missing"), opts); !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "stat unversioned path ") {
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
