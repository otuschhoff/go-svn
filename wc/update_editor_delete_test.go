package wc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestUpdateEditorMixedRevisionCopySource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES
 (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,depth)
 VALUES (?1,'src',0,'',?2,'trunk/src',1,'normal','dir','infinity'),
 (?1,'src/child',0,'src',?2,'trunk/src/child',2,'normal','dir','infinity')`, db.wcID, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	editor := &updateEditor{database: db, target: 3, repositoryBase: "trunk"}
	source := &delta.CopySource{Path: "/trunk/src", Rev: 1}
	if row, err := editor.materializeCopyDirectory(ctx, "dst", source); err != nil || row != nil {
		t.Fatalf("mixed-revision copy = %+v, %v", row, err)
	}
	if _, err := db.readNode(ctx, "NODES_BASE", "dst"); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("unexpected destination after skipped copy: %v", err)
	}
	if _, err := db.sql.ExecContext(ctx, "UPDATE NODES SET revision=1 WHERE local_relpath='src/child'"); err != nil {
		t.Fatal(err)
	}
	if row, err := editor.materializeCopyDirectory(ctx, "dst", source); err != nil || row == nil {
		t.Fatalf("single-revision copy = %+v, %v", row, err)
	}
	child, err := db.readNode(ctx, "NODES_BASE", "dst/child")
	if err != nil || child.reposPath != "trunk/dst/child" || child.revision != 3 {
		t.Fatalf("copied child = %+v, %v", child, err)
	}
}

func TestUpdateEditorDeleteEntryErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	editor := &updateEditor{database: db, deleted: make(map[string]bool)}
	dir := updateDirectory{editor: editor}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := dir.DeleteEntry(canceled, "child", 1); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled delete = %v", err)
	}
	if _, err := db.sql.ExecContext(ctx, "DROP TABLE EXTERNALS"); err != nil {
		t.Fatal(err)
	}
	err := dir.DeleteEntry(ctx, "child", 1)
	if errors.Unwrap(err) == nil || !strings.Contains(err.Error(), `delete external definitions under "child"`) {
		t.Fatalf("delete error = %v", err)
	}
}
