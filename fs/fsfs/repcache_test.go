package fsfs

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func cacheCommit(t *testing.T, f *FS, data []byte, paths ...string) svn.Revnum {
	t.Helper()
	ctx := t.Context()
	base, err := f.YoungestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.BeginTxn(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		if err = root.ChangeNodeProp(ctx, p, "key", []byte("value")); err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err = root.FileContents(ctx, p, &got); err != nil || !bytes.Equal(got.Bytes(), data) {
			t.Fatalf("live %s: %v", p, err)
		}
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func cacheNode(t *testing.T, f *FS, rev svn.Revnum, p string) NodeRevision {
	t.Helper()
	root, err := f.RevisionRoot(t.Context(), rev)
	if err != nil {
		t.Fatal(err)
	}
	n, err := root.(*Root).NodeRevisionAt(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRepSharing(t *testing.T) {
	t.Parallel()
	f := concurrentRepo(t)
	data := make([]byte, 256<<10)
	_, _ = rand.NewChaCha8([32]byte{42}).Read(data)
	cacheCommit(t, f, data, "/a", "/b")
	cacheCommit(t, f, data, "/c")
	a := cacheNode(t, f, 1, "/a")
	for _, p := range []string{"/b", "/c"} {
		n := cacheNode(t, f, 2, p)
		for _, pair := range [][2]*Representation{{a.Text, n.Text}, {a.Properties, n.Properties}} {
			if pair[0].Uniquifier == pair[1].Uniquifier {
				t.Error("reused uniquifier")
			}
			if pair[0].Revision != pair[1].Revision || pair[0].Item != pair[1].Item {
				t.Errorf("%s not shared: %+v vs %+v", p, pair[0], pair[1])
			}
		}
	}
	for rev, limit := range map[svn.Revnum]int64{1: int64(len(data)) + 8192, 2: 4096} {
		info, err := os.Stat(f.unpackedRevisionPath(rev))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > limit {
			t.Errorf("r%d grew to %d bytes", rev, info.Size())
		}
	}
}

func TestRepCacheRows(t *testing.T) {
	t.Parallel()
	for _, format := range []int{6, 7, 8} {
		t.Run(strconv.Itoa(format), func(t *testing.T) {
			f, err := Create(t.Context(), filepath.Join(t.TempDir(), "repo"), CreateOptions{Format: format})
			if err != nil {
				t.Fatal(err)
			}
			data := []byte("first")
			cacheCommit(t, f, data, "/a")
			db, err := sql.Open("sqlite", filepath.Join(f.path, "db", "rep-cache.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer testutil.Close(t, db)
			var version, count int
			if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
				t.Fatal(err)
			}
			if version != 1+max(0, format-7) {
				t.Errorf("schema v%d", version)
			}
			if err = db.QueryRow("SELECT COUNT(*) FROM rep_cache").Scan(&count); err != nil || count != 2 {
				t.Fatalf("rows: %d, %v", count, err)
			}
			cacheCommit(t, f, []byte("other"), "/b")
			a := cacheNode(t, f, 1, "/a").Text
			b := cacheNode(t, f, 2, "/b").Text
			tx, err := f.BeginTxn(t.Context(), 2)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { txnOK(t, tx.Abort(t.Context())) }()
			root, err := tx.Root(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("UPDATE rep_cache SET revision=3 WHERE hash=?", a.SHA1); err != nil {
				t.Fatal(err)
			}
			if err = root.ApplyText(t.Context(), "/a", bytes.NewReader(data)); !errors.Is(err, svn.ErrFSCorrupt) {
				t.Fatalf("future rep: %v", err)
			}
			if _, err = db.Exec("UPDATE rep_cache SET revision=?, offset=?, size=? WHERE hash=?", b.Revision, b.Item, b.Length, a.SHA1); err != nil {
				t.Fatal(err)
			}
			if err = root.ApplyText(t.Context(), "/a", bytes.NewReader(data)); !errors.Is(err, svn.ErrFSAmbiguousChecksumRep) {
				t.Fatalf("false hit: %v", err)
			}
			if _, err = db.Exec("UPDATE rep_cache SET expanded_size=22 WHERE hash=?", a.SHA1); err != nil {
				t.Fatal(err)
			}
			if err = root.ApplyText(t.Context(), "/a", bytes.NewReader(data)); err != nil || tx.(*Transaction).protoSize == 0 {
				t.Fatalf("size mismatch should be a miss: %v", err)
			}
		})
	}
}

func TestRepCacheLifetime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	path := filepath.Join(f.path, "db", "rep-cache.db")
	checkIdle := func() {
		t.Helper()
		if f.cache != nil {
			t.Fatal("idle filesystem retained rep-cache")
		}
		txnOK(t, os.Rename(path, path+".old"))
		txnOK(t, os.Rename(path+".old", path))
	}
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	root, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, root.MakeFile(ctx, "/a"))
	txnOK(t, root.ApplyText(ctx, "/a", bytes.NewBufferString("one")))
	db := f.cache
	txnOK(t, root.ApplyText(ctx, "/a", bytes.NewBufferString("two")))
	if db == nil || db != f.cache || db.Stats().OpenConnections != 1 {
		t.Fatal("expected one connection across transaction edits")
	}
	_, err = tx.Commit(ctx, nil, false)
	txnOK(t, err)
	checkIdle()
	if db.Ping() == nil {
		t.Fatal("commit detached but did not close rep-cache")
	}

	tx, err = f.BeginTxn(ctx, 1)
	txnOK(t, err)
	resumed, err := f.OpenTxn(ctx, tx.Name())
	txnOK(t, err)
	root, err = resumed.Root(ctx)
	txnOK(t, err)
	txnOK(t, root.ApplyText(ctx, "/a", bytes.NewBufferString("two")))
	checkIdle()
	txnOK(t, resumed.Abort(ctx))

	tx, err = f.BeginTxn(ctx, 1)
	txnOK(t, err)
	root, err = tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, root.ApplyText(ctx, "/a", bytes.NewBufferString("three")))
	txnOK(t, tx.Abort(ctx))
	checkIdle()
}

func TestRepCachePublication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	tx, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/a"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/a", bytes.NewBufferString("pending")); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.path, "db", "rep-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	checkEmpty := func() {
		t.Helper()
		var count int
		if scanErr := db.QueryRow("SELECT COUNT(*) FROM rep_cache").Scan(&count); scanErr != nil || count != 0 {
			t.Fatalf("unexpected rows: %d, %v", count, scanErr)
		}
	}
	checkEmpty()
	// Fail just before publication, after the commit builder collected its reps.
	if err = os.Mkdir(f.unpackedRevisionPath(1), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err == nil {
		t.Fatal("expected revision rename to fail")
	}
	checkEmpty()
	if f.cache != nil {
		t.Fatal("failed commit retained rep-cache")
	}
	if err = os.Remove(f.unpackedRevisionPath(1)); err != nil {
		t.Fatal(err)
	}
	// A cache write error is post-commit and must not roll back the revision.
	if _, err = db.Exec("CREATE TRIGGER reject BEFORE INSERT ON rep_cache BEGIN SELECT RAISE(FAIL, 'rejected'); END"); err != nil {
		t.Fatal(err)
	}
	if rev, err := tx.Commit(ctx, nil, false); err == nil || rev != 1 {
		t.Fatalf("post-commit: r%d, %v", rev, err)
	}
	if head, err := f.YoungestRevision(ctx); err != nil || head != 1 {
		t.Fatalf("HEAD: r%d, %v", head, err)
	}
	checkEmpty()
}

func TestRepCacheFailedRollback(t *testing.T) {
	t.Parallel()
	f := concurrentRepo(t)
	defer testutil.Close(t, f)
	ctx := t.Context()
	tx := &Transaction{filesystem: f}
	txnOK(t, tx.cacheReps(ctx, nil))
	old := f.cache
	// SQLite aborts the transaction itself, so the explicit rollback fails.
	_, err := old.Exec("CREATE TRIGGER reject BEFORE INSERT ON rep_cache BEGIN SELECT RAISE(ROLLBACK, 'rejected'); END")
	txnOK(t, err)
	if err = tx.cacheReps(ctx, []*Representation{{Revision: 1}}); err == nil || f.cache != nil || old.Ping() == nil {
		t.Fatal("failed rollback did not invalidate connection", err)
	}
	txnOK(t, tx.cacheReps(ctx, nil))
	if f.cache == nil || f.cache == old {
		t.Fatal("cache not reopened")
	}
}

func TestRepCacheConcurrentApache(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnmucc"); err != nil {
		t.Skip(err)
	}
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip(err)
	}
	f := concurrentRepo(t)
	ctx := t.Context()
	cacheCommit(t, f, []byte("common"), "/seed")
	file := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(file, []byte("common"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for j := range 5 {
			target := fmt.Sprintf("file://%s/f0-%d", f.path, j)
			cmd, cmdErr := testutil.SVNCommand(ctx, "svnmucc", "-m", "add", "put", file, target, "propset", "unique", target, target)
			if cmdErr != nil {
				t.Error(cmdErr)
				return
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, out)
				return
			}
		}
	}()
	defer func() { <-done }()
	for j := range 5 {
		cacheCommit(t, f, []byte("common"), fmt.Sprintf("/f1-%d", j))
		cacheCommit(t, f, []byte(strconv.Itoa(j)), fmt.Sprintf("/unique%d", j))
	}
	<-done
	verify, commandErr := testutil.SVNCommand(ctx, "svnadmin", "verify", "-q", f.path)
	txnOK(t, commandErr)
	if out, err := verify.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for i := range 2 {
		for j := range 5 {
			p := fmt.Sprintf("/f%d-%d", i, j)
			if got := cacheNode(t, f, 16, p).Text.Revision; got != 1 {
				t.Errorf("%s uses r%d", p, got)
			}
		}
	}
}

