package client_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestUpgradeRejectsIncompleteSchema(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	admin := filepath.Join(root, ".svn")
	if err := mkdirAll(admin); err != nil {
		t.Fatal(err)
	}
	handle, err := sql.Open("sqlite", filepath.Join(admin, "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Exec("PRAGMA user_version = 30"); err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.New(nil).Upgrade(t.Context(), root); !errors.Is(err, svn.ErrWCUpgradeRequired) {
		t.Fatalf("Upgrade error = %v", err)
	}
}

func TestUpgradeEntries(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"xml", "flat"} {
		t.Run(format, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			admin := filepath.Join(root, ".svn")
			if err := os.MkdirAll(filepath.Join(admin, "text-base"), 0o755); err != nil {
				t.Fatal(err)
			}
			write := func(path, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, path), []byte(value), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			entries := "10\n\ndir\n1\nfile:///repo\nfile:///repo" + strings.Repeat("\n", 21) + "uuid\n\f\nf\nfile\n\f\n"
			if format == "xml" {
				entries = `<?xml version="1.0"?><wc-entries><entry name="" kind="dir" revision="1" url="file:///repo" repos="file:///repo" uuid="uuid"/><entry name="f" kind="file"/></wc-entries>`
			}
			write(".svn/entries", entries)
			write("f", "edited")
			write(".svn/text-base/f.svn-base", "base")
			if _, err := wc.Open(ctx, root, wc.Options{}); !errors.Is(err, svn.ErrWCUpgradeRequired) {
				t.Fatalf("before upgrade: %v", err)
			}
			c := client.New(nil)
			write(".svn/log", "unfinished")
			if err := c.Upgrade(ctx, root); !errors.Is(err, svn.ErrWCUnsupportedFormat) {
				t.Fatalf("pending log: %v", err)
			}
			if data, _ := os.ReadFile(filepath.Join(admin, "entries")); string(data) != entries { //nolint:gosec // the test names the file
				t.Fatal("failed conversion changed entries")
			}
			if err := os.Remove(filepath.Join(admin, "log")); err != nil {
				t.Fatal(err)
			}
			if err := c.Upgrade(ctx, root); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(admin, "legacy")); !os.IsNotExist(err) {
				t.Fatalf("obsolete admin backup: %v", err)
			}
			if data, _ := os.ReadFile(filepath.Join(root, "f")); string(data) != "edited" { //nolint:gosec // the test names the file
				t.Fatal("local edit lost")
			}
			if err := c.Revert(ctx, filepath.Join(root, "f"), wc.RevertOptions{}); err != nil {
				t.Fatal(err)
			}
			if data, _ := os.ReadFile(filepath.Join(root, "f")); string(data) != "base" { //nolint:gosec // the test names the file
				t.Fatal("wrong migrated pristine")
			}
		})
	}
}

func TestUpgradeSQLite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	db, err := wc.Create(ctx, root, wc.CreateOptions{RepositoryRoot: "file:///repo", RepositoryUUID: "uuid", Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	name := db.DatabasePath()
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	sqlDB, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	if _, err = sqlDB.Exec(`ALTER TABLE NODES DROP COLUMN inherited_props; PRAGMA user_version=29;
 INSERT INTO actual_node(wc_id,local_relpath,parent_relpath,conflict_old,conflict_working,conflict_new) VALUES(1,'f','','f.r1','f.mine','f.r2');
 INSERT INTO work_queue(work) VALUES(X'2829')`); err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	if err = c.Upgrade(ctx, root); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("pending work: %v", err)
	}
	if _, err = sqlDB.Exec("DELETE FROM work_queue"); err != nil {
		t.Fatal(err)
	}
	if err := c.Upgrade(ctx, root); err != nil {
		t.Fatal(err)
	}
	var conflict string
	if err := sqlDB.QueryRow("SELECT conflict_data FROM actual_node WHERE local_relpath='f'").Scan(&conflict); err != nil || conflict != "((update (() ())) ((text (f.r1 f.mine f.r2))))" {
		t.Fatalf("conflict %q: %v", conflict, err)
	}
}

func mkdirAll(path string) error {
	return os.MkdirAll(path, 0o755)
}
