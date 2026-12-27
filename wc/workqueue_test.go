package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

func TestWorkItemReferenceGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		item *skel.Node
		want string
	}{
		{FileInstallWork("path", true, false, "source"), "(file-install path 1 1 1 0 source)"},
		{FileRemoveWork("path"), "(file-remove path)"},
		{DirectoryRemoveWork("path", false), "(dir-remove path)"},
		{DirectoryRemoveWork("path", true), "(dir-remove path 1 1)"},
		{FileMoveWork("source", "target"), "(file-move source target)"},
		{DirectoryInstallWork("path"), "(dir-install path)"},
		{SyncFileFlagsWork("path"), "(sync-file-flags path)"},
		{PropertyRejectInstallWork("path"), "(prej-install path)"},
		{RecordFileInfoWork("path"), "(record-fileinfo path)"},
		{PostUpgradeWork(), "(postupgrade)"},
	}
	for _, test := range tests {
		data, err := test.item.MarshalBinary()
		if err != nil || string(data) != test.want {
			t.Errorf("work item = %q, error = %v, want %q", data, err, test.want)
		}
	}
}

func TestWorkQueueReplayAndIdempotence(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	root := database.RootPath()
	if err := os.WriteFile(filepath.Join(root, "source"), []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	items := []*skel.Node{
		WorkItem(workDirInstall, "dir"),
		WorkItem(workFileMove, "source", "dir/moved"),
		WorkItem(workFileRemove, "missing"),
		DirectoryRemoveWork("dir", false),
		DirectoryRemoveWork("missing-dir", false),
		WorkItem(workDirRemove, "missing-dir", "1"),
		WorkItem(workPostUpgrade),
	}
	for _, item := range items {
		if _, err := database.Enqueue(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.RunWorkQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if contents := testutil.ReadFile(t, filepath.Join(root, "dir", "moved")); string(contents) != "source" {
		t.Fatalf("moved = %q", contents)
	}
	if err := database.RunWorkQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := database.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestWorkQueueDirectoryRemoveFailureRetained(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.Enqueue(t.Context(), DirectoryRemoveWork("invalid\x00name", false)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.RunWorkQueue(t.Context()); !errors.Is(err, svn.ErrWCBadAdmLog) {
			t.Fatalf("RunWorkQueue error = %v", err)
		}
	}
}

func TestWorkQueueFailureRetained(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	if _, err := database.Enqueue(t.Context(), WorkItem("unknown-operation")); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(t.Context()); !errors.Is(err, svn.ErrWCBadAdmLog) {
		t.Fatalf("RunWorkQueue error = %v", err)
	}
	var count int
	if err := database.sql.QueryRow(`SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("queued count = %d, error = %v", count, err)
	}
}

func TestWorkQueueFileError(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	if _, err := database.Enqueue(t.Context(), RecordFileInfoWork("missing")); err != nil {
		t.Fatal(err)
	}
	err := database.RunWorkQueue(t.Context())
	if !errors.Is(err, svn.ErrWCBadAdmLog) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RunWorkQueue error = %v, want bad admin log and missing file", err)
	}
}

func TestWorkQueueMalformedSkeleton(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	if _, err := database.sql.ExecContext(t.Context(), `INSERT INTO WORK_QUEUE (work) VALUES (?)`, []byte("(")); err != nil {
		t.Fatal(err)
	}
	err := database.RunWorkQueue(t.Context())
	if code, _ := svn.ErrorCode(err); code != svn.ErrWCBadAdmLog || !errors.Is(err, svn.ErrFSMalformedSkel) {
		t.Fatalf("RunWorkQueue error = %v, want bad admin log wrapping malformed skeleton", err)
	}
}

func TestWorkQueueCrashResumeAfterReopen(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	root := database.RootPath()
	bundle := skel.NewList(DirectoryInstallWork("directory"), FileRemoveWork("already-missing"))
	if _, err := database.Enqueue(t.Context(), bundle); err != nil {
		t.Fatal(err)
	}
	if err := database.runWorkItem(t.Context(), DirectoryInstallWork("directory")); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err := Open(t.Context(), root, Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	if err := database.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if stat, err := os.Stat(filepath.Join(root, "directory")); err != nil || !stat.IsDir() {
		t.Fatalf("resumed directory: %v, error = %v", stat, err)
	}
	var count int
	if err := database.sql.QueryRow(`SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("queued count = %d, error = %v", count, err)
	}
}

func createTestWorkingCopy(t *testing.T) *Database {
	t.Helper()
	database, err := Create(t.Context(), filepath.Join(t.TempDir(), "wc"), CreateOptions{
		RepositoryRoot: "file:///tmp/repository", RepositoryUUID: "00000000-0000-0000-0000-000000000001",
		RepositoryPath: "trunk", Revision: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return database
}

func TestResolveWorkPathRejectsSymlinkAncestor(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "victim"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(database.RootPath(), "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := database.resolveWorkPath("link/victim"); err == nil {
		t.Fatal("symlink ancestor accepted")
	}
	if _, err := database.Enqueue(t.Context(), DirectoryRemoveWork("link/victim", true)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(t.Context()); err == nil {
		t.Fatal("unsafe work item succeeded")
	}
	if contents := testutil.ReadFile(t, filepath.Join(outside, "victim")); string(contents) != "outside" {
		t.Fatalf("outside file=%q", contents)
	}
}

func TestWorkQueueRejectsMalformedAndEscapingItems(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)

	if _, err := database.Enqueue(ctx, nil); err == nil {
		t.Fatal("Enqueue(nil) succeeded")
	}

	// Malformed 0-arg sync-file-flags and prej-install must return errors, not panic.
	for _, op := range []string{workSyncFlags, workPrejInstall} {
		if err := database.runWorkItem(ctx, WorkItem(op)); err == nil {
			t.Errorf("0-arg %s succeeded", op)
		}
	}

	// Escaping file-remove and dir-install must fail and never create .invalid-work-item.
	if err := database.runWorkItem(ctx, FileRemoveWork("../escape")); err == nil {
		t.Error("escaping file-remove succeeded")
	}
	if err := database.runWorkItem(ctx, DirectoryInstallWork("../escape")); err == nil {
		t.Error("escaping dir-install succeeded")
	}
	if _, err := os.Stat(filepath.Join(database.RootPath(), ".invalid-work-item")); !os.IsNotExist(err) {
		t.Fatalf(".invalid-work-item unexpectedly created: %v", err)
	}

	// Deeply nested skel list must fail with depth guard instead of stack overflow.
	nested := WorkItem(workPostUpgrade)
	for range maxWorkItemDepth + 2 {
		nested = skel.NewList(nested)
	}
	if err := database.runWorkItem(ctx, nested); err == nil {
		t.Error("overly nested work item succeeded")
	}
}

func TestWorkQueueRemoveUnderFileBlockedAncestorAndSymlink(t *testing.T) {
	t.Parallel()
	database := createTestWorkingCopy(t)
	defer testutil.Close(t, database)
	ctx := t.Context()

	// A regular file occupying "e" blocks "e/vendor/fext.txt" and "e/vendor":
	// replaying file-remove and non-recursive dir-remove must treat them as
	// already absent, drain WORK_QUEUE, and preserve regular file "e".
	fileE := filepath.Join(database.RootPath(), "e")
	if err := os.WriteFile(fileE, []byte("regular file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, FileRemoveWork("e/vendor/fext.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("e/vendor", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("e", false)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(file-blocked ancestor) = %v, want nil", err)
	}
	if got := string(testutil.ReadFile(t, fileE)); got != "regular file\n" {
		t.Fatalf("regular file e = %q, want preserved", got)
	}
	var queued int
	if err := database.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("WORK_QUEUE count after replay = (%d, %v), want (0, nil)", queued, err)
	}

	// Non-empty directory must stay intact on non-recursive dir-remove.
	nonEmpty := filepath.Join(database.RootPath(), "nonempty")
	if err := os.MkdirAll(nonEmpty, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("nonempty", false)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(non-empty dir-remove) = %v, want nil", err)
	}
	if got := string(testutil.ReadFile(t, filepath.Join(nonEmpty, "keep.txt"))); got != "keep\n" {
		t.Fatalf("nonempty/keep.txt = %q, want preserved", got)
	}

	// A directory that became a normal versioned node (e.g. via Add or Revert
	// before cleanup replays a queued non-recursive dir-remove) must be preserved.
	versionedDir := filepath.Join(database.RootPath(), "readded")
	if err := os.MkdirAll(versionedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'readded',1,'','normal','dir')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("readded", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("./readded", false)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(normal versioned dir-remove) = %v, want nil", err)
	}
	if stat, statErr := os.Stat(versionedDir); statErr != nil || !stat.IsDir() {
		t.Fatalf("normal versioned dir readded = (%v, %v), want preserved", stat, statErr)
	}

	// A locally re-added working-layer file (op_depth>0) obstructed by an empty
	// directory must also be preserved by a stale non-recursive dir-remove so
	// cleanup does not silently turn the obstruction into a missing file.
	readdedFileDir := filepath.Join(database.RootPath(), "readded-file")
	if err := os.MkdirAll(readdedFileDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES (1,'readded-file',1,'','normal','file')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("readded-file", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("./readded-file", false)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(working-layer file dir-remove) = %v, want nil", err)
	}
	if stat, statErr := os.Stat(readdedFileDir); statErr != nil || !stat.IsDir() {
		t.Fatalf("obstructing empty dir at working-layer file = (%v, %v), want preserved", stat, statErr)
	}

	// By contrast, an incoming base-layer directory-to-file replacement
	// (op_depth=0, kind='file') must still allow non-recursive dir-remove to
	// clear the old empty directory before file-install runs.
	baseReplacedDir := filepath.Join(database.RootPath(), "base-file-replace")
	if err := os.MkdirAll(baseReplacedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'base-file-replace',0,'',1,'base-file-replace',2,'normal','file')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, DirectoryRemoveWork("base-file-replace", false)); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(base-layer dir-to-file replace) = %v, want nil", err)
	}
	if _, statErr := os.Stat(baseReplacedDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("base-file-replace dir still exists after base dir-to-file replacement: %v", statErr)
	}

	// A stale queued file-remove must protect normal or incomplete working-layer
	// nodes (op_depth>0, e.g. locally added replacement files) even under
	// non-canonical spellings, while still removing base-layer (op_depth=0)
	// files, unversioned files, and .svn/tmp temp files.
	for _, tc := range []struct {
		name, rel, presence, content string
		opDepth                      int
		insertNode                   bool
		wantPreserved                bool
	}{
		{name: "working_normal_file", rel: "added-normal.txt", opDepth: 1, presence: "normal", content: "new add\n", insertNode: true, wantPreserved: true},
		{name: "working_incomplete_file", rel: "added-incomplete.txt", opDepth: 1, presence: "incomplete", content: "partial add\n", insertNode: true, wantPreserved: true},
		{name: "base_layer_file", rel: "base-replaced.txt", opDepth: 0, presence: "normal", content: "old base\n", insertNode: true, wantPreserved: false},
		{name: "unversioned_file", rel: "unversioned.txt", content: "drop me\n", insertNode: false, wantPreserved: false},
	} {
		full := filepath.Join(database.RootPath(), tc.rel)
		if err := os.WriteFile(full, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.insertNode {
			if _, err := database.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,?,?,?,1,?,1,?,'file')`,
				tc.rel, tc.opDepth, "", tc.rel, tc.presence); err != nil {
				t.Fatalf("%s insert: %v", tc.name, err)
			}
		}
		if _, err := database.Enqueue(ctx, FileRemoveWork(tc.rel)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Enqueue(ctx, FileRemoveWork("./"+tc.rel)); err != nil {
			t.Fatal(err)
		}
		if err := database.RunWorkQueue(ctx); err != nil {
			t.Fatalf("RunWorkQueue(%s) = %v, want nil", tc.name, err)
		}
		_, statErr := os.Stat(full)
		if tc.wantPreserved {
			if statErr != nil || string(testutil.ReadFile(t, full)) != tc.content {
				t.Fatalf("%s was unexpectedly removed or altered (err=%v)", tc.name, statErr)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s still exists after file-remove replay: %v", tc.name, statErr)
		}
	}
	tmpFile := filepath.Join(database.RootPath(), adminDirName, adminTmpDirName, "cleanup.tmp")
	if err := os.MkdirAll(filepath.Dir(tmpFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpFile, []byte("tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, FileRemoveWork(".svn/tmp/cleanup.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(.svn/tmp/cleanup.tmp) = %v, want nil", err)
	}
	if _, statErr := os.Stat(tmpFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf(".svn/tmp/cleanup.tmp still exists after replay: %v", statErr)
	}

	// An empty directory replacing a detached file must NOT be deleted by a
	// stale queued file-remove (matching Apache svn_io_remove_file2).
	replacedByDir := filepath.Join(database.RootPath(), "replaced-by-dir")
	if err := os.Mkdir(replacedByDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Enqueue(ctx, FileRemoveWork("replaced-by-dir")); err != nil {
		t.Fatal(err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(file-remove on empty dir) = %v, want nil", err)
	}
	if stat, statErr := os.Lstat(replacedByDir); statErr != nil || !stat.IsDir() {
		t.Fatalf("empty dir replacement at replaced-by-dir = (%v, %v), want preserved", stat, statErr)
	}

	// Queued file-remove and non-recursive dir-remove must respect ancestor
	// working-copy boundaries (including replacement WCs rooted above an old
	// defining directory) and never delete files or directories owned by another WC.
	nestedRoot := filepath.Join(database.RootPath(), "nested")
	nestedWC, err := Create(ctx, nestedRoot, CreateOptions{
		RepositoryRoot: "file:///other-repo",
		RepositoryUUID: "uuid-nested",
		RepositoryPath: "nested",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, nestedWC)
	nestedDir := filepath.Join(nestedRoot, "b", "sub")
	nestedEmpty := filepath.Join(nestedRoot, "b", "empty")
	if err = os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(nestedEmpty, 0o750); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(nestedDir, "keep.txt")
	if err = os.WriteFile(nestedFile, []byte("nested-wc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, item := range []*skel.Node{
		FileRemoveWork("nested/b/sub/keep.txt"),
		DirectoryRemoveWork("nested/b/empty", false),
		DirectoryRemoveWork("nested", false),
	} {
		if _, err = database.Enqueue(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err = database.RunWorkQueue(ctx); err != nil {
		t.Fatalf("RunWorkQueue(nested WC boundary) = %v, want nil", err)
	}
	if got := string(testutil.ReadFile(t, nestedFile)); got != "nested-wc\n" {
		t.Fatalf("nested WC file = %q, want preserved", got)
	}
	if stat, statErr := os.Stat(nestedEmpty); statErr != nil || !stat.IsDir() {
		t.Fatalf("nested WC empty dir = (%v, %v), want preserved", stat, statErr)
	}

	// Symlink traversal must still be rejected during file-remove replay.
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(database.RootPath(), "link")); err == nil {
		if _, err = database.Enqueue(ctx, FileRemoveWork("link/victim.txt")); err != nil {
			t.Fatal(err)
		}
		if err = database.RunWorkQueue(ctx); err == nil {
			t.Fatal("RunWorkQueue(file-remove through symlink) = nil, want error")
		}
		if got := string(testutil.ReadFile(t, victim)); got != "keep\n" {
			t.Fatalf("symlink victim = %q, want preserved", got)
		}
	}
}

func TestWorkQueueConcurrentHandlesSerializeReplay(t *testing.T) {
	t.Parallel()
	const moveCount = 16

	t.Run("two_RunWorkQueue_handles", func(t *testing.T) {
		t.Parallel()
		db1 := createTestWorkingCopy(t)
		defer testutil.Close(t, db1)
		ctx := t.Context()

		db2, err := Open(ctx, db1.RootPath(), Options{Writable: true})
		if err != nil {
			t.Fatal(err)
		}
		defer testutil.Close(t, db2)

		// FileMoveWork fails if executed twice because the source disappears
		// on the first move, directly exposing any concurrent prefetch race.
		for i := range moveCount {
			src := fmt.Sprintf("src-%d.txt", i)
			dst := fmt.Sprintf("dst-%d.txt", i)
			if err = os.WriteFile(filepath.Join(db1.RootPath(), src), []byte(dst), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err = db1.Enqueue(ctx, FileMoveWork(src, dst)); err != nil {
				t.Fatal(err)
			}
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		for _, handle := range []*Database{db1, db2} {
			go func(h *Database) {
				<-start
				errs <- h.RunWorkQueue(ctx)
			}(handle)
		}
		close(start)
		for range 2 {
			if runErr := <-errs; runErr != nil {
				t.Fatalf("concurrent RunWorkQueue error = %v, want nil", runErr)
			}
		}
		for i := range moveCount {
			dst := fmt.Sprintf("dst-%d.txt", i)
			if got := string(testutil.ReadFile(t, filepath.Join(db1.RootPath(), dst))); got != dst {
				t.Fatalf("%s = %q, want %q", dst, got, dst)
			}
		}
		var queued int
		if err = db1.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after concurrent replay = (%d, %v), want (0, nil)", queued, err)
		}
	})

	t.Run("runWorkEntries_vs_RunWorkQueue", func(t *testing.T) {
		t.Parallel()
		db1 := createTestWorkingCopy(t)
		defer testutil.Close(t, db1)
		ctx := t.Context()

		db2, err := Open(ctx, db1.RootPath(), Options{Writable: true})
		if err != nil {
			t.Fatal(err)
		}
		defer testutil.Close(t, db2)

		ids := make([]int64, 0, moveCount)
		for i := range moveCount {
			src := fmt.Sprintf("scoped-src-%d.txt", i)
			dst := fmt.Sprintf("scoped-dst-%d.txt", i)
			if err = os.WriteFile(filepath.Join(db1.RootPath(), src), []byte(dst), 0o600); err != nil {
				t.Fatal(err)
			}
			id, enqErr := db1.Enqueue(ctx, FileMoveWork(src, dst))
			if enqErr != nil {
				t.Fatal(enqErr)
			}
			ids = append(ids, id)
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() {
			<-start
			errs <- db1.runWorkEntries(ctx, ids)
		}()
		go func() {
			<-start
			errs <- db2.RunWorkQueue(ctx)
		}()
		close(start)
		for range 2 {
			if runErr := <-errs; runErr != nil {
				t.Fatalf("concurrent runWorkEntries/RunWorkQueue error = %v, want nil", runErr)
			}
		}
		for i := range moveCount {
			dst := fmt.Sprintf("scoped-dst-%d.txt", i)
			if got := string(testutil.ReadFile(t, filepath.Join(db1.RootPath(), dst))); got != dst {
				t.Fatalf("%s = %q, want %q", dst, got, dst)
			}
		}
	})

	t.Run("explicit_negative_id_not_dropped_by_write_lock", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		src := filepath.Join(db.RootPath(), "neg-src.txt")
		dst := filepath.Join(db.RootPath(), "neg-dst.txt")
		if err := os.WriteFile(src, []byte("negative-id\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := FileMoveWork("neg-src.txt", "neg-dst.txt").MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.sql.ExecContext(ctx, `INSERT INTO WORK_QUEUE (id, work) VALUES (-1, ?)`, data); err != nil {
			t.Fatal(err)
		}
		if err = db.RunWorkQueue(ctx); err != nil {
			t.Fatalf("RunWorkQueue(id=-1) = %v, want nil", err)
		}
		if got := string(testutil.ReadFile(t, dst)); got != "negative-id\n" {
			t.Fatalf("neg-dst.txt = %q, want negative-id", got)
		}
	})

	t.Run("same_handle_two_RunWorkQueue_goroutines", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		for i := range moveCount {
			src := fmt.Sprintf("same-src-%d.txt", i)
			dst := fmt.Sprintf("same-dst-%d.txt", i)
			if err := os.WriteFile(filepath.Join(db.RootPath(), src), []byte(dst), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Enqueue(ctx, FileMoveWork(src, dst)); err != nil {
				t.Fatal(err)
			}
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				errs <- db.RunWorkQueue(ctx)
			}()
		}
		close(start)
		for range 2 {
			if runErr := <-errs; runErr != nil {
				t.Fatalf("same-handle concurrent RunWorkQueue error = %v, want nil", runErr)
			}
		}
		for i := range moveCount {
			dst := fmt.Sprintf("same-dst-%d.txt", i)
			if got := string(testutil.ReadFile(t, filepath.Join(db.RootPath(), dst))); got != dst {
				t.Fatalf("%s = %q, want %q", dst, got, dst)
			}
		}
	})

	t.Run("same_handle_runWorkEntries_vs_RunWorkQueue", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		ids := make([]int64, 0, moveCount)
		for i := range moveCount {
			src := fmt.Sprintf("same-scoped-src-%d.txt", i)
			dst := fmt.Sprintf("same-scoped-dst-%d.txt", i)
			if err := os.WriteFile(filepath.Join(db.RootPath(), src), []byte(dst), 0o600); err != nil {
				t.Fatal(err)
			}
			id, err := db.Enqueue(ctx, FileMoveWork(src, dst))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() {
			<-start
			errs <- db.runWorkEntries(ctx, ids)
		}()
		go func() {
			<-start
			errs <- db.RunWorkQueue(ctx)
		}()
		close(start)
		for range 2 {
			if runErr := <-errs; runErr != nil {
				t.Fatalf("same-handle concurrent runWorkEntries/RunWorkQueue error = %v, want nil", runErr)
			}
		}
		for i := range moveCount {
			dst := fmt.Sprintf("same-scoped-dst-%d.txt", i)
			if got := string(testutil.ReadFile(t, filepath.Join(db.RootPath(), dst))); got != dst {
				t.Fatalf("%s = %q, want %q", dst, got, dst)
			}
		}
	})

	t.Run("same_handle_enqueue_preserved_when_first_item_fails", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if _, err := db.Enqueue(ctx, DirectoryRemoveWork("invalid\x00name", false)); err != nil {
			t.Fatal(err)
		}
		const extra = 8
		start := make(chan struct{})
		enqIDs := make(chan int64, extra)
		enqErrs := make(chan error, extra)
		runDone := make(chan error, 1)
		go func() {
			<-start
			runDone <- db.RunWorkQueue(ctx)
		}()
		for i := range extra {
			go func(idx int) {
				<-start
				id, err := db.Enqueue(ctx, FileRemoveWork(fmt.Sprintf("extra-%d.txt", idx)))
				enqIDs <- id
				enqErrs <- err
			}(i)
		}
		close(start)
		if runErr := <-runDone; runErr == nil {
			t.Fatal("RunWorkQueue(missing source) = nil, want error")
		}
		ids := make([]int64, 0, extra)
		for range extra {
			if err := <-enqErrs; err != nil {
				t.Fatalf("concurrent Enqueue error = %v", err)
			}
			ids = append(ids, <-enqIDs)
		}
		for _, id := range ids {
			var count int
			if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE WHERE id = ?`, id).Scan(&count); err != nil || count != 1 {
				t.Fatalf("concurrently enqueued work item %d lost after failed replay (count=%d, err=%v)", id, count, err)
			}
		}
	})

	t.Run("same_handle_replay_waits_for_beginImmediate_rollback", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		target := filepath.Join(db.RootPath(), "tx-target.txt")
		if err := os.WriteFile(target, []byte("remove-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Enqueue(ctx, FileRemoveWork("tx-target.txt")); err != nil {
			t.Fatal(err)
		}
		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		replayStarted := make(chan struct{})
		replayDone := make(chan error, 1)
		go func() {
			close(replayStarted)
			replayDone <- db.RunWorkQueue(ctx)
		}()
		<-replayStarted
		// Give RunWorkQueue a moment to block on txMu before rolling back.
		time.Sleep(25 * time.Millisecond)
		select {
		case err := <-replayDone:
			db.rollbackImmediate(ctx)
			t.Fatalf("RunWorkQueue completed while BEGIN IMMEDIATE was active: %v", err)
		default:
		}
		db.rollbackImmediate(ctx)
		if err := <-replayDone; err != nil {
			t.Fatalf("RunWorkQueue after rollback = %v, want nil", err)
		}
		if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("tx-target.txt still exists after replay: %v", statErr)
		}
		var queued int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 0 {
			t.Fatalf("WORK_QUEUE count after replay = (%d, %v), want (0, nil)", queued, err)
		}
	})

	t.Run("same_handle_enqueue_waits_for_beginImmediate_rollback", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		enqStarted := make(chan struct{})
		enqID := make(chan int64, 1)
		enqErr := make(chan error, 1)
		go func() {
			close(enqStarted)
			id, err := db.Enqueue(ctx, FileRemoveWork("after-rollback.txt"))
			enqID <- id
			enqErr <- err
		}()
		<-enqStarted
		time.Sleep(25 * time.Millisecond)
		select {
		case err := <-enqErr:
			db.rollbackImmediate(ctx)
			t.Fatalf("Enqueue completed inside another goroutine's BEGIN IMMEDIATE: %v", err)
		default:
		}
		db.rollbackImmediate(ctx)
		if err := <-enqErr; err != nil {
			t.Fatalf("Enqueue after rollback = %v, want nil", err)
		}
		id := <-enqID
		var count int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE WHERE id = ?`, id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("enqueued work item %d lost after rollback (count=%d, err=%v)", id, count, err)
		}
	})

	t.Run("same_handle_txGate_honors_context_cancellation", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		defer db.rollbackImmediate(ctx)

		timeoutCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		if err := db.RunWorkQueue(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunWorkQueue(blocked on txGate with timeout) = %v, want DeadlineExceeded", err)
		}
		timeoutCtx2, cancel2 := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel2()
		if _, err := db.Enqueue(timeoutCtx2, FileRemoveWork("never.txt")); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Enqueue(blocked on txGate with timeout) = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("same_handle_deleteNodes_serialized_with_RunWorkQueue", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
			t.Fatal(err)
		}
		for i := range moveCount {
			name := fmt.Sprintf("del-%d.txt", i)
			if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,?,0,'',1,?,1,'normal','file')`, name, name); err != nil {
				t.Fatal(err)
			}
			src := fmt.Sprintf("wq-src-%d.txt", i)
			dst := fmt.Sprintf("wq-dst-%d.txt", i)
			if err := os.WriteFile(filepath.Join(db.RootPath(), src), []byte(dst), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Enqueue(ctx, FileMoveWork(src, dst)); err != nil {
				t.Fatal(err)
			}
		}

		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() {
			<-start
			for i := range moveCount {
				if _, err := db.deleteNodes(ctx, fmt.Sprintf("del-%d.txt", i), false, true); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
		go func() {
			<-start
			errs <- db.RunWorkQueue(ctx)
		}()
		close(start)
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("concurrent deleteNodes/RunWorkQueue error = %v, want nil", err)
			}
		}
	})

	t.Run("same_handle_verifyNoWork_waits_for_beginImmediate_rollback", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.enqueueInTx(ctx, FileRemoveWork("active-uncommitted.txt")); err != nil {
			db.rollbackImmediate(ctx)
			t.Fatal(err)
		}
		verifyStarted := make(chan struct{})
		verifyErr := make(chan error, 1)
		go func() {
			close(verifyStarted)
			verifyErr <- db.VerifyNoWork(ctx)
		}()
		<-verifyStarted
		time.Sleep(25 * time.Millisecond)
		select {
		case err := <-verifyErr:
			db.rollbackImmediate(ctx)
			t.Fatalf("VerifyNoWork saw uncommitted work while BEGIN IMMEDIATE was active: %v", err)
		default:
		}
		db.rollbackImmediate(ctx)
		if err := <-verifyErr; err != nil {
			t.Fatalf("VerifyNoWork after rollback = %v, want nil", err)
		}
	})

	t.Run("same_handle_Add_waits_for_beginImmediate_rollback", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		added := filepath.Join(db.RootPath(), "added.txt")
		if err := os.WriteFile(added, []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		addErr := make(chan error, 1)
		go func() {
			close(started)
			addErr <- db.Add(ctx, added, AddOptions{})
		}()
		<-started
		time.Sleep(25 * time.Millisecond)
		select {
		case err := <-addErr:
			db.rollbackImmediate(ctx)
			t.Fatalf("Add joined active BEGIN IMMEDIATE transaction: %v", err)
		default:
		}
		db.rollbackImmediate(ctx)
		if err := <-addErr; err != nil {
			t.Fatalf("Add after rollback = %v, want nil", err)
		}
		if info, err := db.Info(ctx, added); err != nil || info.Schedule != ScheduleAdd {
			t.Fatalf("added.txt Info after rollback = (%+v, %v), want ScheduleAdd", info, err)
		}
	})

	t.Run("same_handle_Copy_parents_waits_for_beginImmediate_rollback", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		src := filepath.Join(db.RootPath(), "src.txt")
		if err := os.WriteFile(src, []byte("src\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'src.txt',0,'',1,'trunk/src.txt',1,'normal','file')`); err != nil {
			t.Fatal(err)
		}
		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(db.RootPath(), "newparent", "copied.txt")
		started := make(chan struct{})
		copyErr := make(chan error, 1)
		go func() {
			close(started)
			copyErr <- db.CopyWithParents(ctx, src, dst, true, nil)
		}()
		<-started
		time.Sleep(25 * time.Millisecond)
		select {
		case err := <-copyErr:
			db.rollbackImmediate(ctx)
			t.Fatalf("Copy(parents=true) joined active BEGIN IMMEDIATE transaction: %v", err)
		default:
		}
		db.rollbackImmediate(ctx)
		if err := <-copyErr; err != nil {
			t.Fatalf("Copy(parents=true) after rollback = %v, want nil", err)
		}
		if info, err := db.Info(ctx, filepath.Dir(dst)); err != nil || info.Schedule != ScheduleAdd {
			t.Fatalf("newparent Info after rollback = (%+v, %v), want ScheduleAdd", info, err)
		}
		if info, err := db.Info(ctx, dst); err != nil || info.Schedule != ScheduleAdd {
			t.Fatalf("copied.txt Info after rollback = (%+v, %v), want ScheduleAdd", info, err)
		}
	})

	t.Run("same_handle_Mkdir_waits_for_txGate_and_leaves_no_dir_on_committed_work", func(t *testing.T) {
		t.Parallel()
		db := createTestWorkingCopy(t)
		defer testutil.Close(t, db)
		ctx := t.Context()

		if err := db.beginImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.enqueueInTx(ctx, FileRemoveWork("pending.txt")); err != nil {
			db.rollbackImmediate(ctx)
			t.Fatal(err)
		}
		newDir := filepath.Join(db.RootPath(), "never-created", "child")
		started := make(chan struct{})
		mkdirErr := make(chan error, 1)
		go func() {
			close(started)
			mkdirErr <- db.Mkdir(ctx, newDir, true)
		}()
		<-started
		time.Sleep(25 * time.Millisecond)
		if _, statErr := os.Stat(filepath.Dir(newDir)); !errors.Is(statErr, os.ErrNotExist) {
			db.rollbackImmediate(ctx)
			t.Fatalf("Mkdir created directory while BEGIN IMMEDIATE held txGate: %v", statErr)
		}
		if err := db.commitImmediate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-mkdirErr; !errors.Is(err, svn.ErrWCCleanupRequired) {
			t.Fatalf("Mkdir after committed work = %v, want ErrWCCleanupRequired", err)
		}
		if _, statErr := os.Stat(filepath.Dir(newDir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Mkdir left unversioned directory behind after ErrWCCleanupRequired: %v", statErr)
		}
	})
}

func TestAddAndCommitRejectNonEmptyWorkQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Nil and zero-value Database handles must return ErrIncorrectParams
	// without panicking.
	var nilDB *Database
	if err := nilDB.VerifyNoWork(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("(*Database)(nil).VerifyNoWork = %v, want ErrIncorrectParams", err)
	}
	if err := (&Database{}).Add(ctx, "anything", AddOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("(&Database{}).Add = %v, want ErrIncorrectParams", err)
	}

	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)

	if _, err := db.sql.ExecContext(ctx, `UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(db.RootPath(), "new.txt")
	if err := os.WriteFile(newFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Enqueue(ctx, FileRemoveWork("missing-stale.txt")); err != nil {
		t.Fatal(err)
	}

	// Matching Apache svn 1.15.0 (E155037 / verify_no_work): Add, Mkdir, and
	// Commit must refuse to run while WORK_QUEUE has pending items from an
	// interrupted operation — without leaving newly created directories behind.
	if err := db.Add(ctx, newFile, AddOptions{}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Add(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	newDir := filepath.Join(db.RootPath(), "created-dir")
	if err := db.Mkdir(ctx, newDir, false); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Mkdir(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	if _, statErr := os.Lstat(newDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Mkdir created %s on disk despite pending WORK_QUEUE: %v", newDir, statErr)
	}
	nestedDir := filepath.Join(db.RootPath(), "p1", "p2")
	if err := db.Mkdir(ctx, nestedDir, true); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Mkdir --parents(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	if _, statErr := os.Lstat(filepath.Join(db.RootPath(), "p1")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Mkdir --parents created p1 on disk despite pending WORK_QUEUE: %v", statErr)
	}
	if _, err := db.CommitTargetsWith(ctx, func(context.Context) (ra.Session, error) {
		t.Fatal("commit connector must not be called while WORK_QUEUE is non-empty")
		return nil, nil
	}, []string{db.RootPath()}, CommitOptions{}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("CommitTargetsWith(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	mergeCopySrc := ConflictVersion{
		UUID:     db.RepositoryUUID(),
		Root:     db.RepositoryRoot(),
		Path:     "src/copied.txt",
		Revision: 1,
		Kind:     svn.NodeFile,
	}
	if err := db.AddMergeCopy(ctx, newFile, mergeCopySrc, svn.Dirent{Kind: svn.NodeFile}, nil, []byte("hello\n")); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("AddMergeCopy(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	existingSrc := filepath.Join(db.RootPath(), "existing.txt")
	if err := os.WriteFile(existingSrc, []byte("src\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind) VALUES (1,'existing.txt',0,'',1,'existing.txt',1,'normal','file')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Copy(ctx, existingSrc, filepath.Join(db.RootPath(), "copied.txt")); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Copy(non-empty WORK_QUEUE, existing parent) = %v, want ErrWCCleanupRequired", err)
	}

	// Once WORK_QUEUE is drained, Add and Mkdir succeed cleanly.
	if err := db.RunWorkQueue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, newFile, AddOptions{}); err != nil {
		t.Fatalf("Add after RunWorkQueue = %v, want nil", err)
	}
	if err := db.Mkdir(ctx, newDir, false); err != nil {
		t.Fatalf("Mkdir after RunWorkQueue = %v, want nil", err)
	}
}

func TestWorkQueueCompositeRowFailureRollsBackPartialSQLiteWrites(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	firstFile := filepath.Join(db.RootPath(), "first.txt")
	if err := os.WriteFile(firstFile, []byte("remove\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trackedFile := filepath.Join(db.RootPath(), "tracked.txt")
	if err := os.WriteFile(trackedFile, []byte("edited-contents\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE NODES SET presence='normal' WHERE wc_id=1 AND local_relpath=''`,
		`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,translated_size,last_mod_time) VALUES (1,'tracked.txt',0,'',1,'tracked.txt',1,'normal','file',1,1)`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// Item 1 completes cleanly; item 2 is a composite list that runs
	// record-fileinfo (updating NODES) and then fails on an invalid dir-remove.
	if _, err := db.Enqueue(ctx, FileRemoveWork("first.txt")); err != nil {
		t.Fatal(err)
	}
	composite := skel.NewList(RecordFileInfoWork("tracked.txt"), DirectoryRemoveWork("invalid\x00name", false))
	if _, err := db.Enqueue(ctx, composite); err != nil {
		t.Fatal(err)
	}

	if err := db.RunWorkQueue(ctx); !errors.Is(err, svn.ErrWCBadAdmLog) {
		t.Fatalf("RunWorkQueue(composite failing item) = %v, want ErrWCBadAdmLog", err)
	}
	// Item 1 stayed committed and deleted.
	if _, statErr := os.Stat(firstFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("first.txt still exists after item 1 completed: %v", statErr)
	}
	// Item 2 stayed queued and its partial record-fileinfo write was rolled back.
	var queued int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("WORK_QUEUE count = (%d, %v), want (1, nil)", queued, err)
	}
	var size, modTime int64
	if err := db.sql.QueryRowContext(ctx, `SELECT translated_size, last_mod_time FROM NODES WHERE wc_id=1 AND local_relpath='tracked.txt'`).Scan(&size, &modTime); err != nil || size != 1 || modTime != 1 {
		t.Fatalf("tracked.txt stat cache = (size=%d, mtime=%d, err=%v), want rolled back to (1, 1)", size, modTime, err)
	}
}

