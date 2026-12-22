package wc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TestInsertWorkingCopyRootRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	handle, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, handle)
	if _, err = handle.ExecContext(ctx, schema31+`
		CREATE TRIGGER reject_root BEFORE INSERT ON NODES BEGIN
			SELECT RAISE(ABORT, 'reject root');
		END;`); err != nil {
		t.Fatal(err)
	}
	options := CreateOptions{RepositoryRoot: "file:///repo", RepositoryUUID: "uuid", StorePristine: new(false)}
	err = insertWorkingCopyRoot(ctx, handle, MaxFormat, options)
	if err == nil || !strings.Contains(err.Error(), "insert initial working copy node") || errors.Unwrap(err) == nil {
		t.Fatalf("root insertion error = %v, want wrapped node insertion failure", err)
	}
	if inUse := handle.Stats().InUse; inUse != 0 {
		t.Fatalf("connections in use after rollback = %d", inUse)
	}
	// Retrying the unique repository insert and schema upgrade requires both to have rolled back.
	if _, err = handle.ExecContext(ctx, "DROP TRIGGER reject_root"); err != nil {
		t.Fatal(err)
	}
	if err = insertWorkingCopyRoot(ctx, handle, MaxFormat, options); err != nil {
		t.Fatal(err)
	}
	var store bool
	if err = handle.QueryRowContext(ctx, "SELECT store_pristine FROM SETTINGS").Scan(&store); err != nil || store {
		t.Fatalf("store_pristine = %v, err = %v", store, err)
	}
}

func TestInsertWorkingCopyRootCanceled(t *testing.T) {
	t.Parallel()
	handle, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, handle)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = insertWorkingCopyRoot(ctx, handle, CurrentFormat, CreateOptions{})
	if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("begin transaction error = %v, want unwrapped context cancellation", err)
	}
}
