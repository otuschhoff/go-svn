package wc

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

type failingCopySession struct {
	ra.Session
	cancel context.CancelFunc
	err    error
}

func (s failingCopySession) GetFile(context.Context, string, svn.Revnum, io.Writer, bool) (svn.Revnum, svn.Props, error) {
	s.cancel()
	return svn.InvalidRevnum, nil, s.err
}

func TestCopyFromRepositoryRollback(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	repo := inmem.NewRepository("memory://foreign", "foreign")
	file := inmem.File([]byte("contents"))
	file.Props = svn.Props{svn.EntryUUID: []byte("foreign"), props.Mergeinfo: []byte("/src:1"), "custom": []byte("keep")}
	rev := repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"file": file})})
	session, err := repo.Open("memory://foreign")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	parent := filepath.Join(db.RootPath(), "parent")
	dst := filepath.Join(parent, "copy")
	var events []notify.Notify
	record := func(event notify.Notify) { events = append(events, event) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := errors.New("stop file transfer")
	err = db.CopyFromRepository(ctx, failingCopySession{session, cancel, stop}, dst, rev, true, record)
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil || len(events) != 0 {
		t.Fatalf("failed copy: %v, notifications: %v", err, events)
	}
	if _, err = db.Info(t.Context(), parent); !errors.Is(err, svn.ErrWCPathNotFound) {
		t.Fatalf("parent after rollback: %v", err)
	}
	var count int
	if err = db.sql.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM WORK_QUEUE").Scan(&count); err != nil || count != 0 {
		t.Fatalf("queued work after rollback: %d, %v", count, err)
	}
	if files, readErr := os.ReadDir(filepath.Join(db.RootPath(), ".svn", "tmp")); readErr != nil || len(files) != 0 {
		t.Fatalf("temporary files: %v, %v", files, readErr)
	}
	if err = db.CopyFromRepository(ctx, session, dst, rev, true, record); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled copy: %v", err)
	}
	if err = db.CopyFromRepository(t.Context(), session, dst, rev, true, record); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dst, "file")
	want := []notify.Notify{
		{Action: notify.ActionCommitAdded, Path: parent, Kind: svn.NodeDir},
		{Action: notify.ActionForeignCopyBegin, Path: session.URL()},
		{Action: notify.ActionCommitAdded, Path: dst, Kind: svn.NodeDir},
		{Action: notify.ActionCommitAdded, Path: child, Kind: svn.NodeFile},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("notifications: %+v, want %+v", events, want)
	}
	info, err := db.Info(t.Context(), child)
	if err != nil || info.Copied || info.OperationDepth != 3 || len(info.WorkingProperties) != 1 || string(info.WorkingProperties["custom"]) != "keep" {
		t.Fatalf("foreign copy: %+v, %v", info, err)
	}
	if got := string(testutil.ReadFile(t, child)); got != "contents" {
		t.Fatalf("copied file: %q", got)
	}
}

func TestCopyFromRepositoryRejectsInvalidChildren(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	repo := inmem.NewRepository(db.RepositoryRoot(), db.RepositoryUUID())
	session, err := repo.Open(db.RepositoryRoot() + "/src")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	dst := filepath.Join(db.RootPath(), "copy")
	for _, tc := range []struct {
		name string
		kind svn.NodeKind
		want svn.Code
	}{
		{"../escape", svn.NodeFile, svn.ErrBadFilename},
		{".SVN", svn.NodeDir, svn.ErrBadFilename},
		{"link", svn.NodeSymlink, svn.ErrNodeUnknownKind},
		{"unknown", svn.NodeUnknown, svn.ErrNodeUnknownKind},
		{"absent", svn.NodeNone, svn.ErrNodeUnknownKind},
	} {
		src := inmem.Directory(map[string]*inmem.Node{tc.name: {Kind: tc.kind}})
		rev := repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"src": src})})
		if err = db.CopyFromRepository(t.Context(), session, dst, rev, false, nil); !errors.Is(err, tc.want) {
			t.Errorf("child %q: %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestCheckCopyDestinationDiagnostics(t *testing.T) {
	t.Parallel()
	info := &Info{Kind: svn.NodeDir, Presence: PresenceExcluded}
	if err := checkCopyDestination("dst", nil, info); !errors.Is(err, svn.ErrWCObstructedUpdate) || err.Error() != "Path 'dst' exists, but is excluded" {
		t.Errorf("excluded destination: %v", err)
	}
	info.Presence = PresenceNormal
	if err := checkCopyDestination("dst", nil, info); !errors.Is(err, svn.ErrWCNotDirectory) || err.Error() != "Path 'dst' is not a directory" {
		t.Errorf("missing directory: %v", err)
	}
}

func TestAddMergeCopySavepoint(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(db.RootPath(), "copy")
	if err := os.Mkdir(dst, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	source := ConflictVersion{Root: db.RepositoryRoot(), UUID: db.RepositoryUUID(), Path: "src", Revision: 1, Kind: svn.NodeDir}
	if err := db.AddMergeCopy(ctx, dst, source, svn.Dirent{Kind: svn.NodeDir}, nil, nil); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dst, "file")
	if err := os.WriteFile(child, nil, workingFileMode); err != nil {
		t.Fatal(err)
	}
	source.Path, source.Kind = "src/file", svn.NodeFile
	entry := svn.Dirent{Kind: svn.NodeFile}
	// FAIL leaves the insert in place unless the savepoint rolls it back.
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER reject_copy AFTER INSERT ON NODES BEGIN SELECT RAISE(FAIL, 'reject copy'); END`); err != nil {
		t.Fatal(err)
	}
	err := db.AddMergeCopy(ctx, child, source, entry, nil, nil)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `insert copied node "copy/file": `) {
		t.Fatalf("insert error: %v", err)
	}
	if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER reject_copy; BEGIN IMMEDIATE; ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if err = db.AddMergeCopy(ctx, child, source, entry, nil, nil); err != nil {
		t.Fatal(err)
	}
	info, err := db.Info(ctx, child)
	if err != nil || !info.Copied || info.OperationDepth != 1 || info.CopyFromPath != source.Path || info.CopyFromRevision != source.Revision {
		t.Fatalf("merge copy: %+v, %v", info, err)
	}
}
