package wc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/inmem"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCrawlSubtreeBeforeSibling(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://order", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"A": inmem.Directory(map[string]*inmem.Node{"f": inmem.File(nil)}), "A-b": inmem.File(nil)})})
	s, err := repo.Open("memory://order")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, s)
	root := filepath.Join(t.TempDir(), "wc")
	db, err := Checkout(ctx, s, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if _, err := db.sql.Exec("UPDATE NODES SET revision=2 WHERE local_relpath IN ('A','A-b')"); err != nil {
		t.Fatal(err)
	}
	r := &reportRecorder{}
	if err := db.Crawl(ctx, root, svn.DepthInfinity, r); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 4 || r.calls[2].path != "A/f" {
		t.Fatalf("report: %+v", r.calls)
	}
}

func TestUpdatePathErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	opts := UpdateOptions{AddsAsModification: true}
	editor := updateEditor{database: db, options: opts}
	info := &Info{Path: filepath.Join(db.RootPath(), "missing"), Kind: svn.NodeFile}
	if adopted, err := editor.adoptAdd(t.Context(), info, info.Kind); adopted || err != nil {
		t.Errorf("adoptAdd(missing) = %t, %v", adopted, err)
	}
	row := &nodeRow{relpath: "invalid\x00name", presence: string(PresenceNormal)}
	info.Path = filepath.Join(db.RootPath(), row.relpath)
	if adopted, err := editor.adoptAdd(t.Context(), info, info.Kind); adopted || err == nil {
		t.Errorf("adoptAdd(invalid) = %t, %v", adopted, err)
	}
	if err := db.restoreMissing(t.Context(), row, &opts); err == nil {
		t.Error("restoreMissing ignored invalid path")
	}
}

func TestEmptyUpdateBumpsBase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://bump", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"dir":  inmem.Directory(map[string]*inmem.Node{"child": inmem.File(nil)}),
		"file": inmem.File(nil), "gone": inmem.File(nil), "hidden": inmem.File(nil), "external": inmem.File(nil),
		"sparse": inmem.Directory(map[string]*inmem.Node{"child": inmem.File(nil)}),
	})})
	session, err := repo.Open("memory://bump")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	root := filepath.Join(t.TempDir(), "wc")
	db, err := Checkout(ctx, session, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if _, err := db.sql.Exec(`UPDATE NODES SET repos_path='branch/child' WHERE local_relpath='dir/child';
        UPDATE NODES SET presence='not-present' WHERE local_relpath='gone';
        UPDATE NODES SET presence='server-excluded' WHERE local_relpath='hidden';
        UPDATE NODES SET presence='excluded' WHERE local_relpath='sparse';
        UPDATE NODES SET file_external=1 WHERE local_relpath='external'`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		depth                 svn.Depth
		rev, file, dir, child svn.Revnum
	}{
		{svn.DepthFiles, 2, 2, 1, 1}, {svn.DepthImmediates, 3, 3, 3, 1}, {svn.DepthInfinity, 4, 4, 4, 4},
	} {
		ed, err := NewUpdateEditor(ctx, db, root, UpdateOptions{Depth: test.depth})
		if err != nil {
			t.Fatal(err)
		}
		if err := ed.SetTargetRevision(ctx, test.rev); err != nil {
			t.Fatal(err)
		}
		if err := ed.CloseEdit(ctx); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]svn.Revnum{"": test.rev, "file": test.file, "dir": test.dir, "dir/child": test.child, "external": 1, "sparse/child": 1} {
			info, err := db.Info(ctx, filepath.Join(root, name))
			if err != nil || info.Revision != want || name == "dir/child" && info.RepositoryPath != "branch/child" {
				t.Fatalf("%s %q: want r%d, got %+v (%v)", test.depth, name, want, info, err)
			}
		}
	}
	for _, name := range []string{"gone", "hidden"} {
		if _, err := db.Info(ctx, filepath.Join(root, name)); !errors.Is(err, svn.ErrWCPathNotFound) {
			t.Fatalf("%s marker: %v", name, err)
		}
	}
}

func TestInMemorySparseCheckoutAndUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository := inmem.NewRepository("memory://wc-update", "wc-update-uuid")
	repository.AddRevision(inmem.Revision{
		Root: inmem.Directory(map[string]*inmem.Node{
			"trunk": inmem.Directory(map[string]*inmem.Node{
				"root-file": inmem.File([]byte("one\n")),
				"dir":       inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte("child one\n"))}),
			}),
		}),
	})
	session, err := repository.Open("memory://wc-update/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	working := filepath.Join(t.TempDir(), "working")
	database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: svn.DepthFiles})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	if contents := testutil.ReadFile(t, filepath.Join(working, "root-file")); string(contents) != "one\n" {
		t.Fatalf("root file = %q", contents)
	}
	if _, err := os.Stat(filepath.Join(working, "dir")); !os.IsNotExist(err) {
		t.Fatalf("depth-files directory exists, error = %v", err)
	}
	repository.AddRevision(inmem.Revision{
		Root: inmem.Directory(map[string]*inmem.Node{
			"trunk": inmem.Directory(map[string]*inmem.Node{
				"root-file": inmem.File([]byte("two\n")),
				"added":     inmem.File([]byte("added\n")),
				"dir":       inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte("child two\n"))}),
			}),
		}),
	})
	if kind, err := session.CheckPath(ctx, "added", 1); err != nil || kind != svn.NodeNone {
		t.Fatalf("added at r1 = %v, error = %v", kind, err)
	}
	if info, err := database.Info(ctx, working); err != nil || info.Revision != 1 {
		t.Fatalf("working root before update = %#v, error = %v", info, err)
	}
	if _, err := database.Update(ctx, session, working, 2, UpdateOptions{Depth: svn.DepthFiles}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"root-file": "two\n", "added": "added\n"} {
		contents := testutil.ReadFile(t, filepath.Join(working, name))
		if string(contents) != want {
			t.Fatalf("%s = %q", name, contents)
		}
	}
	if _, err := os.Stat(filepath.Join(working, "dir")); !os.IsNotExist(err) {
		t.Fatalf("updated depth-files directory exists, error = %v", err)
	}
}

type failingReporterSession struct{ ra.Session }

func (failingReporterSession) DoUpdate(context.Context, svn.Revnum, string, svn.Depth, bool, bool, delta.Editor) (ra.Reporter, error) {
	return nil, errors.New("reporter setup failed")
}

func (failingReporterSession) DoSwitch(context.Context, svn.Revnum, string, svn.Depth, string, bool, bool, delta.Editor) (ra.Reporter, error) {
	return nil, errors.New("reporter setup failed")
}

