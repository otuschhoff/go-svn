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
)

func TestStatusWalkConflictVictims(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, root := t.Context(), db.RootPath()
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, presence, kind) VALUES
		(?, 'absent', 0, '', 'not-present', 'file'), (?, 'sparse', 0, '', 'excluded', 'file')`, db.wcID, db.wcID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ignored.o", "loose", "tail"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	version := ConflictVersion{Root: db.RepositoryRoot(), UUID: db.RepositoryUUID(), Path: "trunk/file", Revision: 1, Kind: svn.NodeFile}
	for _, name := range []string{"loose", "missing"} {
		if err := db.RecordMergeTreeConflict(ctx, filepath.Join(root, name), "deleted", "edited", version, version); err != nil {
			t.Fatal(err)
		}
	}
	var paths, excluded []string
	options := StatusOptions{Depth: svn.DepthUnknown, IncludeNotPresent: true, Excluded: func(path string) { excluded = append(excluded, path) }}
	stop := errors.New("stop status")
	statuses := map[string]*Status{}
	err := db.Status(ctx, root, options, func(s *Status) error {
		paths = append(paths, s.RelativePath)
		statuses[s.RelativePath] = s
		if s.RelativePath == "missing" {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil || !slices.Equal(paths, []string{"", "absent", "loose", "missing"}) || !slices.Equal(excluded, []string{filepath.Join(root, "sparse")}) {
		t.Fatalf("Status visited %q, excluded %q, returned %v", paths, excluded, err)
	}
	if statuses["absent"].NodeStatus != StatusDeleted || !statuses["missing"].TreeConflicted || !statuses["loose"].TreeConflicted {
		t.Fatalf("absent: %+v, missing: %+v, loose: %+v", statuses["absent"], statuses["missing"], statuses["loose"])
	}
	assertStatus(t, statuses, "", StatusIncomplete, StatusNormal, StatusNormal)
	assertStatus(t, statuses, "loose", StatusUnversioned, StatusNone, StatusNone)
	assertStatus(t, statuses, "missing", StatusMissing, StatusNone, StatusNone)
}

func TestStatusEditorMarkParent(t *testing.T) {
	t.Parallel()
	root := &Status{RepositoryStatus: StatusNone}
	editor := statusEditor{statuses: map[string]*Status{"": root}}
	dir := editor.mark("dir", svn.NodeDir, StatusAdded)
	editor.mark("dir/file", svn.NodeUnknown, StatusDeleted)
	file := editor.mark("dir/file", svn.NodeFile, StatusAdded)
	if root.RepositoryStatus != StatusModified || dir.RepositoryStatus != StatusAdded || dir.RepositoryTextStatus != StatusModified {
		t.Fatalf("parent changes: root=%+v dir=%+v", root, dir)
	}
	if file.RepositoryStatus != StatusReplaced || file.Kind != svn.NodeFile {
		t.Fatalf("replacement: %+v", file)
	}
}

func TestStatusWalkErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	statuses := map[string]*Status{}
	_, pathsErr := db.versionedPaths(ctx, "", svn.DepthInfinity)
	_, lockErr := db.isWCLocked(ctx, "")
	victimsErr := db.addConflictVictims(ctx, "", svn.DepthInfinity, statuses)
	walkErr := db.addUnversioned(ctx, "", StatusOptions{}, statuses)
	for _, err := range []error{pathsErr, lockErr, victimsErr, walkErr} {
		if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
			t.Fatalf("expected unwrapped cancellation, got %v", err)
		}
	}
	if _, err := db.sql.ExecContext(t.Context(), `DROP TABLE ACTUAL_NODE`); err != nil {
		t.Fatal(err)
	}
	err := db.addConflictVictims(t.Context(), "subdir", svn.DepthInfinity, statuses)
	var sqliteErr interface{ Code() int }
	if !errors.As(errors.Unwrap(err), &sqliteErr) || !strings.Contains(err.Error(), "subdir") {
		t.Fatalf("expected conflict query context and SQLite cause, got %v", err)
	}
}