func TestRunWorkEntriesExecutesMoreThanOneBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)

	const total = workQueueBatchSize + 44
	ids := make([]int64, 0, total)
	for i := range total {
		name := fmt.Sprintf("item-%03d.txt", i)
		full := filepath.Join(db.RootPath(), name)
		if err := os.WriteFile(full, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := db.Enqueue(ctx, FileRemoveWork(name))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := db.runWorkEntries(ctx, ids); err != nil {
		t.Fatalf("runWorkEntries(%d items) = %v, want nil", total, err)
	}
	for i := range total {
		name := fmt.Sprintf("item-%03d.txt", i)
		if _, err := os.Stat(filepath.Join(db.RootPath(), name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after multi-batch runWorkEntries: %v", name, err)
		}
	}
	var remaining int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("WORK_QUEUE count after multi-batch runWorkEntries = (%d, %v), want (0, nil)", remaining, err)
	}
}

func TestVerifyNoWorkForPathOverlapMatrix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)

	composite := skel.NewList(FileRemoveWork("left/a.txt"), FileRemoveWork("right/b.txt"))
	cases := []struct {
		name        string
		rawWork     string
		item        *skel.Node
		target      string
		wantBlocked bool
	}{
		{name: "exact_match", item: FileRemoveWork("right/f.txt"), target: "right/f.txt", wantBlocked: true},
		{name: "descendant_under_target", item: FileRemoveWork("right/sub/f.txt"), target: "right", wantBlocked: true},
		{name: "ancestor_of_target", item: DirectoryRemoveWork("right", false), target: "right/f.txt", wantBlocked: true},
		{name: "file_move_dst_overlap", item: FileMoveWork("left/a.txt", "right/b.txt"), target: "right", wantBlocked: true},
		{name: "file_move_src_overlap", item: FileMoveWork("right/a.txt", "left/b.txt"), target: "right", wantBlocked: true},
		{name: "file_install_non_admin_src_overlap", item: FileInstallWork("left/a.txt", false, false, "right/src.tmp"), target: "right", wantBlocked: true},
		{name: "admin_temp_traversal_src_blocked", item: FileInstallWork("left/a.txt", false, false, ".svn/tmp/../../right/source.txt"), target: "right", wantBlocked: true},
		{name: "admin_temp_backslash_src_blocked", item: FileInstallWork("left/a.txt", false, false, `.svn\tmp\..\..\right\source.txt`), target: "right", wantBlocked: true},
		{name: "composite_subitem_overlap", item: composite, target: "right", wantBlocked: true},
		{name: "global_postupgrade", item: PostUpgradeWork(), target: "right", wantBlocked: true},
		{name: "malformed_skel", rawWork: "(unclosed", target: "right", wantBlocked: true},
		{name: "leading_slash_absolute_path", item: FileRemoveWork("/left/f.txt"), target: "right", wantBlocked: true},
		{name: "double_slash_rooted_path", item: FileRemoveWork("//left/f.txt"), target: "right", wantBlocked: true},
		{name: "parent_traversal_path", item: FileRemoveWork("left/../right/f.txt"), target: "right", wantBlocked: true},
		{name: "root_target_blocks_everything", item: FileRemoveWork("left/a.txt"), target: "", wantBlocked: true},
		{name: "disjoint_sibling", item: FileRemoveWork("left/a.txt"), target: "right", wantBlocked: false},
		{name: "prefix_named_sibling", item: FileRemoveWork("right2/a.txt"), target: "right", wantBlocked: false},
		{name: "file_install_admin_temp_src_disjoint", item: FileInstallWork("left/a.txt", false, false, ".svn/tmp/t"), target: "right", wantBlocked: false},
	}
	for _, tc := range cases {
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM WORK_QUEUE`); err != nil {
			t.Fatal(err)
		}
		if tc.rawWork != "" {
			if _, err := db.sql.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES (?)`, tc.rawWork); err != nil {
				t.Fatal(err)
			}
		} else if _, err := db.Enqueue(ctx, tc.item); err != nil {
			t.Fatal(err)
		}
		err := db.verifyNoWorkForPath(ctx, tc.target)
		if tc.wantBlocked && !errors.Is(err, svn.ErrWCCleanupRequired) {
			t.Fatalf("%s: verifyNoWorkForPath(%q) = %v, want ErrWCCleanupRequired", tc.name, tc.target, err)
		}
		if !tc.wantBlocked && err != nil {
			t.Fatalf("%s: verifyNoWorkForPath(%q) = %v, want nil", tc.name, tc.target, err)
		}
	}
}