func TestReporterSetupFailureRollsBackTransaction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository := inmem.NewRepository("memory://reporter-failure", "uuid")
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"trunk": inmem.Directory(nil)})})
	session, err := repository.Open("memory://reporter-failure/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	for _, operation := range []struct {
		name string
		run  func(*Database, ra.Session, string) error
	}{
		{"update", func(database *Database, session ra.Session, working string) error {
			_, err := database.Update(ctx, session, working, 1, UpdateOptions{Depth: svn.DepthInfinity})
			return err
		}},
		{"switch", func(database *Database, session ra.Session, working string) error {
			_, err := database.Switch(ctx, session, working, "memory://reporter-failure/trunk", 1, UpdateOptions{Depth: svn.DepthInfinity})
			return err
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			working := filepath.Join(t.TempDir(), "working")
			database, err := Create(ctx, working, CreateOptions{RepositoryRoot: "memory://reporter-failure", RepositoryUUID: "uuid", RepositoryPath: "trunk", Revision: 0, Depth: svn.DepthInfinity})
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, database)
			if err := operation.run(database, failingReporterSession{session}, working); err == nil {
				t.Fatal("reporter setup failure was ignored")
			}
			if _, err := database.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				t.Fatalf("transaction remained open: %v", err)
			}
			if _, err := database.sql.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpdateEntryMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	working := filepath.Join(t.TempDir(), "working")
	db, err := Create(ctx, working, CreateOptions{RepositoryRoot: "memory://repository", RepositoryUUID: "uuid", Revision: 1, Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	editor, err := NewUpdateEditor(ctx, db, working, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	if err = editor.SetTargetRevision(ctx, 4); err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	file, err := root.AddFile(ctx, "file", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}
	const date = "2024-02-01T12:00:00.123456Z"
	for key, value := range map[string]string{"committed-rev": "2", "last-author": "alice", "committed-date": date} {
		if err := root.ChangeProp(ctx, "svn:entry:"+key, []byte(value)); err != nil {
			t.Fatal(err)
		}
		if err := file.ChangeProp(ctx, "svn:entry:"+key, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := editor.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "file"} {
		info, err := db.Info(ctx, filepath.Join(working, name))
		if err != nil || info.Revision != 4 || info.ChangedRevision != 2 || info.ChangedAuthor != "alice" || svn.FormatDate(info.ChangedDate) != date || len(info.BaseProperties) != 0 {
			t.Errorf("%q: %+v, %v", name, info, err)
		}
	}
}

func TestServerExcludedSubtree(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	root := db.RootPath()
	ed, err := NewUpdateEditor(ctx, db, root, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if abortErr := ed.AbortEdit(ctx); abortErr != nil {
			t.Errorf("abort edit: %v", abortErr)
		}
	}()
	if err = ed.SetTargetRevision(ctx, 1); err != nil {
		t.Fatal(err)
	}
	parent, err := ed.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := parent.AddDirectory(ctx, "dir", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.AbsentDirectory(ctx, "dir/hidden"); err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := parent.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ed.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "dir")
	if err := db.Copy(ctx, target, filepath.Join(root, "copy")); !errors.Is(err, svn.ErrWCPathUnexpectedStatus) {
		t.Errorf("copy: %v", err)
	}
	for _, p := range []string{filepath.Join(target, "hidden"), target} {
		if err := db.Delete(ctx, p, DeleteOptions{Force: true}); !errors.Is(err, svn.ErrWCPathUnexpectedStatus) {
			t.Errorf("delete %s: %v", p, err)
		}
	}
}

func TestUpdateEditorRejectsPathTraversal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	working := filepath.Join(t.TempDir(), "working")
	database, err := Create(ctx, working, CreateOptions{RepositoryRoot: "memory://repository", RepositoryUUID: "uuid", RepositoryPath: "trunk", Revision: 1, Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	editor, err := NewUpdateEditor(ctx, database, working, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.AddDirectory(ctx, ".svn", nil); !errors.Is(err, svn.ErrWCObstructedUpdate) {
		t.Errorf("admin directory: %v", err)
	}
	outside := filepath.Join(filepath.Dir(working), "outside")
	for _, name := range []string{"../outside", "dir/../../outside", "/absolute", `dir\outside`} {
		if _, err := root.AddFile(ctx, name, nil); err == nil {
			t.Errorf("AddFile(%q) accepted", name)
		}
		if err := root.DeleteEntry(ctx, name, 1); err == nil {
			t.Errorf("DeleteEntry(%q) accepted", name)
		}
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside path touched: %v", err)
	}
}

func TestUpdateEditorRejectsBadResultChecksum(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	working := filepath.Join(t.TempDir(), "working")
	database, err := Create(ctx, working, CreateOptions{RepositoryRoot: "memory://repository", RepositoryUUID: "uuid", RepositoryPath: "trunk", Revision: 0, Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	editor, err := NewUpdateEditor(ctx, database, working, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	file, err := root.AddFile(ctx, "file", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	contents := []byte("server data\n")
	if err := handler.Window(&delta.Window{TargetLength: len(contents), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(contents)}}, NewData: contents}); err != nil {
		t.Fatal(err)
	}
	if err := handler.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := svn.Sum(svn.ChecksumMD5, []byte("wrong"))
	if err := file.Close(ctx, &wrong); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("close error = %v", err)
	}
	if err := editor.AbortEdit(ctx); err != nil {
		t.Errorf("abort edit: %v", err)
	}
}

func TestInMemoryCheckoutAndSetDepthMatrices(t *testing.T) {
	t.Parallel()
	repository := inmem.NewRepository("memory://wc-depths", "wc-depths-uuid")
	repository.AddRevision(inmem.Revision{
		Root: inmem.Directory(map[string]*inmem.Node{
			"trunk": inmem.Directory(map[string]*inmem.Node{
				"root-file": inmem.File([]byte("root\n")),
				"dir":       inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte("child\n"))}),
			}),
		}),
	})
	open := func(t *testing.T) ra.Session {
		session, err := repository.Open("memory://wc-depths/trunk")
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	t.Run("checkout", func(t *testing.T) { runCheckoutDepthMatrix(t, open) })
	t.Run("set-depth", func(t *testing.T) { runSetDepthMatrix(t, open) })
}

func runCheckoutDepthMatrix(t *testing.T, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	tests := []struct {
		name               string
		depth              svn.Depth
		rootFile, dir, kid bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, rootFile: true},
		{name: "immediates", depth: svn.DepthImmediates, rootFile: true, dir: true},
		{name: "infinity", depth: svn.DepthInfinity, rootFile: true, dir: true, kid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := open(t)
			defer testutil.Close(t, session)
			working := filepath.Join(t.TempDir(), "working")
			database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: test.depth})
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, database)
			for name, want := range map[string]bool{
				"root-file": test.rootFile,
				"dir":       test.dir,
				"dir/child": test.kid,
			} {
				_, err = os.Lstat(filepath.Join(working, filepath.FromSlash(name)))
				if exists := err == nil; exists != want || err != nil && !os.IsNotExist(err) {
					t.Fatalf("%s exists = %t, error = %v, want %t", name, exists, err, want)
				}
			}
			info, err := database.Info(ctx, working)
			if err != nil || info.Depth != test.depth || info.Revision != 1 {
				t.Fatalf("root info = %#v, error = %v", info, err)
			}
		})
	}
}

