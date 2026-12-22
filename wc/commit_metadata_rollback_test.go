package wc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFinalizeCommittedMetadataRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	sum, err := db.installPristineBytes(ctx, []byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, checksum)
		VALUES (?, 'f', 0, '', ?, 'trunk/f', 1, 'normal', 'file', ?)`, db.wcID, db.repository.ID, sum.Serialize()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, changelist, properties) VALUES (?, 'f', '', 'selected', X'2829')`, db.wcID); err != nil {
		t.Fatal(err)
	}
	if err = db.RecordLock(ctx, "trunk/f", &svn.Lock{Token: "token"}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `CREATE TRIGGER reject_unlock BEFORE DELETE ON LOCK BEGIN SELECT RAISE(ABORT, 'cannot unlock'); END`); err != nil {
		t.Fatal(err)
	}
	nodes := map[string]*commitNode{"f": {
		path: "f", status: &Status{PropertyStatus: StatusModified},
		info: &Info{Kind: svn.NodeFile, RepositoryPath: "trunk/f", Checksum: &sum, Changelist: "selected"},
	}}
	finalize := func(ctx context.Context) error {
		return db.finalizeCommittedMetadata(ctx, nodes, "trunk", map[string]string{"f": "token"}, &ra.CommitInfo{Revision: 2}, CommitOptions{KeepChangelists: true})
	}
	check := func(rev, queued, props, locks int) {
		t.Helper()
		var gotRev, gotQueued, gotProps, gotLocks int
		if scanErr := db.sql.QueryRowContext(ctx, `SELECT revision, (SELECT COUNT(*) FROM WORK_QUEUE), ACTUAL_NODE.properties IS NOT NULL, (SELECT COUNT(*) FROM LOCK)
			FROM NODES_BASE JOIN ACTUAL_NODE USING (wc_id, local_relpath) WHERE local_relpath='f' AND changelist='selected' AND checksum=?`, sum.Serialize()).Scan(&gotRev, &gotQueued, &gotProps, &gotLocks); scanErr != nil {
			t.Fatal(scanErr)
		}
		if gotRev != rev || gotQueued != queued || gotProps != props || gotLocks != locks {
			t.Fatalf("revision=%d queue=%d actual properties=%d locks=%d", gotRev, gotQueued, gotProps, gotLocks)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = finalize(canceled); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct cancellation: %v", err)
	}
	if err = finalize(ctx); err == nil || !strings.Contains(err.Error(), `remove committed lock for "f"`) || !strings.Contains(err.Error(), "cannot unlock") {
		t.Fatalf("unlock error: %v", err)
	}
	check(1, 0, 1, 1)
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER reject_unlock`); err != nil {
		t.Fatal(err)
	}
	if err = finalize(ctx); err != nil {
		t.Fatal(err)
	}
	check(2, 1, 0, 0)
}
