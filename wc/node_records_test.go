package wc

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestWalkInfoConflictVictims(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, root := t.Context(), db.RootPath()
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, presence, kind) VALUES
		(?, 'a', 0, '', 'normal', 'file'), (?, 'b', 0, '', 'server-excluded', 'file'), (?, 'd', 0, '', 'normal', 'file')`, db.wcID, db.wcID, db.wcID); err != nil {
		t.Fatal(err)
	}
	left := ConflictVersion{Root: db.RepositoryRoot(), UUID: db.RepositoryUUID(), Path: "trunk/file", Revision: 1, Kind: svn.NodeFile}
	right := left
	right.Revision++
	for _, name := range []string{"a", "c"} {
		if err := db.RecordMergeTreeConflict(ctx, filepath.Join(root, name), "deleted", "edited", left, right); err != nil {
			t.Fatal(err)
		}
	}
	stop := errors.New("stop walking")
	var paths []string
	err := db.WalkInfo(ctx, root, svn.DepthInfinity, func(info *Info) error {
		paths = append(paths, info.RelativePath)
		if info.RelativePath == "" {
			return nil
		}
		if c := info.Conflict; c == nil || !c.Tree || c.Operation != "merge" || c.Left != left || c.Right != right {
			t.Fatalf("conflict for %q = %+v", info.RelativePath, c)
		}
		if info.RelativePath == "c" {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil || !slices.Equal(paths, []string{"", "a", "c"}) {
		t.Fatalf("WalkInfo visited %q, returned %v", paths, err)
	}
}

func TestNodeRecordSQLErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	target := filepath.Join(db.RootPath(), "missing")
	if row, err := db.readActual(ctx, "missing"); row != nil || err != nil {
		t.Fatalf("missing actual node = %v, %v", row, err)
	}
	if _, err := db.InheritedPropList(ctx, target); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("missing inherited properties: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, actualErr := db.readActual(canceled, "missing")
	_, readErr := db.InheritedPropList(canceled, target)
	writeErr := db.CacheInheritedProps(canceled, target, nil)
	for _, err := range []error{actualErr, readErr, writeErr} {
		if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
			t.Fatalf("expected unwrapped cancellation, got %v", err)
		}
	}
	if _, err := db.sql.ExecContext(ctx, `DROP TABLE ACTUAL_NODE; DROP TABLE NODES`); err != nil {
		t.Fatal(err)
	}
	_, actualErr = db.readActual(ctx, "missing")
	_, readErr = db.InheritedPropList(ctx, target)
	writeErr = db.CacheInheritedProps(ctx, target, nil)
	for op, err := range map[string]error{
		`read actual node "missing"`:               actualErr,
		`read inherited properties for "missing"`:  readErr,
		`cache inherited properties for "missing"`: writeErr,
	} {
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), op+": ") {
			t.Errorf("%s: expected wrapped SQLite error, got %v", op, err)
		}
	}
}