func runSetDepthMatrix(t *testing.T, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	depths := []struct {
		name               string
		depth              svn.Depth
		rootFile, dir, kid bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, rootFile: true},
		{name: "immediates", depth: svn.DepthImmediates, rootFile: true, dir: true},
		{name: "infinity", depth: svn.DepthInfinity, rootFile: true, dir: true, kid: true},
	}
	for _, from := range depths {
		for _, to := range depths {
			t.Run(from.name+"-to-"+to.name, func(t *testing.T) {
				session := open(t)
				defer testutil.Close(t, session)
				working := filepath.Join(t.TempDir(), "working")
				database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: from.depth})
				if err != nil {
					t.Fatal(err)
				}
				defer testutil.Close(t, database)
				if _, err = database.Update(ctx, session, working, 1, UpdateOptions{Depth: to.depth, SetDepth: &to.depth}); err != nil {
					t.Fatal(err)
				}
				for name, want := range map[string]bool{
					"root-file": to.rootFile,
					"dir":       to.dir,
					"dir/child": to.kid,
				} {
					_, err = os.Lstat(filepath.Join(working, filepath.FromSlash(name)))
					if exists := err == nil; exists != want || err != nil && !os.IsNotExist(err) {
						t.Fatalf("%s exists = %t, error = %v, want %t", name, exists, err, want)
					}
				}
				info, err := database.Info(ctx, working)
				if err != nil || info.Depth != to.depth {
					t.Fatalf("root info = %#v, error = %v", info, err)
				}
			})
		}
	}
}

func TestInMemoryUpdateDepthMatrix(t *testing.T) {
	t.Parallel()
	repository := inmem.NewRepository("memory://wc-update-depths", "wc-update-depths-uuid")
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{
			"root-file":    inmem.File([]byte("root one\n")),
			"root-deleted": inmem.File([]byte("delete root\n")),
			"dir": inmem.Directory(map[string]*inmem.Node{
				"child":         inmem.File([]byte("child one\n")),
				"child-deleted": inmem.File([]byte("delete child\n")),
			}),
		}),
	})})
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{
			"root-file":  inmem.File([]byte("root two\n")),
			"root-added": inmem.File([]byte("add root\n")),
			"dir": inmem.Directory(map[string]*inmem.Node{
				"child":       inmem.File([]byte("child two\n")),
				"child-added": inmem.File([]byte("add child\n")),
			}),
		}),
	})})
	runUpdateDepthMatrix(t, func(t *testing.T) ra.Session {
		session, err := repository.Open("memory://wc-update-depths/trunk")
		if err != nil {
			t.Fatal(err)
		}
		return session
	})
}

func TestLocalDepthMatrices(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(filepath.Join(seed, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"root-file":         "root one\n",
		"root-deleted":      "delete root\n",
		"dir/child":         "child one\n",
		"dir/child-deleted": "delete child\n",
	} {
		if err := os.WriteFile(filepath.Join(seed, filepath.FromSlash(name)), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	author := filepath.Join(root, "author")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", author).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	for name, contents := range map[string]string{
		"root-file":       "root two\n",
		"root-added":      "add root\n",
		"dir/child":       "child two\n",
		"dir/child-added": "add child\n",
	} {
		filename := filepath.Join(author, filepath.FromSlash(name))
		if err := os.WriteFile(filename, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(author, "root-added"), filepath.Join(author, "dir", "child-added")).CombinedOutput(); err != nil {
		t.Fatalf("svn add: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "delete", "-q", filepath.Join(author, "root-deleted"), filepath.Join(author, "dir", "child-deleted")).CombinedOutput(); err != nil {
		t.Fatalf("svn delete: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "update", author).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	open := func(t *testing.T) ra.Session {
		session, _, err := ra.Open(t.Context(), repositoryURL+"/trunk", nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	t.Run("checkout", func(t *testing.T) { runCheckoutDepthMatrix(t, open) })
	t.Run("set-depth", func(t *testing.T) { runSetDepthMatrix(t, open) })
	t.Run("update", func(t *testing.T) { runUpdateDepthMatrix(t, open) })
}

func runUpdateDepthMatrix(t *testing.T, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	tests := []struct {
		name                       string
		depth                      svn.Depth
		updateRoot, updateChildren bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, updateRoot: true},
		{name: "immediates", depth: svn.DepthImmediates, updateRoot: true},
		{name: "infinity", depth: svn.DepthInfinity, updateRoot: true, updateChildren: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := open(t)
			defer testutil.Close(t, session)
			working := filepath.Join(t.TempDir(), "working")
			database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: svn.DepthInfinity})
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, database)
			if _, err := database.Update(ctx, session, working, 2, UpdateOptions{Depth: test.depth}); err != nil {
				t.Fatal(err)
			}
			files := []struct {
				name, before, after string
				updated             bool
			}{
				{name: "root-file", before: "root one\n", after: "root two\n", updated: test.updateRoot},
				{name: "root-added", after: "add root\n", updated: test.updateRoot},
				{name: "root-deleted", before: "delete root\n", updated: test.updateRoot},
				{name: "dir/child", before: "child one\n", after: "child two\n", updated: test.updateChildren},
				{name: "dir/child-added", after: "add child\n", updated: test.updateChildren},
				{name: "dir/child-deleted", before: "delete child\n", updated: test.updateChildren},
			}
			for _, file := range files {
				want := file.before
				if file.updated {
					want = file.after
				}
				if want == "" {
					if contents, err := fs.ReadFile(os.DirFS(working), file.name); !os.IsNotExist(err) {
						t.Fatalf("%s exists with %q, error = %v", file.name, contents, err)
					}
					continue
				}
				contents := testutil.ReadFile(t, filepath.Join(working, filepath.FromSlash(file.name)))
				if string(contents) != want {
					t.Fatalf("%s = %q, want %q", file.name, contents, want)
				}
			}
		})
	}
}

func TestInMemorySwitch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository := inmem.NewRepository("memory://wc-switch", "wc-switch-uuid")
	repository.AddRevision(inmem.Revision{
		Root: inmem.Directory(map[string]*inmem.Node{
			"trunk": inmem.Directory(map[string]*inmem.Node{
				"switched":    inmem.Directory(map[string]*inmem.Node{"file": inmem.File([]byte("trunk\n"))}),
				"target-file": inmem.File([]byte("trunk file\n")),
			}),
			"branches": inmem.Directory(map[string]*inmem.Node{
				"other":       inmem.Directory(map[string]*inmem.Node{"file": inmem.File([]byte("branch\n"))}),
				"source-file": inmem.File([]byte("branch file\n")),
			}),
		}),
	})
	session, err := repository.Open("memory://wc-switch/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	working := filepath.Join(t.TempDir(), "working")
	database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	target := filepath.Join(working, "switched")
	if _, err = database.Switch(ctx, session, target, "memory://wc-switch/branches/other", 1, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if contents := testutil.ReadFile(t, filepath.Join(target, "file")); string(contents) != "branch\n" {
		t.Fatalf("switched content = %q", contents)
	}
	info, err := database.Info(ctx, target)
	if err != nil || info.RepositoryPath != "branches/other" {
		t.Fatalf("switched info = %#v, error = %v", info, err)
	}
	fileTarget := filepath.Join(working, "target-file")
	if _, err = database.Switch(ctx, session, fileTarget, "memory://wc-switch/branches/source-file", 1, UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}
	if contents := testutil.ReadFile(t, fileTarget); string(contents) != "branch file\n" {
		t.Fatalf("switched file content = %q", contents)
	}
	info, err = database.Info(ctx, fileTarget)
	if err != nil || info.RepositoryPath != "branches/source-file" {
		t.Fatalf("switched file info = %#v, error = %v", info, err)
	}
	repository.AddRevision(inmem.Revision{
		Root: inmem.Directory(map[string]*inmem.Node{
			"trunk": inmem.Directory(map[string]*inmem.Node{
				"switched":    inmem.Directory(map[string]*inmem.Node{"file": inmem.File([]byte("trunk two\n"))}),
				"target-file": inmem.File([]byte("trunk file two\n")),
			}),
			"branches": inmem.Directory(map[string]*inmem.Node{
				"other":       inmem.Directory(map[string]*inmem.Node{"file": inmem.File([]byte("branch two\n"))}),
				"source-file": inmem.File([]byte("branch file two\n")),
			}),
		}),
	})
	if _, err := database.Update(ctx, session, target, 2, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Update(ctx, session, fileTarget, 2, UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"switched/file": "branch two\n",
		"target-file":   "branch file two\n",
	} {
		contents := testutil.ReadFile(t, filepath.Join(working, filepath.FromSlash(name)))
		if string(contents) != want {
			t.Fatalf("updated switched %s = %q", name, contents)
		}
	}
}

func TestInMemorySwitchDepthMatrix(t *testing.T) {
	t.Parallel()
	const rootURL = "memory://wc-switch-depths"
	repository := inmem.NewRepository(rootURL, "wc-switch-depths-uuid")
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{
			"target": switchMatrixTree("trunk"),
		}),
		"branches": inmem.Directory(map[string]*inmem.Node{
			"other": switchMatrixTree("branch"),
		}),
	})})
	repository.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{
			"target": switchMatrixTree("trunk"),
		}),
		"branches": inmem.Directory(map[string]*inmem.Node{
			"other": switchMatrixTree("branch two"),
		}),
	})})
	open := func(t *testing.T) ra.Session {
		session, err := repository.Open(rootURL + "/trunk")
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	t.Run("depth", func(t *testing.T) { runSwitchDepthMatrix(t, rootURL, 1, open) })
	t.Run("set-depth", func(t *testing.T) { runSwitchSetDepthMatrix(t, rootURL, 1, open) })
	t.Run("update", func(t *testing.T) { runSwitchedUpdateDepthMatrix(t, rootURL, 1, 2, open) })
}

