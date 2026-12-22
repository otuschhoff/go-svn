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

func TestMoveMixedRevisions(t *testing.T) {
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	src, dst := filepath.Join(db.RootPath(), "src"), filepath.Join(db.RootPath(), "dst")
	if err := os.MkdirAll(filepath.Join(src, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := db.sql.Exec(`INSERT INTO nodes(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,depth,properties)
VALUES (?, 'src', 0, '', ?, 'trunk/src', 1, 'normal','dir','infinity',X'2829'),
(?, 'src/child', 0, 'src', ?, 'trunk/src/child', 2, 'normal','dir','infinity',X'2829')`, db.wcID, db.repository.ID, db.wcID, db.repository.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MoveWithRevisions(t.Context(), src, dst, false, false, nil); !errors.Is(err, svn.ErrWCMixedRevisions) {
		t.Fatal(err)
	}
	if err := db.MoveWithRevisions(t.Context(), src, dst, false, true, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := db.Info(t.Context(), dst); err != nil || info.MovedFrom != "" || !info.Copied {
		t.Fatal(info, err)
	}
}

func TestLocalOperationsReferenceCompatible(t *testing.T) {
	svnadmin := requireTool(t, "svnadmin")
	svnTool := requireTool(t, "svn")
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	runCommand(t, svnadmin, "create", repository)
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "tracked"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "copy-source"), []byte("copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "move-source"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "move-source", "child"), []byte("move\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "delete-tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "delete-tree", "child"), []byte("delete\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "delete-tree", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "delete-tree", "nested", "child"), []byte("nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(seed, "delete-added"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "delete-added", "base"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repositoryURL := fileURL(t, repository)
	runCommand(t, svnTool, "import", "-q", "-m", "seed", seed, repositoryURL+"/trunk")
	working := filepath.Join(root, "working")
	runCommand(t, svnTool, "checkout", "-q", repositoryURL+"/trunk", working)
	database, openErr := Open(context.Background(), working, Options{Writable: true})
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer testutil.Close(t, database)
	deleteTree := filepath.Join(working, "delete-tree")
	deleteChild := filepath.Join(deleteTree, "child")
	if err := os.WriteFile(deleteChild, []byte("locally modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Delete(context.Background(), deleteTree, DeleteOptions{}); !errors.Is(err, svn.ErrClientModified) {
		t.Fatalf("delete modified tree error = %v", err)
	}
	if contents := testutil.ReadFile(t, deleteChild); string(contents) != "locally modified\n" {
		t.Fatalf("modified child after rejected delete = %q", contents)
	}
	if err := database.Revert(context.Background(), deleteChild, RevertOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetChangelist(context.Background(), deleteChild, "review"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deleteChild, []byte("changelist edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Revert(context.Background(), deleteChild, RevertOptions{}); err != nil {
		t.Fatal(err)
	}
	if info, err := database.Info(context.Background(), deleteChild); err != nil || info.Changelist != "review" {
		t.Fatalf("changelist after revert = %q, error = %v", info.Changelist, err)
	}
	if err := database.SetChangelist(context.Background(), deleteChild, ""); err != nil {
		t.Fatal(err)
	}
	nestedDeleteChild := filepath.Join(deleteTree, "nested", "child")
	if err := os.WriteFile(deleteChild, []byte("direct edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedDeleteChild, []byte("nested edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Revert(context.Background(), deleteTree, RevertOptions{Depth: svn.DepthFiles}); err != nil {
		t.Fatal(err)
	}
	if contents := testutil.ReadFile(t, deleteChild); string(contents) != "delete\n" {
		t.Fatalf("depth-files direct child = %q", contents)
	}
	if contents := testutil.ReadFile(t, nestedDeleteChild); string(contents) != "nested edit\n" {
		t.Fatalf("depth-files nested child = %q", contents)
	}
	if err := database.Revert(context.Background(), deleteTree, RevertOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	deleteAdded := filepath.Join(working, "delete-added")
	addedChild := filepath.Join(deleteAdded, "added")
	if err := os.WriteFile(addedChild, []byte("added\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Add(context.Background(), addedChild, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := database.Delete(context.Background(), deleteAdded, DeleteOptions{}); !errors.Is(err, svn.ErrClientModified) {
		t.Fatalf("delete tree with added child error = %v", err)
	}
	if err := database.Delete(context.Background(), deleteAdded, DeleteOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	var addedRows int
	if err := database.sql.QueryRow(`SELECT COUNT(*) FROM NODES_CURRENT WHERE wc_id=? AND local_relpath=?`, database.wcID, "delete-added/added").Scan(&addedRows); err != nil || addedRows != 0 {
		t.Fatalf("added child rows after forced delete = %d, error = %v", addedRows, err)
	}

	added := filepath.Join(working, "added")
	if err := os.WriteFile(added, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Add(context.Background(), added, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	addedMoved := filepath.Join(working, "added-moved")
	if err := database.Move(context.Background(), added, addedMoved, false); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(working, "newdir")
	if err := database.Mkdir(context.Background(), directory, false); err != nil {
		t.Fatal(err)
	}
	nestedDirectory := filepath.Join(working, "parents", "nested")
	if err := database.Mkdir(context.Background(), nestedDirectory, true); err != nil {
		t.Fatal(err)
	}
	tracked := filepath.Join(working, "tracked")
	if err := database.SetProperty(context.Background(), tracked, "custom", []byte("value"), false); err != nil {
		t.Fatal(err)
	}
	if err := database.SetChangelist(context.Background(), tracked, "review"); err != nil {
		t.Fatal(err)
	}
	if err := database.Delete(context.Background(), tracked, DeleteOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(working, "copied")
	if err := database.Copy(context.Background(), filepath.Join(working, "copy-source"), copied); err != nil {
		t.Fatal(err)
	}
	if st, statErr := os.Stat(copied); statErr != nil || st.Mode().Perm()&0o200 == 0 {
		t.Errorf("copied file not writable: %v %v", st, statErr)
	}
	moved := filepath.Join(working, "moved")
	moveSource := filepath.Join(working, "move-source")
	if err := os.WriteFile(filepath.Join(moveSource, "child"), []byte("locally moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.Move(context.Background(), moveSource, moved, false); err != nil {
		t.Fatal(err)
	}
	if contents := testutil.ReadFile(t, filepath.Join(moved, "child")); string(contents) != "locally moved\n" {
		t.Fatalf("moved child = %q", contents)
	}
	output, err := testutil.SVNCommand(t.Context(), svnTool, "status", working).CombinedOutput()
	if err != nil {
		t.Fatalf("svn status: %v\n%s", err, output)
	}
	status := string(output)
	for _, expected := range []string{"A       " + addedMoved, "A  +    " + copied, "A       " + directory, "A       " + filepath.Dir(nestedDirectory), "A       " + nestedDirectory, "D       " + tracked, "D       " + moveSource, "A  +    " + moved} {
		if !strings.Contains(status, expected) {
			t.Fatalf("svn status missing %q:\n%s", expected, status)
		}
	}
	if err := database.SetChangelist(context.Background(), tracked, ""); err != nil {
		t.Fatal(err)
	}
	if err := database.Revert(context.Background(), working, RevertOptions{Depth: svn.DepthInfinity, RemoveAdded: true}); err != nil {
		t.Fatal(err)
	}
	if output, err := testutil.SVNCommand(t.Context(), svnTool, "status", working).CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("status after revert: %v\n%s", err, output)
	}
}
