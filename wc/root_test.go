package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFindRootSearch(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	root := db.RootPath()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{file, filepath.Join(file, "child"), filepath.Join(root, "missing", "child")} {
		if got, err := FindRoot(t.Context(), target); err != nil || got != root {
			t.Errorf("FindRoot(%q) = %q, %v; want %q", target, got, err, root)
		}
	}
	_, err := FindRoot(t.Context(), filepath.Join(root, "invalid\x00"))
	// Windows rejects NUL in filepath.Abs, before os.Stat can return a PathError.
	if !errors.Is(err, syscall.EINVAL) || !strings.Contains(err.Error(), "working copy target") {
		t.Fatalf("FindRoot invalid path: %v", err)
	}
}

func TestRelocateRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	const destination = "file:///relocated"
	original, originalURL := db.repository, db.repositoryURL
	if _, err := db.sql.ExecContext(ctx, `
		INSERT INTO EXTERNALS (wc_id, local_relpath, parent_relpath, repos_id, presence, kind, def_local_relpath, def_repos_relpath)
			SELECT wc_id, 'ext', '', repos_id, 'normal', 'file', '', 'ext' FROM NODES;
		INSERT INTO LOCK (repos_id, repos_relpath, lock_token) SELECT id, 'trunk', 'token' FROM REPOSITORY;
		CREATE TEMP TRIGGER fail_relocation BEFORE UPDATE ON LOCK BEGIN SELECT RAISE(ABORT, 'locked'); END;`); err != nil {
		t.Fatal(err)
	}
	checkReferences := func(want int64) {
		t.Helper()
		var node, external, lock int64
		if err := db.sql.QueryRowContext(ctx, `SELECT NODES.repos_id, EXTERNALS.repos_id, LOCK.repos_id FROM NODES, EXTERNALS, LOCK`).Scan(&node, &external, &lock); err != nil {
			t.Fatal(err)
		}
		if node != want || external != want || lock != want {
			t.Fatalf("repository IDs = %d, %d, %d; want %d", node, external, lock, want)
		}
	}
	if err := db.Relocate(ctx, destination); errors.Unwrap(err) == nil || !strings.Contains(err.Error(), "relocate repository references") {
		t.Fatalf("Relocate with failing lock update: %v", err)
	}
	if db.sql.Stats().InUse != 0 {
		t.Fatal("failed relocation left the transaction open")
	}
	if db.repository != original || db.repositoryURL != originalURL {
		t.Fatal("failed relocation changed cached metadata")
	}
	checkReferences(original.ID)
	if _, err := db.sql.ExecContext(ctx, `DROP TRIGGER fail_relocation`); err != nil {
		t.Fatal(err)
	}
	if err := db.Relocate(ctx, destination+"/"); err != nil {
		t.Fatal(err)
	}
	if db.RepositoryRoot() != destination || db.repository.ID == original.ID {
		t.Fatalf("relocated repository = %+v", db.repository)
	}
	checkReferences(db.repository.ID)
}

func TestRelocateSentinels(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	const destination = "file:///other"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := db.Relocate(ctx, destination); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled relocation: %v", err)
	}
	if _, err := db.sql.ExecContext(t.Context(), `INSERT INTO REPOSITORY(root,uuid) VALUES(?, 'other')`, destination); err != nil {
		t.Fatal(err)
	}
	if err := db.Relocate(t.Context(), destination); !errors.Is(err, svn.ErrRAUUIDMismatch) || errors.Unwrap(err) != nil {
		t.Fatalf("relocation to a different repository: %v", err)
	}
}