func switchMatrixTree(prefix string) *inmem.Node {
	return inmem.Directory(map[string]*inmem.Node{
		"root-file": inmem.File([]byte(prefix + " root\n")),
		"dir":       inmem.Directory(map[string]*inmem.Node{"child": inmem.File([]byte(prefix + " child\n"))}),
	})
}

func TestLocalSwitchDepthMatrix(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	base := filepath.Join(seed, "trunk", "target")
	if err := os.MkdirAll(filepath.Join(base, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "root-file"), []byte("trunk root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "dir", "child"), []byte("trunk child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL).CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "copy", "-q", "--parents", "-m", "branch", repositoryURL+"/trunk/target", repositoryURL+"/branches/other").CombinedOutput(); err != nil {
		t.Fatalf("svn copy: %v\n%s", err, output)
	}
	author := filepath.Join(root, "author")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/branches/other", author).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(author, "root-file"), []byte("branch root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(author, "dir", "child"), []byte("branch child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "modify branch", author).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(author, "root-file"), []byte("branch two root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(author, "dir", "child"), []byte("branch two child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "modify branch again", author).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	open := func(t *testing.T) ra.Session {
		session, _, err := ra.Open(t.Context(), repositoryURL+"/trunk", nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	t.Run("depth", func(t *testing.T) { runSwitchDepthMatrix(t, repositoryURL, 3, open) })
	t.Run("set-depth", func(t *testing.T) { runSwitchSetDepthMatrix(t, repositoryURL, 3, open) })
	t.Run("update", func(t *testing.T) { runSwitchedUpdateDepthMatrix(t, repositoryURL, 3, 4, open) })
}

func runSwitchDepthMatrix(t *testing.T, rootURL string, revision svn.Revnum, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	tests := []struct {
		name                       string
		depth                      svn.Depth
		switchRoot, switchChildren bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, switchRoot: true},
		{name: "immediates", depth: svn.DepthImmediates, switchRoot: true},
		{name: "infinity", depth: svn.DepthInfinity, switchRoot: true, switchChildren: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := open(t)
			defer testutil.Close(t, session)
			working := filepath.Join(t.TempDir(), "working")
			database, err := Checkout(ctx, session, working, revision, UpdateOptions{Depth: svn.DepthInfinity})
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, database)
			target := filepath.Join(working, "target")
			if _, err = database.Switch(ctx, session, target, rootURL+"/branches/other", revision, UpdateOptions{Depth: test.depth}); err != nil {
				t.Fatal(err)
			}
			rootPrefix := "trunk"
			if test.switchRoot {
				rootPrefix = "branch"
			}
			childPrefix := "trunk"
			if test.switchChildren {
				childPrefix = "branch"
			}
			for name, want := range map[string]string{
				"root-file": rootPrefix + " root\n",
				"dir/child": childPrefix + " child\n",
			} {
				contents := testutil.ReadFile(t, filepath.Join(target, filepath.FromSlash(name)))
				if string(contents) != want {
					t.Fatalf("%s = %q, want %q", name, contents, want)
				}
			}
			info, err := database.Info(ctx, target)
			if err != nil || info.RepositoryPath != "branches/other" {
				t.Fatalf("switched info = %#v, error = %v", info, err)
			}
		})
	}
}

