package wc

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestPristineLookupSentinels(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := db.Pristine(ctx, svn.EmptySHA1); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled lookup = %v, want unwrapped context.Canceled", err)
	}
	if _, err := db.optionalBase(t.Context(), svn.EmptySHA1); !errors.Is(err, sql.ErrNoRows) || errors.Unwrap(err) != nil {
		t.Fatalf("missing optional base = %v, want unwrapped sql.ErrNoRows", err)
	}
}

func TestSyncPristinesRollbackAndRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := Create(ctx, t.TempDir(), CreateOptions{
		RepositoryRoot: "file:///repo", RepositoryUUID: "uuid", StorePristine: new(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	const contents = "base\n"
	sum, err := db.installPristineBytes(ctx, []byte(contents))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(db.RootPath(), "file"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties, checksum, changed_revision)
		VALUES (?, 'file', 0, '', ?, 'file', 1, 'normal', 'file', X'2829', ?, 1)`, db.wcID, db.repository.ID, sum.Serialize()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO TEXTBASE_REFS VALUES (?, 'file', 0)`, db.wcID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `CREATE TRIGGER fail_eviction BEFORE UPDATE OF hydrated ON PRISTINE
		BEGIN SELECT RAISE(ABORT, 'eviction blocked'); END`); err != nil {
		t.Fatal(err)
	}
	err = db.syncPristines(ctx)
	if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), "eviction blocked") {
		t.Fatalf("eviction error = %v, want wrapped trigger failure", err)
	}
	if db.sql.Stats().InUse != 0 {
		t.Fatal("sync retained the working copy database connection")
	}
	var refs int
	if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM TEXTBASE_REFS`).Scan(&refs); err != nil || refs != 1 {
		t.Fatalf("references after rollback = %d, error = %v", refs, err)
	}
	path := db.pristinePath(sum)
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER fail_eviction`); err != nil {
		t.Fatal(err)
	}
	if err = db.syncPristines(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat evicted pristine: %v", err)
	}
	base, err := db.OpenPristine(ctx, sum)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, base)
	if data, readErr := io.ReadAll(base); readErr != nil || string(data) != contents {
		t.Fatalf("reconstructed base = %q, error = %v", data, readErr)
	}
}
