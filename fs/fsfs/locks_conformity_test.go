package fsfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// TestLockBatchAndUnlockBatchConformity verifies upstream libsvn_fs_fs/lock.c
// invariants for coalesced LockBatch and UnlockBatch:
//   - Nil/empty/canceled/invalid-owner parameter guards.
//   - Per-target partial failures (directory, nonexistent path with/without
//     revision, stale revision, revision > HEAD, already locked without steal,
//     invalid token, wrong unlock token, wrong unlock owner) succeed on sibling
//     valid targets in the same batch while reporting exact SVN error codes.
//   - Ancestor lock-index digest files (/, /trunk, /trunk/sub) contain every
//     active leaf digest once, are NOT rewritten when stealing an already-indexed
//     lock (lock.c:add_to_digest mtime preservation), and are removed cleanly
//     when the last descendant lock is unlocked unless a lock record also exists.
//   - Digest file permissions inherit db/current's mode bits on POSIX
//     (lock.c:write_digest_file -> svn_io_copy_perms).
func TestLockBatchAndUnlockBatchConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var nilFS *FS
	if _, err := nilFS.LockBatch(ctx, nil, "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.LockBatch = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.UnlockBatch(ctx, nil, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.UnlockBatch = %v, want ErrIncorrectParams", err)
	}

	filesystem, err := Create(ctx, filepath.Join(t.TempDir(), "fs"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.Close() })

	// Empty batches succeed as no-ops.
	if res, bErr := filesystem.LockBatch(ctx, nil, "alice", "", time.Time{}, false); bErr != nil || res != nil {
		t.Fatalf("LockBatch(empty) = (%v, %v), want (nil, nil)", res, bErr)
	}
	if errs, bErr := filesystem.UnlockBatch(ctx, nil, false); bErr != nil || errs != nil {
		t.Fatalf("UnlockBatch(empty) = (%v, %v), want (nil, nil)", errs, bErr)
	}

	mkLock := func(p, tok string, rev svn.Revnum, check, dav bool) fsapi.BatchLockTarget {
		var t fsapi.BatchLockTarget
		t.Path, t.Token, t.Revision, t.CheckRevision, t.DAVComment = p, tok, rev, check, dav
		return t
	}
	mkUnlock := func(p, tok string) fsapi.BatchUnlockTarget {
		var t fsapi.BatchUnlockTarget
		t.Path, t.Token = p, tok
		return t
	}

	// Canceled context returns context.Canceled directly (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, bErr := filesystem.LockBatch(canceled, []fsapi.BatchLockTarget{mkLock("/a", "opaquelocktoken:1", 0, false, false)}, "alice", "", time.Time{}, false); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("LockBatch(canceled) = %v, want context.Canceled", bErr)
	}
	if _, bErr := filesystem.UnlockBatch(canceled, []fsapi.BatchUnlockTarget{mkUnlock("/a", "opaquelocktoken:1")}, false); !errors.Is(bErr, context.Canceled) {
		t.Fatalf("UnlockBatch(canceled) = %v, want context.Canceled", bErr)
	}

	// Invalid batch-level owner or comment with NUL byte fails upfront.
	for _, bad := range []struct {
		owner, comment string
	}{
		{"", "ok"},
		{"al\x00ice", "ok"},
		{"alice", "bad\x00comment"},
	} {
		if _, bErr := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{mkLock("/a", "opaquelocktoken:1", 0, false, false)}, bad.owner, bad.comment, time.Time{}, false); !errors.Is(bErr, svn.ErrIncorrectParams) {
			t.Fatalf("LockBatch(owner=%q, comment=%q) = %v, want ErrIncorrectParams", bad.owner, bad.comment, bErr)
		}
	}

	// Seed r1 (/trunk/sub/a.txt, b.txt, exp.txt) and r2 (modify b.txt so CreatedRev=2).
	txn1, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Root, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/trunk", "/trunk/sub"} {
		if err = r1Root.MakeDir(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/trunk/sub/a.txt", "/trunk/sub/b.txt", "/trunk/sub/exp.txt"} {
		if err = r1Root.MakeFile(ctx, f); err != nil {
			t.Fatal(err)
		}
		if err = r1Root.ApplyText(ctx, f, strings.NewReader("v1\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txn2, err := filesystem.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Root, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Root.ApplyText(ctx, "/trunk/sub/b.txt", strings.NewReader("v2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = txn2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		if err = os.Chmod(filepath.Join(filesystem.path, "db", "current"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-create an already-expired lock on /trunk/sub/exp.txt; LockBatch must
	// replace it without requiring steal=true.
	past := time.Now().UTC().Add(-time.Hour)
	if _, err = filesystem.Lock(ctx, "/trunk/sub/exp.txt", "opaquelocktoken:expired", "bob", "old", past, false); err != nil {
		t.Fatal(err)
	}

	// Execute a mixed batch with valid and invalid targets.
	batchTargets := []fsapi.BatchLockTarget{
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:a1", 1, true, true),
		mkLock("/trunk/sub", "opaquelocktoken:dir", 2, true, false),                             // ErrFSNotFile
		mkLock("/trunk/sub/missing.txt", "opaquelocktoken:m1", 2, true, false),                  // ErrFSOutOfDate (valid rev)
		mkLock("/trunk/sub/missing2.txt", "opaquelocktoken:m2", svn.InvalidRevnum, true, false), // ErrFSNotFound
		mkLock("/trunk/sub/b.txt", "opaquelocktoken:stale", 1, true, false),                     // ErrFSOutOfDate (created=2 > 1)
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:future", 99, true, false),                   // ErrFSNoSuchRevision
		mkLock("/", "opaquelocktoken:root", 2, true, false),                                     // ErrIncorrectParams
		mkLock("/trunk/sub/b.txt", "bad\x00tok", 2, true, false),                                // ErrIncorrectParams
		mkLock("/trunk/sub/b.txt", "opaquelocktoken:b1", 2, true, false),                        // OK
		mkLock("/trunk/sub/exp.txt", "opaquelocktoken:exp-new", 1, true, false),                 // OK (replaces expired)
	}
	res, err := filesystem.LockBatch(ctx, batchTargets, "alice", "batch comment", time.Time{}, false)
	if err != nil {
		t.Fatalf("LockBatch: %v", err)
	}
	wantCodes := []svn.Code{
		0,
		svn.ErrFSNotFile,
		svn.ErrFSOutOfDate,
		svn.ErrFSNotFound,
		svn.ErrFSOutOfDate,
		svn.ErrFSNoSuchRevision,
		svn.ErrIncorrectParams,
		svn.ErrIncorrectParams,
		0,
		0,
	}
	for i, want := range wantCodes {
		if want == 0 {
			if res[i].Err != nil || res[i].Lock == nil {
				t.Fatalf("target[%d] (%s) = (%v, %v), want lock", i, batchTargets[i].Path, res[i].Lock, res[i].Err)
			}
			continue
		}
		if !errors.Is(res[i].Err, want) {
			t.Fatalf("target[%d] (%s) err = %v, want %v", i, batchTargets[i].Path, res[i].Err, want)
		}
	}
	if !res[0].Lock.IsDAVComment || res[8].Lock.IsDAVComment {
		t.Fatalf("DAVComment propagation mismatch: a=%v b=%v", res[0].Lock.IsDAVComment, res[8].Lock.IsDAVComment)
	}

	// Verify POSIX permission inheritance from db/current (0640).
	if runtime.GOOS != "windows" {
		leafInfo, statErr := os.Stat(filesystem.lockPath(lockDigest("/trunk/sub/a.txt")))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if gotPerm := leafInfo.Mode().Perm(); gotPerm != 0o640 {
			t.Fatalf("leaf lock file perm = %04o, want 0640", gotPerm)
		}
	}

	// Verify GetLocks at all depths sees all 3 active locks.
	allLocks, err := filesystem.GetLocks(ctx, "/trunk", svn.DepthInfinity)
	if err != nil || len(allLocks) != 3 {
		t.Fatalf("GetLocks(/trunk, infinity) = (%v, %v), want 3 locks", allLocks, err)
	}

	// Verify stealing an already-locked path skips rewriting ancestor index files
	// (lock.c:add_to_digest origCount == newCount optimization).
	rootIdxPath := filesystem.lockPath(lockDigest("/"))
	backdate := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err = os.Chtimes(rootIdxPath, backdate, backdate); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(rootIdxPath)
	if err != nil {
		t.Fatal(err)
	}
	stealRes, err := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{
		mkLock("/trunk/sub/a.txt", "opaquelocktoken:a2", 2, true, false),
	}, "bob", "stolen", time.Time{}, true)
	if err != nil || stealRes[0].Err != nil {
		t.Fatalf("steal LockBatch = (%v, %v)", stealRes, err)
	}
	afterInfo, err := os.Stat(rootIdxPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("stealing already-indexed lock rewrote root index (mtime %v -> %v)", beforeInfo.ModTime(), afterInfo.ModTime())
	}

	// UnlockBatch with partial failures (wrong owner, wrong token, missing lock)
	// unlocks valid targets and leaves failed targets intact.
	aliceCtx := fsaccess.WithUser(ctx, "alice")
	unlockErrs, err := filesystem.UnlockBatch(aliceCtx, []fsapi.BatchUnlockTarget{
		mkUnlock("/trunk/sub/a.txt", "opaquelocktoken:a2"),        // owned by bob -> ErrFSLockOwnerMismatch
		mkUnlock("/trunk/sub/b.txt", "opaquelocktoken:wrong"),     // wrong token -> ErrFSNoSuchLock
		mkUnlock("/trunk/sub/b.txt", "opaquelocktoken:b1"),        // OK
		mkUnlock("/trunk/sub/exp.txt", "opaquelocktoken:exp-new"), // OK
	}, false)
	if err != nil {
		t.Fatalf("UnlockBatch: %v", err)
	}
	if !errors.Is(unlockErrs[0], svn.ErrFSLockOwnerMismatch) {
		t.Fatalf("unlock[0] = %v, want ErrFSLockOwnerMismatch", unlockErrs[0])
	}
	if !errors.Is(unlockErrs[1], svn.ErrFSNoSuchLock) {
		t.Fatalf("unlock[1] = %v, want ErrFSNoSuchLock", unlockErrs[1])
	}
	if unlockErrs[2] != nil || unlockErrs[3] != nil {
		t.Fatalf("unlock[2..3] = (%v, %v), want nil", unlockErrs[2], unlockErrs[3])
	}

	// Break remaining lock on a.txt and verify all ancestor index files are removed.
	breakErrs, err := filesystem.UnlockBatch(ctx, []fsapi.BatchUnlockTarget{
		{Path: "/trunk/sub/a.txt"},
	}, true)
	if err != nil || breakErrs[0] != nil {
		t.Fatalf("break UnlockBatch = (%v, %v)", breakErrs, err)
	}
	for _, anc := range []string{"/", "/trunk", "/trunk/sub"} {
		if _, statErr := os.Stat(filesystem.lockPath(lockDigest(anc))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected empty ancestor index %s to be removed, stat=%v", anc, statErr)
		}
	}

	// Verify lock.c:delete_from_digest edge case: if a digest file holds BOTH a
	// lock ("path") and "children", removing the last child preserves the lock!
	hybridDigest := lockDigest("/trunk/sub")
	hybridProps := svn.Props{
		"path":           []byte("/trunk/sub"),
		"token":          []byte("opaquelocktoken:hybrid"),
		"owner":          []byte("alice"),
		"comment":        []byte(""),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
		"children":       []byte(lockDigest("/trunk/sub/a.txt") + "\n"),
	}
	if err = writeLockFile(filesystem.lockPath(hybridDigest), hybridProps, 0o644); err != nil {
		t.Fatal(err)
	}
	if err = updateLockIndexBatch(filesystem.lockPath(hybridDigest), []string{lockDigest("/trunk/sub/a.txt")}, false, 0o644); err != nil {
		t.Fatal(err)
	}
	rawHybrid, err := os.ReadFile(filesystem.lockPath(hybridDigest))
	if err != nil {
		t.Fatalf("hybrid digest file unexpectedly deleted: %v", err)
	}
	parsedHybrid, err := hashfile.Read(strings.NewReader(string(rawHybrid)))
	if err != nil || string(parsedHybrid["path"]) != "/trunk/sub" || parsedHybrid["children"] != nil {
		t.Fatalf("unexpected hybrid props after child removal: %v (err=%v)", parsedHybrid, err)
	}
}

func TestLockBatchConcurrentContention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	filesystem, err := Create(ctx, filepath.Join(t.TempDir(), "fs"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.Close() })

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	const files = 8
	for i := range files {
		p := fmt.Sprintf("/dir/f%d.txt", i)
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, strings.NewReader("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Race 6 goroutines trying to LockBatch the same 8 files without steal:
	// serialized under write-lock, every file must have exactly 1 winner and 5 ErrFSPathAlreadyLocked losers.
	const workers = 6
	var wins [files]int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			targets := make([]fsapi.BatchLockTarget, files)
			for i := range files {
				targets[i] = fsapi.BatchLockTarget{
					Path:          fmt.Sprintf("/dir/f%d.txt", i),
					Token:         fmt.Sprintf("opaquelocktoken:w%d-f%d", w, i),
					Revision:      1,
					CheckRevision: true,
				}
			}
			res, bErr := filesystem.LockBatch(ctx, targets, fmt.Sprintf("user%d", w), "race", time.Time{}, false)
			if bErr != nil {
				t.Errorf("worker %d LockBatch err: %v", w, bErr)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for i, r := range res {
				if r.Err == nil {
					wins[i]++
				} else if !errors.Is(r.Err, svn.ErrFSPathAlreadyLocked) {
					t.Errorf("worker %d file %d unexpected err: %v", w, i, r.Err)
				}
			}
		})
	}
	wg.Wait()
	for i, w := range wins {
		if w != 1 {
			t.Fatalf("file %d had %d lock winners, want 1", i, w)
		}
	}
}
