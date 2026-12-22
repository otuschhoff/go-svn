package wc

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestReplayMovedUpdateDeleteRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	sum, err := db.installPristineBytes(ctx, []byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_path, revision, presence, moved_here, moved_to, kind, checksum) VALUES
		(?1, 'src', 0, '', 'trunk/src', 2, 'normal', NULL, NULL, 'dir', NULL),
		(?1, 'src', 1, '', NULL, NULL, 'base-deleted', NULL, 'dst', 'dir', NULL),
		(?1, 'src/new', 0, 'src', 'trunk/src/new', 2, 'normal', NULL, NULL, 'file', ?2),
		(?1, 'dst', 1, '', 'trunk/src', 1, 'normal', 1, NULL, 'dir', NULL),
		(?1, 'dst/old', 1, 'dst', 'trunk/src/old', 1, 'normal', 1, NULL, 'file', ?2);
		CREATE TRIGGER reject_delete BEFORE DELETE ON NODES BEGIN SELECT RAISE(FAIL, 'reject delete'); END`, db.wcID, sum.Serialize())
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(db.RootPath(), "dst")
	if err = os.Mkdir(dst, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	old, added := filepath.Join(dst, "old"), filepath.Join(dst, "new")
	if err = os.WriteFile(old, []byte("base"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	victim, err := db.Info(ctx, filepath.Join(db.RootPath(), "src"))
	if err != nil {
		t.Fatal(err)
	}
	victim.Conflict = &Conflict{Operation: "update", TreeReason: "moved-away", TreeAction: "edited"}
	var events []notify.Notify
	db.callbacks = &ra.Callbacks{Notify: func(n notify.Notify) { events = append(events, n) }}
	err = db.resolveMovedUpdate(ctx, victim, false)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `delete move destination "dst/old": `) || len(events) != 0 {
		t.Fatalf("delete error: %v, events: %+v", err, events)
	}
	if _, err = db.Info(ctx, added); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("addition after rollback: %v", err)
	}
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER reject_delete`); err != nil {
		t.Fatal(err)
	}
	if err = db.resolveMovedUpdate(ctx, victim, false); err != nil {
		t.Fatal(err)
	}
	want := []notify.Notify{
		{Action: notify.ActionUpdateAdd, Path: added, Kind: svn.NodeFile, ContentState: 'U'},
		{Action: notify.ActionUpdateCompleted, Path: dst, Revision: 2},
	}
	if !slices.Equal(events, want) || string(testutil.ReadFile(t, added)) != "base" {
		t.Fatalf("replay events: %+v", events)
	}
	if _, err = os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file: %v", err)
	}
}
