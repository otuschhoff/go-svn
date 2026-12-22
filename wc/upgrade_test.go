package wc

import (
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

func TestUpgradeRollsBackConflictFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(ctx, `
		ALTER TABLE NODES DROP COLUMN inherited_props;
		PRAGMA user_version=29;
		UPDATE NODES SET presence='absent';
		INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,conflict_old) VALUES(1,'f','','f.r1');
		CREATE TRIGGER fail_conflict BEFORE UPDATE ON ACTUAL_NODE
		BEGIN SELECT RAISE(ABORT,'forced conflict failure'); END;`); err != nil {
		t.Fatal(err)
	}
	var notifications int
	notify := func(path string, skipped bool) {
		if path != db.RootPath() || skipped {
			t.Errorf("unexpected notification: %q, skipped=%t", path, skipped)
		}
		notifications++
	}
	err := Upgrade(ctx, db.RootPath(), 0, nil, notify)
	if err == nil || !strings.Contains(err.Error(), "migrate legacy conflict") {
		t.Fatalf("conflict migration error = %v", err)
	}
	if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), "forced conflict failure") {
		t.Fatalf("conflict migration cause = %v", cause)
	}
	var presence string
	if err = db.sql.QueryRowContext(ctx, "SELECT presence FROM NODES WHERE local_relpath=''").Scan(&presence); err != nil {
		t.Fatal(err)
	}
	if presence != "absent" || notifications != 0 {
		t.Fatalf("failed upgrade left presence=%q, notifications=%d", presence, notifications)
	}
	if _, err = db.sql.ExecContext(ctx, "DROP TRIGGER fail_conflict"); err != nil {
		t.Fatal(err)
	}
	if err = Upgrade(ctx, db.RootPath(), 0, nil, notify); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	if notifications != 1 {
		t.Fatalf("retry notifications = %d, want 1", notifications)
	}
}

func TestUpgradeDirectoryExternals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	childPath := filepath.Join(db.RootPath(), "child")
	child, err := Create(ctx, childPath, CreateOptions{RepositoryRoot: db.RepositoryRoot(), RepositoryUUID: db.RepositoryUUID()})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, child)
	if err = db.recordUpdateExternals(ctx, "", "", []byte("^/missing missing\n^/child child")); err != nil {
		t.Fatal(err)
	}
	var paths []string
	notify := func(path string, _ bool) { paths = append(paths, path) }
	if err = Upgrade(ctx, db.RootPath(), MaxFormat, nil, notify); err != nil {
		t.Fatal(err)
	}
	if err = Upgrade(ctx, db.RootPath(), 0, nil, notify); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != db.RootPath() || paths[1] != childPath {
		t.Fatalf("upgrade notifications = %q, want root then child exactly once", paths)
	}
	if err = Upgrade(ctx, childPath, CurrentFormat, nil, nil); !errors.Is(err, svn.ErrWCUnsupportedFormat) {
		t.Fatalf("downgrade external: %v", err)
	}
}

func TestUpgradeSentinels(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	root := db.RootPath()
	testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Upgrade(ctx, root, 0, nil, nil); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled upgrade = %v, want direct context.Canceled", err)
	}
	if err := os.Truncate(filepath.Join(root, ".svn", "entries"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := entriesFormat(root); !errors.Is(err, io.EOF) || errors.Unwrap(err) != nil {
		t.Fatalf("empty entries = %v, want direct io.EOF", err)
	}
}
