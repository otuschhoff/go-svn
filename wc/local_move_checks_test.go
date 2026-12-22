package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMoveWithRevisionsRejectsNestedWorkingCopy(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "dst")
	if err := db.Mkdir(t.Context(), src, false); err != nil {
		t.Fatal(err)
	}
	admin := filepath.Join(src, "child", ".SvN")
	if err := os.MkdirAll(admin, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	err := db.MoveWithRevisions(t.Context(), src, dst, false, true, nil)
	if !errors.Is(err, svn.ErrWCObstructedUpdate) || errors.Unwrap(err) != nil {
		t.Fatalf("nested move: %v", err)
	}
	if _, err = os.Stat(admin); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after rejection: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = checkMoveObstructions(ctx, src); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled walk: %v", err)
	}
	if err = checkMoveObstructions(t.Context(), dst); !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "walk move source ") {
		t.Fatalf("missing move source: %v", err)
	}
}

func TestMoveAddedFileChangelist(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "dst")
	if err := os.WriteFile(src, nil, workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, src, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChangelist(ctx, src, "review"); err != nil {
		t.Fatal(err)
	}
	if err := db.Move(ctx, src, dst, false); err != nil {
		t.Fatal(err)
	}
	info, err := db.Info(ctx, dst)
	if err != nil || info.Changelist != "review" || info.MovedFrom != "" {
		t.Fatalf("destination after move: %+v, %v", info, err)
	}
	var count int
	if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM ACTUAL_NODE WHERE local_relpath='src' AND changelist IS NOT NULL`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("source changelists: %d, %v", count, err)
	}
}

func TestMoveWithRevisionsBackToSource(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "dst")
	if err := os.Mkdir(src, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,depth,properties)
 VALUES(?, 'src', 0, '', ?, 'trunk/src', 1, 'normal','dir','infinity',X'2829')`, db.wcID, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MoveWithRevisions(ctx, src, dst, false, false, nil); err != nil {
		t.Fatal(err)
	}
	info, err := db.Info(ctx, dst)
	if err != nil || info.MovedFrom != src {
		t.Fatalf("move destination: %+v, %v", info, err)
	}
	if err = db.MoveWithRevisions(ctx, dst, src, false, false, nil); err != nil {
		t.Fatal(err)
	}
	info, err = db.Info(ctx, src)
	if err != nil || info.Schedule != ScheduleNormal || info.OperationDepth != 0 || info.MovedFrom != "" {
		t.Fatalf("restored source: %+v, %v", info, err)
	}
	if _, err = db.Info(ctx, dst); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("destination after move back: %v", err)
	}
}