func runSwitchSetDepthMatrix(t *testing.T, rootURL string, revision svn.Revnum, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	depths := []struct {
		name               string
		depth              svn.Depth
		rootFile, dir, kid bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, rootFile: true},
		{name: "immediates", depth: svn.DepthImmediates, rootFile: true, dir: true},
		{name: "infinity", depth: svn.DepthInfinity, rootFile: true, dir: true, kid: true},
	}
	for _, from := range depths {
		for _, to := range depths {
			t.Run(from.name+"-to-"+to.name, func(t *testing.T) {
				session := open(t)
				defer testutil.Close(t, session)
				working := filepath.Join(t.TempDir(), "working")
				database, err := Checkout(ctx, session, working, revision, UpdateOptions{Depth: svn.DepthInfinity})
				if err != nil {
					t.Fatal(err)
				}
				defer testutil.Close(t, database)
				target := filepath.Join(working, "target")
				if _, err = database.Update(ctx, session, target, revision, UpdateOptions{Depth: from.depth, SetDepth: &from.depth}); err != nil {
					t.Fatal(err)
				}
				if _, err = database.Switch(ctx, session, target, rootURL+"/branches/other", revision, UpdateOptions{Depth: to.depth, SetDepth: &to.depth}); err != nil {
					t.Fatal(err)
				}
				for name, want := range map[string]struct {
					exists bool
					text   string
				}{
					"root-file": {exists: to.rootFile, text: "branch root\n"},
					"dir":       {exists: to.dir},
					"dir/child": {exists: to.kid, text: "branch child\n"},
				} {
					filename := filepath.Join(target, filepath.FromSlash(name))
					info, statErr := os.Lstat(filename)
					if !want.exists {
						if !os.IsNotExist(statErr) {
							t.Fatalf("%s exists as %#v, error = %v", name, info, statErr)
						}
						continue
					}
					if statErr != nil {
						t.Fatalf("%s missing: %v", name, statErr)
					}
					if want.text != "" {
						contents := testutil.ReadFile(t, filename)
						if string(contents) != want.text {
							t.Fatalf("%s = %q, want %q", name, contents, want.text)
						}
					}
				}
				info, err := database.Info(ctx, target)
				if err != nil || info.RepositoryPath != "branches/other" || info.Depth != to.depth {
					t.Fatalf("switched info = %#v, error = %v", info, err)
				}
			})
		}
	}
}

func runSwitchedUpdateDepthMatrix(t *testing.T, rootURL string, oldRevision, newRevision svn.Revnum, open func(*testing.T) ra.Session) {
	t.Helper()
	ctx := t.Context()
	depths := []struct {
		name               string
		depth              svn.Depth
		rootFile, dir, kid bool
	}{
		{name: "empty", depth: svn.DepthEmpty},
		{name: "files", depth: svn.DepthFiles, rootFile: true},
		{name: "immediates", depth: svn.DepthImmediates, rootFile: true, dir: true},
		{name: "infinity", depth: svn.DepthInfinity, rootFile: true, dir: true, kid: true},
	}
	for _, from := range depths {
		for _, to := range depths {
			t.Run(from.name+"-to-"+to.name, func(t *testing.T) {
				session := open(t)
				defer testutil.Close(t, session)
				working := filepath.Join(t.TempDir(), "working")
				database, err := Checkout(ctx, session, working, oldRevision, UpdateOptions{Depth: svn.DepthInfinity})
				if err != nil {
					t.Fatal(err)
				}
				defer testutil.Close(t, database)
				target := filepath.Join(working, "target")
				if _, err = database.Switch(ctx, session, target, rootURL+"/branches/other", oldRevision, UpdateOptions{Depth: from.depth, SetDepth: &from.depth}); err != nil {
					t.Fatal(err)
				}
				if _, err = database.Update(ctx, session, target, newRevision, UpdateOptions{Depth: to.depth, SetDepth: &to.depth}); err != nil {
					t.Fatal(err)
				}
				for name, want := range map[string]struct {
					exists bool
					text   string
				}{
					"root-file": {exists: to.rootFile, text: "branch two root\n"},
					"dir":       {exists: to.dir},
					"dir/child": {exists: to.kid, text: "branch two child\n"},
				} {
					filename := filepath.Join(target, filepath.FromSlash(name))
					info, statErr := os.Lstat(filename)
					if !want.exists {
						if !os.IsNotExist(statErr) {
							t.Fatalf("%s exists as %#v, error = %v", name, info, statErr)
						}
						continue
					}
					if statErr != nil {
						t.Fatalf("%s missing: %v", name, statErr)
					}
					if want.text != "" {
						contents := testutil.ReadFile(t, filename)
						if string(contents) != want.text {
							t.Fatalf("%s = %q, want %q", name, contents, want.text)
						}
					}
				}
				info, err := database.Info(ctx, target)
				if err != nil || info.RepositoryPath != "branches/other" || info.Depth != to.depth || info.Revision != newRevision {
					t.Fatalf("updated switched info = %#v, error = %v", info, err)
				}
			})
		}
	}
}

