package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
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
	_, lockErr := db.readWCLocks(ctx, "")
	victimsErr := db.addConflictVictims(ctx, "", svn.DepthInfinity, statuses)
	walkErr := db.addUnversioned(ctx, "", StatusOptions{}, statuses)
	reportErr := reportStatuses(ctx, map[string]*Status{"": {RelativePath: "", NodeStatus: StatusModified}}, "", &StatusOptions{}, func(*Status) error { return nil })
	for _, err := range []error{pathsErr, lockErr, victimsErr, walkErr, reportErr} {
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

func TestStatusWalkCacheIgnoresSwitchedAndLockErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, root := t.Context(), db.RootPath()

	if err := os.MkdirAll(filepath.Join(root, "sub", "unversioned"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind) VALUES
		(?, 'sub', 0, '', ?, 'branches/feature/sub', 1, 'normal', 'dir')`, db.wcID, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProperty(ctx, root, props.GlobalIgnores, []byte("\r\n *.global \r\n\n"), false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProperty(ctx, filepath.Join(root, "sub"), props.Ignore, []byte("*.local\r\n"), false); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"sub/skip.local", "sub/skip.global", "sub/unversioned/deep.global", "sub/keep.txt"} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := db.AcquireLock(ctx, filepath.Join(root, "sub"), 0)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]*Status{}
	// Zero-value Config has a nil "config" document; Status must fall back cleanly without panicking.
	err = db.Status(ctx, root, StatusOptions{Depth: svn.DepthInfinity, Config: &config.Config{}, NoIgnore: true}, func(s *Status) error {
		got[s.RelativePath] = s
		return nil
	})
	if err != nil {
		t.Fatalf("Status with zero Config: %v", err)
	}
	if sub := got["sub"]; sub == nil || !sub.Switched || !sub.WCInfoLocked {
		t.Fatalf("expected switched+locked sub dir, got %+v", sub)
	}
	if got["sub/skip.local"] == nil || got["sub/skip.local"].NodeStatus != StatusIgnored {
		t.Fatalf("expected sub/skip.local ignored, got %+v", got["sub/skip.local"])
	}
	if got["sub/skip.global"] == nil || got["sub/skip.global"].NodeStatus != StatusIgnored {
		t.Fatalf("expected sub/skip.global ignored via ancestor svn:global-ignores, got %+v", got["sub/skip.global"])
	}
	if got["sub/keep.txt"] == nil || got["sub/keep.txt"].NodeStatus != StatusUnversioned {
		t.Fatalf("expected sub/keep.txt unversioned, got %+v", got["sub/keep.txt"])
	}
	// Targeting "sub" directly still inherits ancestor svn:global-ignores from root ("") via the walk cache,
	// while targeting a child of an unversioned directory returns ErrWCPathNotFound.
	gotSub := map[string]*Status{}
	if err := db.Status(ctx, filepath.Join(root, "sub"), StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}, func(s *Status) error {
		gotSub[s.RelativePath] = s
		return nil
	}); err != nil {
		t.Fatalf("Status on sub: %v", err)
	}
	if gotSub["sub/skip.global"] == nil || gotSub["sub/skip.global"].NodeStatus != StatusIgnored {
		t.Fatalf("expected sub/skip.global ignored when targeting sub, got %+v", gotSub["sub/skip.global"])
	}
	if err := db.Status(ctx, filepath.Join(root, "sub", "unversioned", "deep.global"), StatusOptions{Depth: svn.DepthEmpty}, func(*Status) error { return nil }); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("expected ErrWCPathNotFound for unversioned parent, got %v", err)
	}
	if err := lock.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// Explicit empty global-ignores in Config must disable built-in global ignores (e.g. *.o).
	if err := os.WriteFile(filepath.Join(root, "obj.o"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	customCfg := config.New()
	customCfg.File("config").Set("miscellany", "global-ignores", "")
	gotCustom := map[string]*Status{}
	if err := db.Status(ctx, root, StatusOptions{Depth: svn.DepthInfinity, Config: customCfg}, func(s *Status) error {
		gotCustom[s.RelativePath] = s
		return nil
	}); err != nil {
		t.Fatalf("Status with cleared global-ignores: %v", err)
	}
	if gotCustom["obj.o"] == nil || gotCustom["obj.o"].NodeStatus != StatusUnversioned {
		t.Fatalf("expected obj.o unversioned when global-ignores cleared, got %+v", gotCustom["obj.o"])
	}

	// Corrupt WC_LOCK rows must surface an error rather than being silently ignored.
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO WC_LOCK (wc_id, local_dir_relpath, locked_levels) VALUES (?, '', 'corrupt')`, db.wcID); err != nil {
		t.Fatal(err)
	}
	if err := db.Status(ctx, root, StatusOptions{Depth: svn.DepthInfinity}, func(*Status) error { return nil }); err == nil || !strings.Contains(err.Error(), "scan working-copy lock") {
		t.Fatalf("expected WC_LOCK scan error from Status, got %v", err)
	}
}
