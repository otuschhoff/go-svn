package wc

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestStatusUnversionedDirectoryInLargeWorkingCopy(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	if _, err := db.sql.ExecContext(t.Context(), `UPDATE NODES SET presence='normal' WHERE local_relpath=''`); err != nil {
		t.Fatal(err)
	}
	for i := range statusParallelThreshold {
		addBaseDirectory(t, db, fmt.Sprintf("d%d", i))
		if err := os.Mkdir(filepath.Join(db.RootPath(), fmt.Sprintf("d%d", i)), workingDirectoryMode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(db.RootPath(), "new", "below"), workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := db.Status(t.Context(), db.RootPath(), StatusOptions{Depth: svn.DepthInfinity}, func(s *Status) error {
		if s.NodeStatus != StatusNormal {
			got = append(got, string(s.NodeStatus)+" "+s.RelativePath)
		}
		return nil
	}); err != nil || !slices.Equal(got, []string{"unversioned new"}) {
		t.Fatalf("status %q: %v", got, err)
	}
}

func addBaseDirectory(t *testing.T, db *Database, name string) {
	t.Helper()
	parent := filepath.ToSlash(filepath.Dir(name))
	if parent == "." {
		parent = ""
	}
	if _, err := db.sql.ExecContext(t.Context(), `INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties)
		VALUES (?, ?, 0, ?, 1, ?, 0, 'normal', 'dir', '()')`, db.wcID, name, parent, "trunk/"+name); err != nil {
		t.Fatal(err)
	}
}

// A file renamed only in case is missing, also where the file system still finds it.
func TestStatusNameInOtherCase(t *testing.T) {
	t.Parallel()
	for _, extra := range []int{0, statusParallelThreshold} {
		t.Run(fmt.Sprint(extra), func(t *testing.T) {
			t.Parallel()
			db := createTestWorkingCopy(t)
			defer testutil.Close(t, db)
			if _, err := db.sql.ExecContext(t.Context(), `UPDATE NODES SET presence='normal' WHERE local_relpath=''`); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Dir", "Dir/Sub", "same", "other"} {
				addBaseDirectory(t, db, name)
			}
			for i := range extra {
				addBaseDirectory(t, db, fmt.Sprintf("d%d", i))
				if err := os.Mkdir(filepath.Join(db.RootPath(), fmt.Sprintf("d%d", i)), workingDirectoryMode); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"dir", "dir/Sub", "same", "OTHER"} {
				if err := os.Mkdir(filepath.Join(db.RootPath(), name), workingDirectoryMode); err != nil {
					t.Fatal(err)
				}
			}
			got := map[string]StatusKind{}
			if err := db.Status(t.Context(), db.RootPath(), StatusOptions{Depth: svn.DepthInfinity}, func(s *Status) error {
				got[s.RelativePath] = s.NodeStatus
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]StatusKind{"Dir": StatusMissing, "Dir/Sub": StatusMissing, "dir": StatusUnversioned, "other": StatusMissing, "OTHER": StatusUnversioned} {
				if got[name] != want {
					t.Errorf("%s: %q, want %q", name, got[name], want)
				}
			}
			if s, ok := got["same"]; ok && s != StatusNormal {
				t.Errorf("same: %q", s)
			}
		})
	}
}