func TestLargeCheckoutAndAlternatingUpdates(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	ctx := context.Background()
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 1000; index++ {
		name := filepath.Join(seed, fmt.Sprintf("file-%04d", index))
		if err := os.WriteFile(name, fmt.Appendf(nil, "initial %d\n", index), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(ctx, repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(ctx, session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if entries, err := os.ReadDir(working); err != nil || len(entries) != 1001 {
		t.Fatalf("checkout entries = %d, error = %v", len(entries), err)
	}
	author := filepath.Join(root, "author")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", author).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout author: %v\n%s", err, output)
	}
	for revision := 2; revision <= 21; revision++ {
		name := fmt.Sprintf("file-%04d", revision-2)
		want := fmt.Sprintf("revision %d\n", revision)
		if err := os.WriteFile(filepath.Join(author, name), []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command(svnTool, "commit", "-q", "-m", fmt.Sprintf("revision %d", revision), author).CombinedOutput(); err != nil {
			t.Fatalf("svn commit r%d: %v\n%s", revision, err, output)
		}
		if revision%2 == 0 {
			if _, err := database.Update(ctx, session, working, svn.Revnum(revision), UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
				t.Fatalf("go-svn update r%d: %v", revision, err)
			}
		} else if output, err := exec.Command(svnTool, "update", "-q", "-r", fmt.Sprint(revision), working).CombinedOutput(); err != nil {
			t.Fatalf("svn update r%d: %v\n%s", revision, err, output)
		}
		contents, err := os.ReadFile(filepath.Join(working, name))
		if err != nil || string(contents) != want {
			t.Fatalf("working %s at r%d = %q, error = %v", name, revision, contents, err)
		}
		info, err := database.Info(ctx, working)
		if err != nil || info.Revision != svn.Revnum(revision) {
			t.Fatalf("working root at r%d = %#v, error = %v", revision, info, err)
		}
		if output, err := exec.Command(svnTool, "status", "-q", working).CombinedOutput(); err != nil || len(output) != 0 {
			t.Fatalf("svn status at r%d: %v\n%s", revision, err, output)
		}
	}
}

func TestCheckoutAndUpdateReferenceCompatible(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	importPath := filepath.Join(root, "import")
	if err := os.MkdirAll(filepath.Join(importPath, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importPath, "README"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importPath, "dir", "nested"), []byte("nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "initial", importPath, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(context.Background(), repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if contents, err := os.ReadFile(filepath.Join(working, "README")); err != nil || string(contents) != "first\n" {
		t.Fatalf("README = %q, error = %v", contents, err)
	}
	if output, err := exec.Command(svnTool, "status", working).CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("svn status: %v\n%s", err, output)
	}

	reference := filepath.Join(root, "reference")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(reference, "README"), []byte("second\ncommon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "update", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(working, "README")); err != nil || string(contents) != "second\ncommon\n" {
		t.Fatalf("updated README = %q, error = %v", contents, err)
	}
	if output, err := exec.Command(svnTool, "status", working).CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("updated svn status: %v\n%s", err, output)
	}

	if err := os.WriteFile(filepath.Join(working, "README"), []byte("local\ncommon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reference, "README"), []byte("second\nremote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "disjoint", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit disjoint: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(working, "README")); err != nil || string(contents) != "local\nremote\n" {
		t.Fatalf("merged README = %q, error = %v", contents, err)
	}

	if output, err := exec.Command(svnTool, "update", "-q", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn update reference: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(working, "README"), []byte("mine\nremote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reference, "README"), []byte("theirs\nremote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "conflict", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit conflict: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(svnTool, "status", working).CombinedOutput()
	if err != nil || len(output) == 0 || output[0] != 'C' {
		t.Fatalf("conflicted svn status: %v\n%s", err, output)
	}
	for _, suffix := range []string{".mine", ".r3", ".r4"} {
		if _, err := os.Stat(filepath.Join(working, "README"+suffix)); err != nil {
			t.Fatalf("missing conflict marker %s: %v", suffix, err)
		}
	}
}

func TestSwitchPersistsRepositoryPath(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	repositoryURL := fileURL(t, repository)
	for _, branch := range []string{"trunk", "b one"} {
		seed := filepath.Join(root, branch)
		if err := os.Mkdir(seed, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, "name"), []byte(branch+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command(svnTool, "import", "-q", "-m", branch, seed, repositoryURL+"/"+branch).CombinedOutput(); err != nil {
			t.Fatalf("svn import %s: %v\n%s", branch, err, output)
		}
	}
	session, _, err := ra.Open(context.Background(), repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Switch(context.Background(), session, working, repositoryURL+"/b%20one", svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(working, "name")); err != nil || string(contents) != "b one\n" {
		t.Fatalf("switched contents = %q, error = %v", contents, err)
	}
	output, err := exec.Command(svnTool, "info", "--show-item", "url", working).CombinedOutput()
	if err != nil || string(output) != repositoryURL+"/b%20one\n" {
		t.Fatalf("switched URL: %v\n%s", err, output)
	}
}

func TestUpdatePropertyConflictReferenceCompatible(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "file"), []byte("content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(context.Background(), repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	target := filepath.Join(working, "file")
	if writeErr := os.WriteFile(target+".prej", []byte("keep"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	if err := database.SetProperty(context.Background(), target, "custom", []byte("mine"), false); err != nil {
		t.Fatal(err)
	}
	reference := filepath.Join(root, "reference")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "propset", "custom", "theirs", filepath.Join(reference, "file")).CombinedOutput(); err != nil {
		t.Fatalf("svn propset: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "property", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(svnTool, "status", target).CombinedOutput()
	if err != nil || len(output) < 2 || output[1] != 'C' {
		t.Fatalf("property conflict status: %v\n%s", err, output)
	}
	info, err := database.Info(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Status(t.Context(), target, StatusOptions{Verbose: true}, func(s *Status) error {
		if s.PropertyStatus != StatusConflicted || s.TextStatus != StatusNormal {
			t.Errorf("conflict columns: %s %s", s.TextStatus, s.PropertyStatus)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if string(info.BaseProperties["custom"]) != "theirs" || string(info.WorkingProperties["custom"]) != "mine" || info.Conflict == nil || !info.Conflict.Property {
		t.Fatalf("property conflict info = %#v", info)
	}
	if b, err := os.ReadFile(target + ".prej"); err != nil || string(b) != "keep" {
		t.Fatal("overwrote unrelated marker")
	}
	if b, err := os.ReadFile(filepath.Join(working, "file.2.prej")); err != nil || !strings.Contains(string(b), "mine|||||||") || !strings.HasPrefix(string(b), "Trying to add new property 'custom'") {
		t.Fatalf("property reject: %q %v", b, err)
	}
	if err := database.Resolve(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "status", target).CombinedOutput(); err != nil || len(output) < 2 || output[1] != 'M' {
		t.Fatalf("resolved property status: %v\n%s", err, output)
	}
}

func TestUpdateTreeConflictReferenceCompatible(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "file"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(context.Background(), repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	target := filepath.Join(working, "file")
	if err := database.Delete(context.Background(), target, DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reference := filepath.Join(root, "reference")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(reference, "file"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "remote edit", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(svnTool, "status", target).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("D     C")) {
		var conflictData []byte
		_ = database.sql.QueryRow(`SELECT conflict_data FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath='file'`, database.wcID).Scan(&conflictData)
		current, _ := database.Info(context.Background(), target)
		t.Fatalf("tree conflict status: %v\n%s\nskel=%s\ninfo=%#v", err, output, conflictData, current)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("locally deleted file was recreated: %v", err)
	}
	info, err := database.Info(context.Background(), target)
	if err != nil || info.Conflict == nil || !info.Conflict.Tree {
		t.Fatalf("tree conflict info = %#v, error = %v", info, err)
	}
	if info.Conflict.TreeReason != "deleted" || info.Conflict.TreeAction != "edited" {
		t.Fatalf("tree conflict details = %#v", info.Conflict)
	}
	if err := database.ResolveWithChoice(context.Background(), target, ConflictTheirs); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(target)
	if err != nil || string(contents) != "remote\n" {
		t.Fatalf("resolved incoming contents = %q, error = %v", contents, err)
	}
	if output, err := exec.Command(svnTool, "status", target).CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("resolved tree status: %v\n%s", err, output)
	}
}

func TestUpdateIncomingDeletePreservesLocalEdit(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "directory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "clean-directory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "file"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "directory", "child"), []byte("base child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "clean-directory", "child"), []byte("clean child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(context.Background(), repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	working := filepath.Join(root, "working")
	database, err := Checkout(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	target := filepath.Join(working, "file")
	if err := os.WriteFile(target, []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directoryTarget := filepath.Join(working, "directory")
	childTarget := filepath.Join(directoryTarget, "child")
	if err := os.WriteFile(childTarget, []byte("local child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	collisionTarget := filepath.Join(working, "collision")
	if err := os.WriteFile(collisionTarget, []byte("local add\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Add(context.Background(), collisionTarget, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	directoryCollisionTarget := filepath.Join(working, "directory-collision")
	if err := database.Mkdir(context.Background(), directoryCollisionTarget, false); err != nil {
		t.Fatal(err)
	}
	obstructionTarget := filepath.Join(working, "obstruction")
	if err := os.WriteFile(obstructionTarget, []byte("local obstruction\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directoryObstructionTarget := filepath.Join(working, "directory-obstruction")
	if err := os.Mkdir(directoryObstructionTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directoryObstructionTarget, "local"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reference := filepath.Join(root, "reference")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL+"/trunk", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "delete", "-q", filepath.Join(reference, "file")).CombinedOutput(); err != nil {
		t.Fatalf("svn delete: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "delete", "-q", filepath.Join(reference, "directory")).CombinedOutput(); err != nil {
		t.Fatalf("svn delete directory: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "delete", "-q", filepath.Join(reference, "clean-directory")).CombinedOutput(); err != nil {
		t.Fatalf("svn delete clean directory: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(reference, "collision"), []byte("remote add\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "collision")).CombinedOutput(); err != nil {
		t.Fatalf("svn add collision: %v\n%s", err, output)
	}
	if err := os.Mkdir(filepath.Join(reference, "directory-collision"), 0o755); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "directory-collision")).CombinedOutput(); err != nil {
		t.Fatalf("svn add directory collision: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(reference, "obstruction"), []byte("remote obstruction\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "obstruction")).CombinedOutput(); err != nil {
		t.Fatalf("svn add obstruction: %v\n%s", err, output)
	}
	if err := os.Mkdir(filepath.Join(reference, "directory-obstruction"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reference, "directory-obstruction", "remote"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "directory-obstruction")).CombinedOutput(); err != nil {
		t.Fatalf("svn add directory obstruction: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "delete", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v\n%s", err, output)
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(target)
	if err != nil || string(contents) != "local\n" {
		t.Fatalf("preserved contents = %q, error = %v", contents, err)
	}
	output, err := exec.Command(svnTool, "status", target).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("A  +  C")) {
		t.Fatalf("tree conflict status: %v\n%s", err, output)
	}
	info, err := database.Info(context.Background(), target)
	if err != nil || info.Conflict == nil || !info.Conflict.Tree || !info.Copied || info.Schedule != ScheduleAdd {
		t.Fatalf("tree conflict info = %#v, error = %v", info, err)
	}
	contents, err = os.ReadFile(childTarget)
	if err != nil || string(contents) != "local child\n" {
		t.Fatalf("preserved child contents = %q, error = %v", contents, err)
	}
	output, err = exec.Command(svnTool, "status", directoryTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("A  +  C")) || !bytes.Contains(output, []byte("M  +")) {
		t.Fatalf("directory tree conflict status: %v\n%s", err, output)
	}
	var baseDescendants int
	if err := database.sql.QueryRow(`SELECT COUNT(*) FROM NODES WHERE wc_id=? AND local_relpath LIKE 'directory/%' AND op_depth=0`, database.wcID).Scan(&baseDescendants); err != nil {
		t.Fatal(err)
	}
	if baseDescendants != 0 {
		t.Fatalf("orphaned BASE descendants = %d", baseDescendants)
	}
	if _, err := os.Stat(filepath.Join(working, "clean-directory")); !os.IsNotExist(err) {
		t.Fatalf("clean deleted directory remains: %v", err)
	}
	var cleanRows int
	if err := database.sql.QueryRow(`SELECT COUNT(*) FROM NODES WHERE wc_id=? AND (local_relpath='clean-directory' OR local_relpath LIKE 'clean-directory/%')`, database.wcID).Scan(&cleanRows); err != nil {
		t.Fatal(err)
	}
	if cleanRows != 0 {
		t.Fatalf("clean deleted directory metadata rows = %d", cleanRows)
	}
	contents, err = os.ReadFile(collisionTarget)
	if err != nil || string(contents) != "local add\n" {
		t.Fatalf("colliding add contents = %q, error = %v", contents, err)
	}
	output, err = exec.Command(svnTool, "status", collisionTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("R     C")) {
		t.Fatalf("add collision status: %v\n%s", err, output)
	}
	output, err = exec.Command(svnTool, "status", directoryCollisionTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("R     C")) {
		t.Fatalf("directory add collision status: %v\n%s", err, output)
	}
	contents, err = os.ReadFile(obstructionTarget)
	if err != nil || string(contents) != "local obstruction\n" {
		t.Fatalf("obstruction contents = %q, error = %v", contents, err)
	}
	output, err = exec.Command(svnTool, "status", obstructionTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("D     C")) {
		t.Fatalf("obstruction status: %v\n%s", err, output)
	}
	output, err = exec.Command(svnTool, "status", directoryObstructionTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("D     C")) {
		t.Fatalf("directory obstruction status: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(directoryObstructionTarget, "local")); err != nil {
		t.Fatalf("local obstruction child: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directoryObstructionTarget, "remote")); !os.IsNotExist(err) {
		t.Fatalf("suppressed remote obstruction child: %v", err)
	}
	forcedWorking := filepath.Join(root, "forced-working")
	forcedDatabase, err := Checkout(context.Background(), session, forcedWorking, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer forcedDatabase.Close()
	forcedTarget := filepath.Join(forcedWorking, "forced-obstruction")
	if err := os.WriteFile(forcedTarget, []byte("forced local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	forcedDirectoryTarget := filepath.Join(forcedWorking, "forced-directory-obstruction")
	if err := os.Mkdir(forcedDirectoryTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forcedDirectoryTarget, "local"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reference, "forced-obstruction"), []byte("forced remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "forced-obstruction")).CombinedOutput(); err != nil {
		t.Fatalf("svn add forced obstruction: %v\n%s", err, output)
	}
	if err := os.Mkdir(filepath.Join(reference, "forced-directory-obstruction"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reference, "forced-directory-obstruction", "remote"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(svnTool, "add", "-q", filepath.Join(reference, "forced-directory-obstruction")).CombinedOutput(); err != nil {
		t.Fatalf("svn add forced directory obstruction: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "forced obstruction", reference).CombinedOutput(); err != nil {
		t.Fatalf("svn commit forced obstruction: %v\n%s", err, output)
	}
	if _, err := forcedDatabase.Update(context.Background(), session, forcedWorking, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity, Force: true}); err != nil {
		t.Fatal(err)
	}
	contents, err = os.ReadFile(forcedTarget)
	if err != nil || string(contents) != "forced local\n" {
		t.Fatalf("forced obstruction contents = %q, error = %v", contents, err)
	}
	output, err = exec.Command(svnTool, "status", forcedTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("M       ")) || bytes.Contains(output, []byte("C")) {
		t.Fatalf("forced obstruction status: %v\n%s", err, output)
	}
	for _, name := range []string{"local", "remote"} {
		if _, err := os.Stat(filepath.Join(forcedDirectoryTarget, name)); err != nil {
			t.Fatalf("forced directory obstruction child %s: %v", name, err)
		}
	}
	if _, err := database.Update(context.Background(), session, working, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("update with unresolved tree conflicts: %v", err)
	}
	output, err = exec.Command(svnTool, "status", collisionTarget).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("R     C")) {
		t.Fatalf("preserved add collision status: %v\n%s", err, output)
	}
	for _, conflictedPath := range []string{target, directoryTarget} {
		if err := database.ResolveWithChoice(context.Background(), conflictedPath, ConflictTheirs); err != nil {
			t.Fatalf("resolve incoming deletion for %s: %v", conflictedPath, err)
		}
		if _, err := os.Stat(conflictedPath); !os.IsNotExist(err) {
			t.Fatalf("incoming-deleted path remains %s: %v", conflictedPath, err)
		}
	}
}

func TestUpdateEditorUsesLocalCopySource(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	ctx := t.Context()
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	contents := []byte("copy source\n")
	if err := os.WriteFile(filepath.Join(seed, "source"), contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "source-directory"), 0o755); err != nil {
		t.Fatal(err)
	}
	childContents := []byte("copied child\n")
	if err := os.WriteFile(filepath.Join(seed, "source-directory", "child"), childContents, 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk").CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	session, _, err := ra.Open(ctx, repositoryURL+"/trunk", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	working := filepath.Join(root, "working")
	database, err := Checkout(ctx, session, working, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	editor, err := NewUpdateEditor(ctx, database, working, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	if err = editor.SetTargetRevision(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rootEditor, err := editor.OpenRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = rootEditor.DeleteEntry(ctx, "source", 1); err != nil {
		t.Fatal(err)
	}
	if err = rootEditor.DeleteEntry(ctx, "source-directory", 1); err != nil {
		t.Fatal(err)
	}
	file, err := rootEditor.AddFile(ctx, "copy", &delta.CopySource{Path: "/trunk/source", Rev: 1})
	if err != nil {
		t.Fatal(err)
	}
	checksum := svn.Sum(svn.ChecksumMD5, contents)
	if err = file.Close(ctx, &checksum); err != nil {
		t.Fatal(err)
	}
	directory, err := rootEditor.AddDirectory(ctx, "copied-directory", &delta.CopySource{Path: "/trunk/source-directory", Rev: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rootEditor.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := editor.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(working, "source")); !os.IsNotExist(err) {
		t.Fatalf("deleted copy source remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(working, "source-directory")); !os.IsNotExist(err) {
		t.Fatalf("deleted directory copy source remains: %v", err)
	}
	actual := testutil.ReadFile(t, filepath.Join(working, "copy"))
	if !bytes.Equal(actual, contents) {
		t.Fatalf("copied contents = %q", actual)
	}
	actual = testutil.ReadFile(t, filepath.Join(working, "copied-directory", "child"))
	if !bytes.Equal(actual, childContents) {
		t.Fatalf("copied child contents = %q", actual)
	}
}

func TestCheckoutRecordsExternalDefinitions(t *testing.T) {
	t.Parallel()
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	ctx := t.Context()
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	if output, err := exec.Command(svnadmin, "create", repository).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(filepath.Join(seed, "main"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seed, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	if output, err := exec.Command(svnTool, "import", "-q", "-m", "seed", seed, repositoryURL).CombinedOutput(); err != nil {
		t.Fatalf("svn import: %v\n%s", err, output)
	}
	admin := filepath.Join(root, "admin")
	if output, err := exec.Command(svnTool, "checkout", "-q", repositoryURL, admin).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout admin: %v\n%s", err, output)
	}
	definition := "-r 1 ^/lib@2 ext\n"
	if output, err := exec.Command(svnTool, "propset", "--", "svn:externals", definition, filepath.Join(admin, "main")).CombinedOutput(); err != nil {
		t.Fatalf("svn propset externals: %v\n%s", err, output)
	}
	if output, err := exec.Command(svnTool, "commit", "-q", "-m", "external", admin).CombinedOutput(); err != nil {
		t.Fatalf("svn commit external: %v\n%s", err, output)
	}
	session, _, err := ra.Open(ctx, repositoryURL+"/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	working := filepath.Join(root, "working")
	database, err := Checkout(ctx, session, working, 2, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := database.Externals(ctx)
	testutil.Close(t, database)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "ext" || externals[0].ParentPath != "" ||
		externals[0].DefinitionPath != "" || externals[0].DefinitionReposPath != "lib" ||
		externals[0].OperativeRevision != 1 || externals[0].PegRevision != 2 {
		t.Fatalf("externals = %#v", externals)
	}
	ignored := filepath.Join(root, "ignored")
	ignoredDatabase, err := Checkout(ctx, session, ignored, 2, UpdateOptions{Depth: svn.DepthInfinity, IgnoreExternals: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, ignoredDatabase)
	externals, err = ignoredDatabase.Externals(ctx)
	if err != nil || len(externals) != 0 {
		t.Fatalf("ignored externals = %#v, error = %v", externals, err)
	}
}

type failingRestoreSession struct {
	ra.Session
	failTarget string
	restoreErr error
}

func (s *failingRestoreSession) Reparent(ctx context.Context, targetURL string) error {
	if targetURL == s.failTarget {
		return s.restoreErr
	}
	return s.Session.Reparent(ctx, targetURL)
}

func TestUpdatePropagatesReparentRestoreError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://restore", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"dir": inmem.Directory(map[string]*inmem.Node{"f": inmem.File([]byte("one\n"))}),
	})})
	baseSession, err := repo.Open("memory://restore")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, baseSession)
	root := filepath.Join(t.TempDir(), "wc")
	db, err := Checkout(ctx, baseSession, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)

	// Updating dir/f anchors at dir (memory://restore/dir), so Update reparents
	// away from memory://restore and must restore memory://restore on exit.
	wantErr := errors.New("reparent restore timed out")
	wrapped := &failingRestoreSession{
		Session:    baseSession,
		failTarget: "memory://restore",
		restoreErr: wantErr,
	}
	if _, err := db.Update(ctx, wrapped, filepath.Join(root, "dir", "f"), 1, UpdateOptions{Depth: svn.DepthInfinity}); !errors.Is(err, wantErr) {
		t.Fatalf("Update err = %v, want %v", err, wantErr)
	}
}
