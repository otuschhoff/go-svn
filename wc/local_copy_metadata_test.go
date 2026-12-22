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

func TestCopyMetadataRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "dst")
	if err := db.Mkdir(ctx, filepath.Join(src, "child"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER fail_child AFTER INSERT ON NODES WHEN NEW.local_relpath='dst/child'
 BEGIN SELECT RAISE(FAIL, 'reject child'); END`); err != nil {
		t.Fatal(err)
	}
	err := db.Copy(ctx, src, dst)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `insert copied node "dst/child": `) {
		t.Fatalf("copy error: %v", err)
	}
	if db.sql.Stats().InUse != 0 {
		t.Fatal("copy retained the database connection")
	}
	for _, name := range []string{dst, filepath.Join(dst, "child")} {
		if _, err = db.Info(ctx, name); !errors.Is(err, svn.ErrWCPathNotFound) {
			t.Fatalf("metadata for %q after rollback: %v", name, err)
		}
	}
	// Files are copied before opening the metadata transaction.
	if err = os.RemoveAll(dst); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, "DROP TRIGGER fail_child"); err != nil {
		t.Fatal(err)
	}
	if err = db.Copy(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Info(ctx, filepath.Join(dst, "child")); err != nil {
		t.Fatal(err)
	}
}

func TestCopyMetadataCanceled(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	op := copyMetadata{src: db, dst: db, destinationRelpath: "dst"}
	if err := op.write(ctx, nil); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("begin canceled copy: %v", err)
	}
}
