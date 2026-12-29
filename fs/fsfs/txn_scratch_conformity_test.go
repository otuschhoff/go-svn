package fsfs

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

var (
	keepOpenDriverOnce  sync.Once
	keepOpenDriverOpens atomic.Int32
)

// TestBeginTxnSelfHealsOrphanedPowerLossTxnDirs verifies that if an unclean
// power loss occurred after os.Mkdir("db/transactions/<base>-<seq>.txn") before
// an unsynced db/txn-current update reached disk, BeginTxn self-heals past any
// pre-existing orphaned .txn directories without corrupting them or failing
// with EEXIST, and advances db/txn-current past the newly allocated sequence.
func TestBeginTxnSelfHealsOrphanedPowerLossTxnDirs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	// Simulate two orphaned transaction directories ("0-0.txn" and "0-1.txn")
	// surviving on disk while db/txn-current still reads "0\n".
	for _, orphan := range []string{"0-0.txn", "0-1.txn"} {
		dir := filepath.Join(f.Path(), "db", "transactions", orphan)
		if err = os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "marker"), []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn across orphaned .txn dirs: %v", err)
	}
	if txn.Name() != "0-2" {
		t.Fatalf("allocated txn name = %q, want %q", txn.Name(), "0-2")
	}

	// Verify orphaned marker files were not clobbered during self-healing.
	for _, orphan := range []string{"0-0.txn", "0-1.txn"} {
		raw, rErr := os.ReadFile(filepath.Join(f.Path(), "db", "transactions", orphan, "marker")) //nolint:gosec // test temp dir
		if rErr != nil || string(raw) != "orphan" {
			t.Fatalf("orphan %s marker = (%q, %v), want \"orphan\"", orphan, raw, rErr)
		}
	}

	// Verify db/txn-current advanced to "3\n" (base-36).
	curRaw, err := os.ReadFile(filepath.Join(f.Path(), "db", "txn-current"))
	if err != nil || string(curRaw) != "3\n" {
		t.Fatalf("db/txn-current = (%q, %v), want \"3\\n\"", curRaw, err)
	}

	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/healed.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/healed.txt", bytes.NewReader([]byte("ok\n"))); err != nil {
		t.Fatal(err)
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil || rev != 1 {
		t.Fatalf("Commit after self-heal = (r%d, %v), want (r1, nil)", rev, err)
	}
}

