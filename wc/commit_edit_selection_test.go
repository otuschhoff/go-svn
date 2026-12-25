package wc

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

type commitMoveSession struct {
	ra.Session
	calls int
}

func (s *commitMoveSession) LatestRevision(context.Context) (svn.Revnum, error) {
	s.calls++
	return 7, nil
}

func TestCollectEditsPromotesOnlyEligibleMoveSources(t *testing.T) {
	t.Parallel()
	db := &Database{wcRoot: t.TempDir()}
	session := &commitMoveSession{}
	connect := func(context.Context) (ra.Session, error) { return session, nil }
	nodes := map[string]*commitNode{}
	for name, kind := range map[string]svn.NodeKind{"file": svn.NodeFile, "dir": svn.NodeDir} {
		dest := name + "-new"
		nodes[name] = &commitNode{path: name, info: &Info{
			Kind: kind, Schedule: ScheduleDelete, OperationDepth: 1, RepositoryPath: name,
			Revision: 2, MovedTo: filepath.Join(db.wcRoot, dest),
		}}
		nodes[dest] = &commitNode{path: dest, info: &Info{
			Kind: kind, RepositoryPath: dest, MovedFrom: filepath.Join(db.wcRoot, name),
			CopyFromPath: name, CopyFromRevision: 2,
		}}
	}
	base := &Info{Revision: 3}
	edits := map[string]*commitNode{}
	if err := db.collectEdits(t.Context(), connect, base, nodes, edits, nil); err != nil {
		t.Fatal(err)
	}
	if session.calls != 1 || len(edits) != len(nodes) || nodes["dir-new"].info.CopyFromRevision != 2 || nodes["file-new"].info.CopyFromRevision != 7 {
		t.Fatalf("latest calls = %d, directory = %d, file = %d", session.calls, nodes["dir-new"].info.CopyFromRevision, nodes["file-new"].info.CopyFromRevision)
	}
	delete(nodes, "dir-new")
	if err := db.collectEdits(t.Context(), connect, base, nodes, map[string]*commitNode{}, nil); !errors.Is(err, svn.ErrIllegalTarget) {
		t.Fatalf("missing move destination: %v", err)
	}
}

func TestCommitLocksShallowDeleteAndCancellation(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind)
		VALUES (?, 'dir/f', 0, 'dir', ?, 'trunk/dir/f', 1, 'normal', 'file')`, db.wcID, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordLock(ctx, "trunk/dir/f", &svn.Lock{Token: "child"}); err != nil {
		t.Fatal(err)
	}
	nodes := map[string]*commitNode{"dir": {status: &Status{NodeStatus: StatusDeleted}}}
	opts := CommitOptions{Depth: svn.DepthEmpty, KeepLocks: true}
	tokens, err := db.commitLocks(ctx, "trunk", []string{db.wcRoot}, nodes, opts, map[string]bool{"other": true})
	if err != nil || tokens["dir/f"] != "child" {
		t.Fatalf("shallow delete tokens: %v, %v", tokens, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.commitLocks(canceled, "trunk", nil, nil, opts, nil); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct cancellation: %v", err)
	}
}
