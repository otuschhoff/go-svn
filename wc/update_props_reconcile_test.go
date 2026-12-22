package wc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestReconcileUpdatePropertiesChoices(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	base := svn.Props{"custom": []byte("base"), props.Mergeinfo: []byte("/trunk:1")}
	mine := svn.Props{"custom": []byte("mine"), props.Mergeinfo: []byte("/trunk:1-2"), "local": {}}
	theirs := svn.Props{"custom": []byte("theirs"), props.Mergeinfo: []byte("/trunk:1,3"), "upstream": []byte("new")}
	for _, tc := range []struct {
		path   string
		choice ConflictChoice
		want   string
		state  byte
	}{
		{"base", ConflictBase, "base", 'G'},
		{"theirs", ConflictTheirs, "theirs", 'G'},
		{"working", ConflictWorking, "mine", 'G'},
		{"mine", ConflictMine, "mine", 'G'},
		{"mine-conflict", ConflictMineConflict, "mine", 'G'},
		{"theirs-conflict", ConflictTheirsConflict, "mine", 'G'},
		{"postpone", ConflictPostpone, "mine", 'C'},
	} {
		editor := updateEditor{database: db, target: 2, options: UpdateOptions{Accept: tc.choice}}
		var state byte
		if err := db.reconcileUpdateProperties(ctx, &editor, tc.path, svn.NodeFile, base, mine, theirs, &state); err != nil {
			t.Fatal(err)
		}
		row, err := db.readActual(ctx, tc.path)
		if err != nil || row == nil {
			t.Fatalf("%s: actual row = %+v, %v", tc.path, row, err)
		}
		got, err := parseProperties(row.properties)
		want := svn.Props{"custom": []byte(tc.want), props.Mergeinfo: []byte("/trunk:1-3"), "local": {}, "upstream": []byte("new")}
		if err != nil || !propsEqual(got, want) || state != tc.state {
			t.Errorf("%s: properties = %q, state = %q, error = %v", tc.path, got, state, err)
		}
		if tc.choice == ConflictPostpone {
			if row.conflict == nil || !slices.Equal(row.conflict.PropertyNames, []string{"custom"}) {
				t.Errorf("postponed conflict = %+v", row.conflict)
			}
		} else if row.conflict != nil {
			t.Errorf("%s: unexpected conflict = %+v", tc.path, row.conflict)
		}
	}
}

func TestReconcileUpdatePropertiesLocalOverride(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	editor := updateEditor{database: db}
	local := svn.Props{"empty": {}}
	var state byte
	if err := db.reconcileUpdateProperties(ctx, &editor, "file", svn.NodeFile, nil, local, nil, &state); err != nil {
		t.Fatal(err)
	}
	row, err := db.readActual(ctx, "file")
	if err != nil || row == nil || state != 0 {
		t.Fatalf("local addition: actual row = %+v, state = %q, error = %v", row, state, err)
	}
	got, err := parseProperties(row.properties)
	if err != nil || !propsEqual(got, local) {
		t.Fatalf("empty property = %q, %v", got, err)
	}
	if err = db.reconcileUpdateProperties(ctx, &editor, "file", svn.NodeFile, nil, local, local, &state); err != nil {
		t.Fatal(err)
	}
	row, err = db.readActual(ctx, "file")
	if err != nil || row == nil || row.properties != nil || row.conflict != nil || state != 'G' {
		t.Fatalf("matching incoming addition: actual row = %+v, state = %q, error = %v", row, state, err)
	}
}

func TestUpdatePropertiesSQLErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	editor := updateEditor{database: db}
	var state byte
	local := svn.Props{"local": []byte("value")}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, err := range []error{
		db.reconcileUpdateProperties(canceled, &editor, "file", svn.NodeFile, nil, local, svn.Props{}, &state),
		db.RefreshExternals(canceled, db.RootPath()),
		db.recordUpdateExternals(canceled, "dir", "trunk", nil),
	} {
		if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
			t.Errorf("expected direct cancellation, got %v", err)
		}
	}
	if _, err := db.sql.ExecContext(ctx, `DROP TABLE ACTUAL_NODE;
		CREATE TRIGGER reject_external BEFORE INSERT ON EXTERNALS BEGIN SELECT RAISE(ABORT, 'reject external'); END`); err != nil {
		t.Fatal(err)
	}
	for op, err := range map[string]error{
		`clear updated properties for "file"`: db.reconcileUpdateProperties(ctx, &editor, "file", svn.NodeFile, nil, nil, local, &state),
		`store updated properties for "file"`: db.reconcileUpdateProperties(ctx, &editor, "file", svn.NodeFile, nil, local, svn.Props{}, &state),
		`store conflict for "file"`:           db.RecordMergeTreeConflict(ctx, editor.localPath("file"), "deleted", "edited", ConflictVersion{}, ConflictVersion{}),
		`query external definitions under ""`: db.RefreshExternals(ctx, db.RootPath()),
		`register external "dir/vendor"`:      db.recordUpdateExternals(ctx, "dir", "trunk", []byte("^/lib vendor")),
	} {
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), op+": ") {
			t.Errorf("%s: expected wrapped SQLite error, got %v", op, err)
		}
	}
}

func TestRefreshExternalsCorruptProperties(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal', properties='(svn:externals' WHERE local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	if err := db.RefreshExternals(ctx, db.RootPath()); !errors.Is(err, svn.ErrWCCorrupt) || !strings.Contains(err.Error(), "properties skeleton") {
		t.Fatalf("malformed properties: %v", err)
	}
	if n := db.sql.Stats().InUse; n != 0 {
		t.Errorf("external definition scan left %d connections in use", n)
	}
}
