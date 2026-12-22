package wc

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

type stopLinkReporter struct {
	reportRecorder
	stop error
}

func (r *stopLinkReporter) LinkPath(context.Context, string, string, svn.Revnum, svn.Depth, bool, string) error {
	return r.stop
}

func TestCrawlLockedSwitchedFileTarget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, file_external)
		VALUES (?, 'f', 0, '', ?, 'branch/f', 7, 'normal', 'file', 1)`, db.wcID, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO LOCK (repos_id, repos_relpath, lock_token) VALUES (?, 'branch/f', 'token')`, db.repository.ID); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(db.RootPath(), "f")
	r := &reportRecorder{}
	if err := db.Crawl(ctx, file, svn.DepthEmpty, r); err != nil {
		t.Fatal(err)
	}
	want := []reportCall{
		{revision: 7, depth: svn.DepthInfinity},
		{revision: 7, depth: svn.DepthInfinity, url: db.RepositoryRoot() + "/branch/f", lockToken: "token"},
	}
	if !slices.Equal(r.calls, want) || !r.finished || r.aborted {
		t.Fatalf("file report = %+v", r)
	}
	stop := &stopLinkReporter{stop: errors.New("stop link")}
	err := db.Crawl(ctx, file, svn.DepthEmpty, stop)
	if !errors.Is(err, stop.stop) || errors.Unwrap(err) != nil || !stop.aborted || stop.finished || !slices.Equal(stop.calls, want[:1]) {
		t.Fatalf("failed link report = %+v, error = %v", stop, err)
	}
	if _, err = db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	r = &reportRecorder{}
	if err = db.Crawl(ctx, file, svn.DepthEmpty, r); !errors.Is(err, sql.ErrNoRows) || errors.Unwrap(err) != nil || !r.aborted || len(r.calls) != 0 {
		t.Fatalf("missing parent report = %+v, error = %v", r, err)
	}
}

func TestCrawlExcludedPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, presence, kind) VALUES
		(?, 'a', 0, '', 'excluded', 'dir'), (?, 'b', 0, '', 'server-excluded', 'file')`, db.wcID, db.wcID); err != nil {
		t.Fatal(err)
	}
	r := &reportRecorder{}
	if err := db.Crawl(ctx, db.RootPath(), svn.DepthInfinity, r); err != nil {
		t.Fatal(err)
	}
	if !r.finished || len(r.calls) != 2 || r.calls[1] != (reportCall{path: "a", depth: svn.DepthExclude}) || !slices.Equal(r.deleted, []string{"b"}) {
		t.Fatalf("excluded paths = %+v", r)
	}
	r = &reportRecorder{}
	if err := db.crawl(ctx, db.RootPath(), svn.DepthInfinity, r, &UpdateOptions{SetDepth: new(svn.DepthInfinity)}); err != nil {
		t.Fatal(err)
	}
	if !r.finished || len(r.calls) != 1 || !slices.Equal(r.deleted, []string{"a", "b"}) {
		t.Fatalf("changing depth = %+v", r)
	}
	r = &reportRecorder{}
	if err := db.Crawl(ctx, filepath.Join(db.RootPath(), "a"), svn.DepthUnknown, r); err != nil {
		t.Fatal(err)
	}
	if !r.finished || !slices.Equal(r.calls, []reportCall{{depth: svn.DepthInfinity}}) || !slices.Equal(r.deleted, []string{""}) {
		t.Fatalf("absent target = %+v", r)
	}
}

func TestCrawlReportFailures(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := &reportRecorder{}
	if err := db.Crawl(ctx, db.RootPath(), svn.DepthInfinity, r); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil || !r.aborted || r.finished {
		t.Fatalf("canceled report = %+v, error = %v", r, err)
	}
	if _, err := db.sql.ExecContext(t.Context(), `DROP TABLE LOCK`); err != nil {
		t.Fatal(err)
	}
	r = &reportRecorder{}
	err := db.Crawl(t.Context(), db.RootPath(), svn.DepthInfinity, r)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `list cached repository locks: `) || !r.aborted || r.finished || len(r.calls) != 0 {
		t.Fatalf("lock failure report = %+v, error = %v", r, err)
	}
	if db.sql.Stats().InUse != 0 {
		t.Fatal("crawl retained the database connection")
	}
}

func TestCrawlRestoresTextAndKeepsPropertyConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	file := filepath.Join(db.RootPath(), "f")
	sum, err := db.installPristineBytes(ctx, []byte("base"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `UPDATE NODES SET depth='infinity' WHERE local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, checksum)
		VALUES (?, 'f', 0, '', ?, 'trunk/f', 0, 'normal', 'file', ?)`, db.wcID, db.repository.ID, sum.Serialize()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, conflict_data)
		VALUES (?, 'f', '', ?)`, db.wcID, []byte(`(() ((text (f.r1 f.mine f.r2)) (prop (f.prej) (name))))`)); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".mine", ".prej"} {
		if err = os.WriteFile(file+suffix, []byte("marker"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var events []notify.Notify
	opts := &UpdateOptions{Notify: func(n notify.Notify) { events = append(events, n) }}
	r := &reportRecorder{}
	if err = db.crawl(ctx, db.RootPath(), svn.DepthInfinity, r, opts); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != notify.ActionRestore || events[0].Path != file || events[0].Kind != svn.NodeFile {
		t.Fatalf("restore events = %+v", events)
	}
	if !r.finished || len(r.calls) != 2 || !r.calls[0].startEmpty || r.calls[1].path != "f" {
		t.Fatalf("incomplete root report = %+v", r)
	}
	info, err := db.Info(ctx, file)
	if err != nil || info.Conflict == nil || info.Conflict.Text || !info.Conflict.Property || info.Conflict.PropertyPath != file+".prej" {
		t.Fatalf("restored info = %+v, error = %v", info, err)
	}
	if _, err = os.Stat(file + ".mine"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("text marker after restore: %v", err)
	}
	if string(testutil.ReadFile(t, file)) != "base" || string(testutil.ReadFile(t, file+".prej")) != "marker" {
		t.Fatal("wrong restored contents or property marker")
	}
}