type statHookSession struct {
	ra.Session
	onStat func(context.Context) error
}

func (s *statHookSession) Stat(ctx context.Context, name string, revision svn.Revnum) (*svn.Dirent, error) {
	if s.onStat != nil {
		if err := s.onStat(ctx); err != nil {
			return nil, err
		}
	}
	return s.Session.Stat(ctx, name, revision)
}

func TestCopyFromRepositoryRechecksWorkQueueAfterRALookup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const repoURL = "memory://copy-recheck"
	repo := inmem.NewRepository(repoURL, "copy-recheck-uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{
			"src.txt": inmem.File([]byte("hello\n")),
		}),
	})})
	session, err := repo.Open(repoURL + "/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	db, err := Checkout(ctx, session, filepath.Join(t.TempDir(), "wc"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)

	fileSession, err := repo.Open(repoURL + "/trunk/src.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, fileSession)

	// Simulate another handle committing pending work during the RA Stat lookup
	// after CopyFromRepository's initial VerifyNoWork passed.
	otherHandle, err := Open(ctx, db.RootPath(), Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, otherHandle)
	keepFile := filepath.Join(db.RootPath(), "keep.txt")
	if err = os.WriteFile(keepFile, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hooked := &statHookSession{
		Session: fileSession,
		onStat: func(hookCtx context.Context) error {
			_, enqErr := otherHandle.Enqueue(hookCtx, FileRemoveWork("keep.txt"))
			return enqErr
		},
	}

	dst := filepath.Join(db.RootPath(), "missing-parent", "copied.txt")
	if err = db.CopyFromRepository(ctx, hooked, dst, 1, true, nil); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("CopyFromRepository with work committed during RA lookup = %v, want ErrWCCleanupRequired", err)
	}
	if _, statErr := os.Stat(filepath.Dir(dst)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing-parent created despite ErrWCCleanupRequired: %v", statErr)
	}
	if got, readErr := os.ReadFile(keepFile); readErr != nil || string(got) != "keep\n" { //nolint:gosec // test temp directory path
		t.Fatalf("unrelated keep.txt deleted by CopyFromRepository: (%q, %v)", got, readErr)
	}
	var queued int
	if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("WORK_QUEUE count = (%d, %v), want (1, nil)", queued, err)
	}
}

