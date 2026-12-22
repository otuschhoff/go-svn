package wc

import (
	"context"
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

func TestResolveMovedUpdateBreakRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_path, revision, presence, moved_here, moved_to, kind) VALUES
		(?1, 'gone/src', 0, 'gone', 'trunk/gone/src', 2, 'normal', NULL, NULL, 'dir'),
		(?1, 'gone/src', 1, 'gone', NULL, NULL, 'base-deleted', NULL, 'dst', 'dir'),
		(?1, 'dst', 1, '', 'trunk/gone/src', 1, 'normal', 1, NULL, 'dir');
		CREATE TRIGGER reject_break BEFORE UPDATE OF moved_here ON NODES BEGIN SELECT RAISE(FAIL, 'reject break'); END`, db.wcID)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(db.RootPath(), "gone", "src")
	var events []notify.Notify
	for range 2 {
		found, moveErr := db.movedChildren(ctx, "gone", 2, func(n notify.Notify) { events = append(events, n) })
		if moveErr != nil || !found {
			t.Fatalf("moved children: %v, %v", found, moveErr)
		}
	}
	if !slices.Equal(events, []notify.Notify{{Action: notify.ActionTreeConflict, Path: src, Kind: svn.NodeDir}}) {
		t.Fatalf("duplicate or missing conflict: %+v", events)
	}
	victim, err := db.Info(ctx, src)
	if err != nil || victim.Conflict == nil || victim.Conflict.Left.Revision != 1 || victim.Conflict.Right.Revision != 2 {
		t.Fatalf("moved child: %+v, %v", victim, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, queryErr := db.movedChildren(canceled, "gone", 2, nil)
	for _, cancelErr := range []error{queryErr, db.copyMovedBase(canceled, "gone/src", "dst", 1, true), db.resolveMovedUpdate(canceled, victim, true)} {
		if !errors.Is(cancelErr, context.Canceled) || errors.Unwrap(cancelErr) != nil {
			t.Fatalf("expected direct cancellation, got %v", cancelErr)
		}
	}
	err = db.resolveMovedUpdate(ctx, victim, true)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `clear move destination "dst": `) {
		t.Fatalf("break move: %v", err)
	}
	if info, readErr := db.Info(ctx, src); readErr != nil || info.MovedTo != victim.MovedTo || info.Conflict == nil {
		t.Fatalf("after rollback: %+v, %v", info, readErr)
	}
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER reject_break`); err != nil {
		t.Fatal(err)
	}
	if err = db.resolveMovedUpdate(ctx, victim, true); err != nil {
		t.Fatal(err)
	}
	if info, readErr := db.Info(ctx, src); readErr != nil || info.MovedTo != "" || info.Conflict != nil {
		t.Fatalf("after break: %+v, %v", info, readErr)
	}
}

func TestReplayMovedAddsHiddenLayer(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, root := t.Context(), db.RootPath()
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, presence, moved_to, kind) VALUES
		(?1, 'src', 1, '', 'base-deleted', 'dst', 'dir'),
		(?1, 'src/sub/new', 0, 'src/sub', 'normal', NULL, 'dir'),
		(?1, 'src/blocked', 0, 'src', 'normal', NULL, 'dir'),
		(?1, 'dst/sub', 2, 'dst', 'base-deleted', 'dst/sub', 'dir')`, db.wcID)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "src")
	if err = db.RecordTreeConflict(ctx, src, svn.NodeDir, "moved-away", "edited", 2); err != nil {
		t.Fatal(err)
	}
	var events []notify.Notify
	editor := updateEditor{database: db, shadowChanges: []notify.Notify{
		{Path: "src/sub/new", Kind: svn.NodeDir, ContentState: 'A'},
		{Path: "src/blocked", Kind: svn.NodeDir, ContentState: 'A'},
	}}
	editor.options.Notify = func(n notify.Notify) { events = append(events, n) }
	if err = editor.replayMovedAdds(ctx, "src"); !errors.Is(err, svn.ErrWCCorrupt) || errors.Unwrap(err) != nil {
		t.Fatalf("move cycle: %v", err)
	}
	if _, err = db.sql.ExecContext(ctx, `UPDATE NODES SET moved_to='next' WHERE local_relpath='dst/sub'`); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(root, "dst", "blocked")
	if err = os.MkdirAll(blocked, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err = editor.replayMovedAdds(ctx, "src"); err != nil || len(events) != 0 {
		t.Fatalf("obstructed addition: %v, %+v", err, events)
	}
	hidden := filepath.Join(root, "dst", "sub", "new")
	if _, err = db.Info(ctx, hidden); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("partial replay: %v", err)
	}
	if err = os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err = editor.replayMovedAdds(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if info, readErr := db.Info(ctx, hidden); readErr != nil || info.Presence != PresenceBaseDeleted || info.OperationDepth != 2 {
		t.Fatalf("hidden copy: %+v, %v", info, readErr)
	}
	want := []notify.Notify{
		{Action: notify.ActionTreeConflict, Path: filepath.Dir(hidden)},
		{Action: notify.ActionUpdateAdd, Path: filepath.Join(root, "next", "new"), Kind: svn.NodeDir},
		{Action: notify.ActionUpdateAdd, Path: blocked, Kind: svn.NodeDir},
		{Action: notify.ActionResolvedTree, Path: src},
		{Action: notify.ActionResolvedTree, Path: filepath.Dir(hidden)},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("notifications: %+v, want %+v", events, want)
	}
}