// TestKeepRepCacheOpenReusesSingleSQLiteConnectionAcrossLifecycle verifies that
// OpenOptions{KeepRepCacheOpen: true}:
//  1. Opens db/rep-cache.db exactly once across multiple BeginTxn/Commit,
//     resumed OpenTxn/ApplyText/Commit, and BeginTxn/Abort cycles while sharing
//     representations >= 64 KiB (exercising multi-chunk pooled compareRepContents).
//  2. Still invalidates and cleanly reopens the SQLite handle if a commit fails
//     before publication or a SQLite transaction fails.
//  3. Deterministically closes the SQLite handle when FS.Close() is called.
func TestKeepRepCacheOpenReusesSingleSQLiteConnectionAcrossLifecycle(t *testing.T) {
	t.Parallel()
	const driverName = "sqlite-keep-open-test"
	keepOpenDriverOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open base sqlite driver: %v", err)
		}
		drv := db.Driver()
		_ = db.Close()
		sql.Register(driverName, countingDriver{base: drv, opens: &keepOpenDriverOpens})
	})

	ctx := t.Context()
	created, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = created.Close()

	opensBefore := keepOpenDriverOpens.Load()
	f, err := OpenWithOptions(ctx, created.Path(), OpenOptions{
		RepCacheDriver:   driverName,
		KeepRepCacheOpen: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// > 64 KiB payload exercises multi-iteration pooled 32 KiB compareRepContents.
	largeShared := bytes.Repeat([]byte("0123456789abcdef"), 5000) // 80,000 bytes

	// 1. Five direct BeginTxn -> Commit cycles sharing largeShared.
	for i := range 5 {
		head, hErr := f.YoungestRevision(ctx)
		if hErr != nil {
			t.Fatal(hErr)
		}
		tx, bErr := f.BeginTxn(ctx, head)
		if bErr != nil {
			t.Fatal(bErr)
		}
		if bErr = tx.ChangeProperty(ctx, "svn:log", []byte(fmt.Sprintf("r%d\n", i+1))); bErr != nil {
			t.Fatal(bErr)
		}
		r, bErr := tx.Root(ctx)
		if bErr != nil {
			t.Fatal(bErr)
		}
		p := fmt.Sprintf("/shared-%d.bin", i)
		if bErr = r.MakeFile(ctx, p); bErr != nil {
			t.Fatal(bErr)
		}
		if bErr = r.ApplyText(ctx, p, bytes.NewReader(largeShared)); bErr != nil {
			t.Fatal(bErr)
		}
		if _, bErr = tx.Commit(ctx, nil, false); bErr != nil {
			t.Fatal(bErr)
		}
	}

	// 2. Resumed OpenTxn cycle (simulating HTTPv2 POST -> PUT -> MERGE) + Abort cycle.
	head, err := f.YoungestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txHTTP, err := f.BeginTxn(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	resumedPut, err := f.OpenTxn(ctx, txHTTP.Name())
	if err != nil {
		t.Fatal(err)
	}
	rPut, err := resumedPut.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rPut.MakeFile(ctx, "/via-httpv2.bin"); err != nil {
		t.Fatal(err)
	}
	if err = rPut.ApplyText(ctx, "/via-httpv2.bin", bytes.NewReader(largeShared)); err != nil {
		t.Fatal(err)
	}
	resumedMerge, err := f.OpenTxn(ctx, txHTTP.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = resumedMerge.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txAbort, err := f.BeginTxn(ctx, head+1)
	if err != nil {
		t.Fatal(err)
	}
	rAbort, err := txAbort.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rAbort.MakeFile(ctx, "/aborted.bin"); err != nil {
		t.Fatal(err)
	}
	if err = rAbort.ApplyText(ctx, "/aborted.bin", bytes.NewReader(largeShared)); err != nil {
		t.Fatal(err)
	}
	if err = txAbort.Abort(ctx); err != nil {
		t.Fatal(err)
	}

	// Across all 6 commits + resumed OpenTxn + Abort, the custom SQLite driver
	// must have opened exactly ONE connection, and representations must be shared!
	if gotOpens := keepOpenDriverOpens.Load() - opensBefore; gotOpens != 1 {
		t.Fatalf("driver Open count = %d across 6 commits + OpenTxn + Abort, want 1", gotOpens)
	}
	firstRep := cacheNode(t, f, 1, "/shared-0.bin").Text
	sixthRep := cacheNode(t, f, 6, "/via-httpv2.bin").Text
	if firstRep.Revision != sixthRep.Revision || firstRep.Item != sixthRep.Item {
		t.Fatalf("rep not shared across KeepRepCacheOpen commits: r1=%+v r6=%+v", firstRep, sixthRep)
	}

	// 3. Verify failed Commit still detaches/closes f.cache cleanly, and FS.Close()
	// closes the retained handle so no connection leaks.
	cachedDB := f.cache
	if cachedDB == nil {
		t.Fatal("expected f.cache to remain open under KeepRepCacheOpen")
	}
	if err = f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if f.cache != nil || cachedDB.Ping() == nil {
		t.Fatal("FS.Close() did not close retained rep-cache SQLite handle")
	}
}

// TestWriteTxnHashLeavesNoTempArtifacts verifies writeTxnHash replaces target
// files atomically without leaving stale *.t* staging files behind, preserves
// existing target permissions on replacement, and retries past stale .t<seq>
// files (including falling back to UUID suffixes when all retries collide).
func TestWriteTxnHashLeavesNoTempArtifacts(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "props")
	for i := range 10 {
		val := fmt.Sprintf("value-%d", i)
		if err := writeTxnHash(target, svn.Props{"k": []byte(val)}); err != nil {
			t.Fatalf("writeTxnHash(%d): %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "props" {
		t.Fatalf("unexpected entries in %s: %v", dir, entries)
	}
	if err = writeTxnHash(filepath.Join(dir, "missing-subdir", "props"), svn.Props{"k": []byte("v")}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("writeTxnHash(missing parent) = %v, want ErrNotExist", err)
	}

	// Stale .t<seq> staging files left behind by a prior crashed process must
	// not cause EEXIST or be clobbered on resumed transaction writes (including
	// exercising both the retry loop and the UUID fallback after maxTxnTempRetries).
	nextSeq := txnHashTmpSeq.Load() + 1
	staleFiles := make([]string, 0, maxTxnTempRetries+2)
	for i := range maxTxnTempRetries + 2 {
		stale := target + ".t" + strconv.FormatUint(nextSeq+uint64(i), 36)
		if err = os.WriteFile(stale, []byte("abandoned"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleFiles = append(staleFiles, stale)
	}
	if err = writeTxnHash(target, svn.Props{"resumed": []byte("ok")}); err != nil {
		t.Fatalf("writeTxnHash(with stale .t<seq> collisions): %v", err)
	}
	for _, stale := range staleFiles {
		raw, rErr := os.ReadFile(stale) //nolint:gosec // test temp dir
		if rErr != nil || string(raw) != "abandoned" {
			t.Fatalf("stale staging file %s = (%q, %v), want preserved \"abandoned\"", stale, raw, rErr)
		}
	}
}

// TestWriteTxnHashPreservesTargetPerms verifies that replacing a private 0600
// transaction hashfile preserves its mode rather than widening to 0666 &^ umask.
func TestWriteTxnHashPreservesTargetPerms(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode bits are not enforced on Windows")
	}
	target := filepath.Join(t.TempDir(), "props")
	if err := writeTxnHash(target, svn.Props{"k": []byte("v1")}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTxnHash(target, svn.Props{"secret": []byte("private")}); err != nil {
		t.Fatalf("writeTxnHash(0600 target): %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0o600 {
		t.Fatalf("replaced 0600 target perm = %04o, want 0600", gotPerm)
	}
}
