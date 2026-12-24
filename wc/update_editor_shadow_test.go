package wc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

func TestUpdateEditorShadowReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	var events []notify.Notify
	editor := &updateEditor{
		database: db, target: 2, repositoryBase: "trunk",
		shadowDeleted: map[string]bool{"victim": true},
		options:       UpdateOptions{Notify: func(n notify.Notify) { events = append(events, n) }},
	}
	if err := editor.closeShadow(ctx, "victim", svn.NodeDir, 'A', 1); !errors.Is(err, svn.ErrWCCorrupt) || len(events) != 0 {
		t.Fatalf("missing delete conflict = %v, events = %+v", err, events)
	}
	if err := db.recordTreeConflict(ctx, editor, "victim", svn.NodeFile, "edited", "deleted"); err != nil {
		t.Fatal(err)
	}
	text := skel.NewList(skel.NewString(conflictKindText), skel.NewList(skel.NewString("old"), skel.NewString("mine"), skel.NewString("new")))
	if err := db.appendConflictRecord(ctx, editor, "victim", svn.NodeFile, text); err != nil {
		t.Fatal(err)
	}
	dir := &updateDirectory{editor: editor, path: "victim", added: true, props: make(svn.Props), depth: svn.DepthInfinity, shadowDepth: 1}
	if err := dir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	actual, err := db.readActual(ctx, "victim")
	if err != nil || actual == nil || actual.conflict == nil {
		t.Fatalf("missing shadow conflict: %+v, %v", actual, err)
	}
	c := actual.conflict
	if !c.Tree || c.TreeAction != "replaced" || c.TreeReason != "edited" || c.Left.Kind != svn.NodeFile || c.Right.Kind != svn.NodeDir || !c.Text || c.WorkingPath != "mine" {
		t.Fatalf("replacement conflict = %+v", c)
	}
	if len(events) != 1 || events[0].Action != notify.ActionUpdateShadowed || events[0].ContentState != 'A' || events[0].Path != editor.localPath("victim") {
		t.Fatalf("replacement events = %+v", events)
	}

	// A subsequent property edit on the shadowed directory must be replayable.
	dir.added = false
	if err = dir.ChangeProp(ctx, "p", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if err = dir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(editor.shadowChanges) != 1 || editor.shadowChanges[0].Path != "victim" || len(events) != 2 || events[1].ContentState != 'U' {
		t.Fatalf("shadowed property edit = %+v, events = %+v", editor.shadowChanges, events)
	}
}

func TestUpdateEditorDirectoryWriteErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	editor := &updateEditor{database: db, target: 1}
	dir := &updateDirectory{editor: editor, path: "dir", added: true, depth: svn.DepthInfinity}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := dir.Close(canceled); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled directory close = %v", err)
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER reject_node BEFORE INSERT ON NODES
 BEGIN SELECT RAISE(ABORT,'node rejected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(ctx); errors.Unwrap(err) == nil || !strings.Contains(err.Error(), `write updated directory "dir"`) {
		t.Fatalf("directory write = %v", err)
	}
	if err := dir.AbsentFile(ctx, "dir/file"); errors.Unwrap(err) == nil || !strings.Contains(err.Error(), `record server-excluded node "dir/file"`) {
		t.Fatalf("absent file = %v", err)
	}
}