func TestRepSharingDisabled(t *testing.T) {
	t.Parallel()
	if defaultConfig(3).EnableRepSharing {
		t.Error("format 3 must not use rep sharing")
	}
	f := concurrentRepo(t)
	if err := os.WriteFile(filepath.Join(f.path, "db", "fsfs.conf"), []byte("[rep-sharing]\nenable-rep-sharing = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Open(t.Context(), f.path)
	if err != nil {
		t.Fatal(err)
	}
	cacheCommit(t, f, []byte("same"), "/a", "/b")
	if cacheNode(t, f, 1, "/a").Text.Item == cacheNode(t, f, 1, "/b").Text.Item {
		t.Error("shared while disabled")
	}
	if _, err = os.Stat(filepath.Join(f.path, "db", "rep-cache.db")); !os.IsNotExist(err) {
		t.Errorf("unexpected cache: %v", err)
	}
}

type countingDriver struct {
	base  driver.Driver
	opens *atomic.Int32
}

func (d countingDriver) Open(name string) (driver.Conn, error) {
	d.opens.Add(1)
	return d.base.Open(name)
}

var (
	customDriverOnce  sync.Once
	customDriverOpens atomic.Int32
)

func TestRepCacheCustomDriver(t *testing.T) {
	t.Parallel()
	const customName = "sqlite-custom-repcache-test"
	customDriverOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open default sqlite driver: %v", err)
		}
		drv := db.Driver()
		_ = db.Close()
		sql.Register(customName, countingDriver{base: drv, opens: &customDriverOpens})
	})

	ctx := t.Context()
	created := concurrentRepo(t)
	_ = created.Close()

	before := customDriverOpens.Load()
	f, err := OpenWithOptions(ctx, created.path, OpenOptions{RepCacheDriver: customName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	cacheCommit(t, f, []byte("shared-via-custom-driver"), "/a")
	cacheCommit(t, f, []byte("shared-via-custom-driver"), "/b")
	if customDriverOpens.Load() == before {
		t.Fatal("expected custom rep-cache driver to be opened")
	}
	a, b := cacheNode(t, f, 1, "/a").Text, cacheNode(t, f, 2, "/b").Text
	if a.Revision != b.Revision || a.Item != b.Item {
		t.Fatalf("representations not shared via custom driver: %+v vs %+v", a, b)
	}

	const missing = "nonexistent-sqlite-driver"
	reader, err := OpenWithOptions(ctx, created.path, OpenOptions{RepCacheDriver: missing})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if _, err = reader.BeginTxn(ctx, 2); !errors.Is(err, svn.ErrSQLiteError) {
		t.Errorf("BeginTxn: got %v, want ErrSQLiteError", err)
	}
	rev, err := reader.YoungestRevision(ctx)
	if err != nil || rev != 2 {
		t.Fatalf("youngest revision: %d, %v", rev, err)
	}
	entries, err := os.ReadDir(filepath.Join(created.path, "db", "transactions"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty transactions directory: %v, %v", entries, err)
	}
	root, err := reader.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err = root.FileContents(ctx, "/a", &got); err != nil || got.String() != "shared-via-custom-driver" {
		t.Fatalf("read /a: %q, %v", got.String(), err)
	}

	writer, err := Open(ctx, created.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	tx, err := writer.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.MakeFile(ctx, "/pending"); err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.ApplyText(ctx, "/pending", bytes.NewBufferString("uncommitted")); err != nil {
		t.Fatal(err)
	}
	resumed, err := reader.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err = resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got.Reset()
	if err = txnRoot.FileContents(ctx, "/pending", &got); err != nil || got.String() != "uncommitted" {
		t.Fatalf("read /pending: %q, %v", got.String(), err)
	}
	if rev, err = resumed.Commit(ctx, nil, false); rev.IsValid() || !errors.Is(err, svn.ErrSQLiteError) {
		t.Fatalf("Commit: got %d, %v, want invalid revision and ErrSQLiteError", rev, err)
	}
	if rev, err = reader.YoungestRevision(ctx); err != nil || rev != 2 {
		t.Fatalf("youngest revision after failed commit: %d, %v", rev, err)
	}
	if err = resumed.Abort(ctx); err != nil {
		t.Fatal(err)
	}

	if err = os.WriteFile(filepath.Join(created.path, "db", "fsfs.conf"), []byte("[rep-sharing]\nenable-rep-sharing = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	disabled, err := Open(ctx, created.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disabled.Close() }()
	disabled.repCacheDriver = missing
	cacheCommit(t, disabled, []byte("without sharing"), "/c")
}