func TestPreparedFileInstallAndCommitDeleteFailureRollsBackStatCache(t *testing.T) {
	t.Parallel()

	for _, op := range []string{"file-install", "file-commit"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := createTestWorkingCopy(t)
			defer testutil.Close(t, db)

			sum, err := db.installPristineBytes(ctx, []byte("base-content\n"))
			if err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{"a.txt", "b.txt"} {
				if err = os.WriteFile(filepath.Join(db.RootPath(), rel), []byte("base-content\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err = db.sql.ExecContext(ctx,
					`INSERT INTO NODES (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,checksum,translated_size,last_mod_time)
					 VALUES (1,?,0,'',1,?,1,'normal','file',?,1,1)`,
					rel, "trunk/"+rel, sum.Serialize()); err != nil {
					t.Fatal(err)
				}
			}
			makeItem := func(rel string) *skel.Node {
				if op == "file-install" {
					return FileInstallWork(rel, false, true, "")
				}
				return WorkItem(workFileCommit, rel)
			}
			idA, err := db.Enqueue(ctx, makeItem("a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			idB, err := db.Enqueue(ctx, makeItem("b.txt"))
			if err != nil {
				t.Fatal(err)
			}
			// Fail DELETE on the first item (idA) to verify zero-completed
			// stat-cache rollback; then switch the trigger to idB to verify
			// idA commits while idB's stat-cache write rolls back.
			if _, err = db.sql.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER block_del_a BEFORE DELETE ON WORK_QUEUE WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'del-a blocked'); END`, idA)); err != nil {
				t.Fatal(err)
			}
			if err = db.RunWorkQueue(ctx); err == nil || !strings.Contains(err.Error(), "del-a blocked") {
				t.Fatalf("RunWorkQueue(%s, block idA) = %v, want del-a blocked", op, err)
			}
			var sizeA, mtimeA int64
			if err = db.sql.QueryRowContext(ctx, `SELECT translated_size, last_mod_time FROM NODES WHERE wc_id=1 AND local_relpath='a.txt'`).Scan(&sizeA, &mtimeA); err != nil || sizeA != 1 || mtimeA != 1 {
				t.Fatalf("%s idA stat cache after failed delete = (%d, %d, %v), want rolled back to (1, 1)", op, sizeA, mtimeA, err)
			}
			if _, err = db.sql.ExecContext(ctx, `DROP TRIGGER block_del_a`); err != nil {
				t.Fatal(err)
			}
			if _, err = db.sql.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER block_del_b BEFORE DELETE ON WORK_QUEUE WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'del-b blocked'); END`, idB)); err != nil {
				t.Fatal(err)
			}
			if err = db.RunWorkQueue(ctx); err == nil || !strings.Contains(err.Error(), "del-b blocked") {
				t.Fatalf("RunWorkQueue(%s, block idB) = %v, want del-b blocked", op, err)
			}
			if err = db.sql.QueryRowContext(ctx, `SELECT translated_size, last_mod_time FROM NODES WHERE wc_id=1 AND local_relpath='a.txt'`).Scan(&sizeA, &mtimeA); err != nil || sizeA != int64(len("base-content\n")) {
				t.Fatalf("%s idA stat cache after idA completed = (%d, %d, %v), want updated size", op, sizeA, mtimeA, err)
			}
			var sizeB, mtimeB int64
			if err = db.sql.QueryRowContext(ctx, `SELECT translated_size, last_mod_time FROM NODES WHERE wc_id=1 AND local_relpath='b.txt'`).Scan(&sizeB, &mtimeB); err != nil || sizeB != 1 || mtimeB != 1 {
				t.Fatalf("%s idB stat cache after failed delete = (%d, %d, %v), want rolled back to (1, 1)", op, sizeB, mtimeB, err)
			}
		})
	}
}
