package wc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAcquireLockScanFailureReleasesConnection(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO WC_LOCK (wc_id, local_dir_relpath, locked_levels) VALUES (?, '', 'invalid')`, db.wcID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AcquireLock(ctx, db.RootPath(), -1); err == nil || !strings.Contains(err.Error(), "scan working-copy lock") || errors.Unwrap(err) == nil {
		t.Fatalf("expected a wrapped lock scan error, got %v", err)
	}
	if inUse := db.sql.Stats().InUse; inUse != 0 {
		t.Fatalf("connections still in use after scan failure: %d", inUse)
	}
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM WC_LOCK`); err != nil {
		t.Fatal(err)
	}
	lock, err := db.AcquireLock(ctx, db.RootPath(), -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveLockCanceledKeepsCachedLock(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	const path = "trunk/file"
	if err := db.RecordLock(t.Context(), path, &svn.Lock{Token: "token"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := db.RemoveLock(ctx, path); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("expected unwrapped cancellation, got %v", err)
	}
	lock, err := db.readLock(t.Context(), db.repository.ID, path)
	if err != nil || lock == nil || lock.Token != "token" {
		t.Fatalf("cached lock after canceled removal: %v, %v", lock, err)
	}
}

func TestWithLockInvalidArguments(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	var none *Database
	if _, err := none.LockDirectory(t.Context(), "x", false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("LockDirectory without a database: %v", err)
	}
	if err := none.WithLock(t.Context(), "x", false, func() error { return nil }); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("WithLock without a database: %v", err)
	}
	if err := db.WithLock(t.Context(), db.RootPath(), false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("WithLock without an operation: %v", err)
	}
	if err := db.WithLock(nil, db.RootPath(), false, func() error { return nil }); !errors.Is(err, svn.ErrIncorrectParams) { //nolint:staticcheck // A nil context is the case under test.
		t.Errorf("WithLock without a context: %v", err)
	}
	if err := db.WithLock(t.Context(), db.RootPath(), false, func() error { return nil }); err != nil {
		t.Errorf("a call above left a lock behind: %v", err)
	}
}
