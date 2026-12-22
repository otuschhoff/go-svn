package wc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestUpdateEditorCloseEditRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal';
 CREATE TRIGGER reject_child BEFORE INSERT ON NODES WHEN NEW.local_relpath='child'
 BEGIN SELECT RAISE(ABORT,'child rejected'); END`); err != nil {
		t.Fatal(err)
	}
	options := UpdateOptions{
		dirents: []svn.Dirent{{Path: "child", Kind: svn.NodeDir}},
		Notify:  func(n notify.Notify) { t.Errorf("unexpected notification: %+v", n) },
	}
	for _, canceled := range []bool{false, true} {
		editor, err := NewUpdateEditor(ctx, db, db.RootPath(), options)
		if err != nil {
			t.Fatal(err)
		}
		if err = editor.SetTargetRevision(ctx, 1); err != nil {
			t.Fatal(err)
		}
		closeCtx := ctx
		if canceled {
			var cancel context.CancelFunc
			closeCtx, cancel = context.WithCancel(ctx)
			cancel()
		}
		err = editor.CloseEdit(closeCtx)
		if canceled {
			if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
				t.Fatalf("canceled close = %v", err)
			}
		} else if errors.Unwrap(err) == nil || !strings.Contains(err.Error(), `record missing update child "child"`) || !strings.Contains(err.Error(), "child rejected") {
			t.Fatalf("close error = %v", err)
		}
		info, err := db.Info(ctx, db.RootPath())
		if err != nil || info.Revision != 0 {
			t.Fatalf("root after rollback = %+v, %v", info, err)
		}
	}
}
