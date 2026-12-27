package client

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestRestorePendingExternalRemovalsJoinsErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	orig := context.Canceled
	if got := joinRestoreError(orig, nil); got != orig { //nolint:errorlint // intentionally checks exact identity without wrapping
		t.Fatalf("joinRestoreError(orig, nil) = %v, want exact orig", got)
	}

	db, err := wc.Create(ctx, filepath.Join(t.TempDir(), "wc"), wc.CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-1",
		RepositoryPath: "",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Close the database so RegisterExternal fails for every pending entry.
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	pending := []wc.External{
		{LocalPath: "kept", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "a"},
		{LocalPath: "drop1", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "b"},
		{LocalPath: "drop2", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "c"},
	}
	restoreErr := restorePendingExternalRemovals(ctx, db, pending, map[string]bool{"kept": true})
	if restoreErr == nil {
		t.Fatal("restorePendingExternalRemovals(closed db) = nil, want error")
	}
	combined := joinRestoreError(orig, restoreErr)
	if !errors.Is(combined, context.Canceled) {
		t.Fatalf("combined error %v lost original context.Canceled", combined)
	}
	// Verify both dropped entries were attempted (neither skipped after the first error).
	if joined, ok := restoreErr.(interface{ Unwrap() []error }); !ok || len(joined.Unwrap()) != 2 {
		t.Fatalf("restoreErr = %v, want 2 joined restoration errors", restoreErr)
	}

	exclude := svn.DepthExclude
	for _, tc := range []struct {
		name string
		opts wc.UpdateOptions
		err  error
		want bool
	}{
		{"nil_err", wc.UpdateOptions{}, nil, false},
		{"ignore_externals", wc.UpdateOptions{IgnoreExternals: true}, context.Canceled, false},
		{"set_depth_exclude", wc.UpdateOptions{SetDepth: &exclude}, svn.ErrCLErrorProcessingExternals, false},
		{"depth_exclude_without_set_depth", wc.UpdateOptions{Depth: svn.DepthExclude}, context.Canceled, false},
		{"wc_locked", wc.UpdateOptions{}, svn.ErrWCLocked, false},
		{"canceled_update", wc.UpdateOptions{}, context.Canceled, true},
	} {
		if got := shouldRestoreExternals(tc.opts, tc.err); got != tc.want {
			t.Errorf("shouldRestoreExternals(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestRestoreCheckedOutExternalsRequiresWCLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	working := filepath.Join(t.TempDir(), "wc")
	db, err := wc.Create(ctx, working, wc.CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-1",
		RepositoryPath: "",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	ext := wc.External{
		LocalPath:           "ext",
		ParentPath:          "",
		RepositoryID:        1,
		Presence:            wc.PresenceNormal,
		Kind:                svn.NodeDir,
		DefinitionPath:      "",
		DefinitionReposPath: "lib",
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	// Lock the WC with an empty EXTERNALS table, then invoke recovery with a
	// non-lock original error (context.Canceled) so lock acquisition inside
	// restoreCheckedOutExternals -> restorePendingExternalRemovalsLocked is the
	// sole guard preventing an unlocked write.
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, "INSERT INTO WC_LOCK VALUES(1,'',-1)"); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	restoreErr := restoreCheckedOutExternals(ctx, working, []wc.External{ext}, wc.UpdateOptions{}, context.Canceled)
	if !errors.Is(restoreErr, svn.ErrWCLocked) {
		t.Fatalf("restoreCheckedOutExternals(locked WC) = %v, want ErrWCLocked", restoreErr)
	}
	roDB, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roDB.Close() }()
	if externals, extErr := roDB.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after locked restore = (%+v, %v), want empty", externals, extErr)
	}
}

func TestRestoreExternalGuardsAgainstStaleOrDetachedNodes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	working := filepath.Join(t.TempDir(), "wc")
	db, err := wc.Create(ctx, working, wc.CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-1",
		RepositoryPath: "",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,file_external) VALUES (1,'tracked-fext',0,'',1,'lib/f',1,'normal','file',1)`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'retired-fext',0,'',1,'retired-fext',1,'normal','file')`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'normal-dir',0,'',1,'normal-dir',1,'normal','dir')`,
	} {
		if _, err = sqlDB.ExecContext(ctx, stmt); err != nil {
			_ = sqlDB.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	wdb, err := wc.Open(ctx, working, wc.Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wdb.Close() }()
	pending := []wc.External{
		{LocalPath: "tracked-fext", Kind: svn.NodeFile, RepositoryID: 1, Presence: wc.PresenceNormal, DefinitionReposPath: "lib/f"},
		{LocalPath: "detached-fext", Kind: svn.NodeFile, RepositoryID: 1, Presence: wc.PresenceNormal, DefinitionReposPath: "lib/f"},
		{LocalPath: "retired-fext", Kind: svn.NodeFile, RepositoryID: 1, Presence: wc.PresenceNormal, DefinitionReposPath: "lib/f"},
		{LocalPath: "normal-dir", Kind: svn.NodeDir, RepositoryID: 1, Presence: wc.PresenceNormal, DefinitionReposPath: "lib"},
		{LocalPath: "dropped-dext", Kind: svn.NodeDir, RepositoryID: 1, Presence: wc.PresenceNormal, DefinitionReposPath: "lib"},
	}
	if restoreErr := restorePendingExternalRemovals(ctx, wdb, pending, nil); restoreErr != nil {
		t.Fatalf("restorePendingExternalRemovals = %v, want nil", restoreErr)
	}
	got, err := wdb.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].LocalPath != "dropped-dext" || got[1].LocalPath != "tracked-fext" {
		t.Fatalf("restored externals = %+v, want only dropped-dext and tracked-fext", got)
	}
}
