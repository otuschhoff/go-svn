package wc

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFormat32StatusWithoutPristineFile(t *testing.T) {
	database := createTestWorkingCopy(t)
	root := database.RootPath()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha1Checksum, md5Checksum, size, checksumErr := checksumsForFile(file)
	if checksumErr != nil {
		t.Fatal(checksumErr)
	}
	if err := database.installPristine(context.Background(), file, sha1Checksum, md5Checksum, size); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.Exec(`INSERT INTO NODES (wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties, checksum, changed_revision)
		VALUES (?, 'file', 0, '', ?, 'trunk/file', 1, 'normal', 'file', X'2829', ?, 1)`, database.wcID, database.repository.ID, sha1Checksum.Serialize()); err != nil {
		t.Fatal(err)
	}
	hexValue := sha1Checksum.Hex()
	if err := os.Remove(filepath.Join(root, ".svn", "pristine", hexValue[:2], hexValue+".svn-base")); err != nil {
		t.Fatal(err)
	}
	if _, err := database.sql.Exec(upgrade32 + "UPDATE SETTINGS SET store_pristine=0; UPDATE PRISTINE SET hydrated=0;"); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, database)
	database, err := Open(context.Background(), root, Options{AllowFormat32: true})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	if err := os.WriteFile(file, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var status *Status
	if err := database.Status(context.Background(), file, StatusOptions{Depth: svn.DepthEmpty, Verbose: true}, func(value *Status) error { status = value; return nil }); err != nil {
		t.Fatal(err)
	}
	if status == nil || status.TextStatus != StatusModified {
		t.Fatalf("format 32 status = %#v", status)
	}
}

func TestDamagedDatabase(t *testing.T) {
	for name, code := range map[string]svn.Code{"missing": svn.ErrWCCorrupt, "corrupt": svn.ErrWCCorrupt, "empty": svn.ErrSQLiteError} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			db, err := Create(t.Context(), root, CreateOptions{RepositoryRoot: "file:///repo", RepositoryUUID: "uuid"})
			if err != nil {
				t.Fatal(err)
			}
			testutil.Close(t, db)
			switch name {
			case "missing":
				err = os.Remove(db.path)
			case "empty":
				err = os.Truncate(db.path, 0)
			default:
				err = os.WriteFile(db.path, []byte("not a database file"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Open(t.Context(), root, Options{}); !errors.Is(err, code) {
				t.Fatalf("open: %v", err)
			}
		})
	}
}

func TestCleanupLocked(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	db, err := Create(ctx, root, CreateOptions{RepositoryRoot: "file:///repo", RepositoryUUID: "uuid"})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if _, err := db.AcquireLock(ctx, root, -1); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "unversioned")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.CleanupWithOptions(ctx, CleanupOptions{RemoveUnversioned: true}); !errors.Is(err, svn.ErrWCLocked) {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteDSNForWindowsDrive(t *testing.T) {
	got := sqliteDSNForOS(`C:\Users\runner\working\.svn\wc.db`, "rwc", "windows")
	if got != "file:///C:/Users/runner/working/.svn/wc.db?mode=rwc" {
		t.Fatalf("DSN = %q", got)
	}
}

func TestOpenDatabaseFormat(t *testing.T) {
	for _, test := range []struct {
		format int
		want   error
	}{{30, svn.ErrWCUpgradeRequired}, {31, nil}, {32, nil}, {33, svn.ErrWCUnsupportedFormat}} {
		databasePath := filepath.Join(t.TempDir(), "wc.db")
		handle, openErr := sql.Open("sqlite", databasePath)
		if openErr != nil {
			t.Fatal(openErr)
		}
		if _, err := handle.Exec("PRAGMA user_version = " + strconv.Itoa(test.format)); err != nil {
			t.Fatal(err)
		}
		if err := handle.Close(); err != nil {
			t.Fatal(err)
		}
		database, err := OpenDatabase(context.Background(), databasePath, Options{})
		if !errors.Is(err, test.want) {
			t.Fatalf("format %d error = %v, want %v", test.format, err, test.want)
		}
		if database != nil {
			if database.Format() != test.format {
				t.Fatalf("format = %d, want %d", database.Format(), test.format)
			}
			testutil.Close(t, database)
		}
	}
}

func TestOpenDatabaseFormat32Writable(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "wc.db")
	handle, openErr := sql.Open("sqlite", databasePath)
	if openErr != nil {
		t.Fatal(openErr)
	}
	if _, err := handle.Exec("PRAGMA user_version = 32"); err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	database, err := OpenDatabase(context.Background(), databasePath, Options{AllowFormat32: true})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, database)
	database, err = OpenDatabase(context.Background(), databasePath, Options{AllowFormat32: true, Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, database)
}

func TestOpenReferenceWorkingCopy(t *testing.T) {
	svn, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn is not installed")
	}
	svnadmin, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin is not installed")
	}
	repositoryPath := filepath.Join(t.TempDir(), "repository")
	workingPath := filepath.Join(t.TempDir(), "working")
	if output, err := exec.Command(svnadmin, "create", repositoryPath).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, output)
	}
	if output, err := exec.Command(svn, "checkout", "--quiet", fileURL(t, repositoryPath), workingPath).CombinedOutput(); err != nil {
		t.Fatalf("svn checkout: %v\n%s", err, output)
	}
	database, err := OpenDatabase(context.Background(), filepath.Join(workingPath, ".svn", "wc.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, database)
	if database.Format() != CurrentFormat {
		t.Fatalf("format = %d, want %d", database.Format(), CurrentFormat)
	}
	for name, want := range map[string]string{"foreign_keys": "0", "locking_mode": "normal", "journal_mode": "delete", "synchronous": "1", "temp_store": "2", "busy_timeout": "10000", "query_only": "1"} {
		var got string
		if err := database.sql.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("PRAGMA %s = %q, want %q", name, got, want)
		}
	}
	var caseInsensitive int
	if err := database.sql.QueryRow("SELECT 'a' LIKE 'A'").Scan(&caseInsensitive); err != nil {
		t.Fatal(err)
	}
	if caseInsensitive != 0 {
		t.Fatal("case_sensitive_like pragma was not applied")
	}
}
