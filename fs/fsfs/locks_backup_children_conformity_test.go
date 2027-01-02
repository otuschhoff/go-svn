package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLockChildrenDigestValidationAndUppercaseCanonicalization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "lock-children-validation")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tRoot.MakeDir(ctx, "/dir"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/dir/a.txt"); err != nil {
		t.Fatalf("MakeFile(a): %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/dir/b.txt"); err != nil {
		t.Fatalf("MakeFile(b): %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	lk, err := fsys.Lock(ctx, "/dir/a.txt", "", "alice", "lock-a", time.Time{}, false)
	if err != nil {
		t.Fatalf("Lock(/dir/a.txt): %v", err)
	}

	// 1. Corrupt children digest in /dir/a.txt's lock file is rejected by
	// GetLock, GetLocks, Lock(steal), and Unlock(breakLock).
	leafDigest := lockDigest("/dir/a.txt")
	leafPath := fsys.lockPath(leafDigest)
	origLeaf := testutil.ReadFile(t, leafPath)
	if err = writeLockFile(leafPath, svn.Props{
		"path":           []byte("/dir/a.txt"),
		"token":          []byte(lk.Token),
		"owner":          []byte("alice"),
		"comment":        []byte("lock-a"),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte(svn.FormatDate(lk.CreationDate)),
		"children":       []byte("not-a-valid-32-hex-md5\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(corrupt children): %v", err)
	}
	if _, err = fsys.GetLock(ctx, "/dir/a.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("GetLock(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if _, err = fsys.GetLocks(ctx, "/dir", svn.DepthInfinity); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("GetLocks(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if _, err = fsys.Lock(ctx, "/dir/a.txt", "", "bob", "steal", time.Time{}, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(steal over corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if err = fsys.Unlock(ctx, "/dir/a.txt", lk.Token, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Unlock(corrupt children) = %v, want ErrFSCorrupt", err)
	}
	if err = os.WriteFile(leafPath, origLeaf, 0o600); err != nil {
		t.Fatalf("restore leaf: %v", err)
	}

	// 2. Uppercase MD5 hex in parent index children is canonicalized to lowercase
	// on read (GetLocks, even on case-sensitive filesystems when only uppercase is
	// present) and on disk without creating duplicate entries when locking a
	// sibling or unlocking.
	dirDigest := lockDigest("/dir")
	siblingDigest := lockDigest("/dir/b.txt")
	dirIdxPath := fsys.lockPath(dirDigest)
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(uppercase child): %v", err)
	}
	locksBeforeMutate, err := fsys.GetLocks(ctx, "/dir", svn.DepthInfinity)
	if err != nil || len(locksBeforeMutate) != 1 || locksBeforeMutate["/dir/a.txt"] == nil || locksBeforeMutate["/dir/a.txt"].Token != lk.Token {
		t.Fatalf("GetLocks(uppercase-only parent index before mutate) = (%v, %v), want {/dir/a.txt: %q}", locksBeforeMutate, err, lk.Token)
	}
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n" + leafDigest + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(mixed-case duplicate child): %v", err)
	}
	if _, err = fsys.Lock(ctx, "/dir/b.txt", "", "alice", "lock-b", time.Time{}, false); err != nil {
		t.Fatalf("Lock(/dir/b.txt): %v", err)
	}
	rawDirAfterLock, err := readLockHash(testutil.ReadFile(t, dirIdxPath))
	if err != nil {
		t.Fatalf("readLockHash(dirIdx after Lock): %v", err)
	}
	gotStoredAfterLock := string(rawDirAfterLock["children"])
	if gotStoredAfterLock != strings.ToLower(gotStoredAfterLock) ||
		strings.Count(gotStoredAfterLock, leafDigest) != 1 ||
		strings.Count(gotStoredAfterLock, siblingDigest) != 1 {
		t.Fatalf("raw stored children after Lock = %q, want deduplicated lowercase {%s, %s}", gotStoredAfterLock, leafDigest, siblingDigest)
	}

	// Reseed uppercase leafDigest alongside siblingDigest and verify Unlock removes
	// leafDigest cleanly on disk while leaving only lowercase siblingDigest.
	if err = writeLockFile(dirIdxPath, svn.Props{
		"children": []byte(strings.ToUpper(leafDigest) + "\n" + strings.ToUpper(siblingDigest) + "\n"),
	}, 0o600); err != nil {
		t.Fatalf("writeLockFile(uppercase before Unlock): %v", err)
	}
	if err = fsys.Unlock(ctx, "/dir/a.txt", lk.Token, true); err != nil {
		t.Fatalf("Unlock(/dir/a.txt): %v", err)
	}
	rawDirAfterUnlock, err := readLockHash(testutil.ReadFile(t, dirIdxPath))
	if err != nil {
		t.Fatalf("readLockHash(dirIdx after Unlock): %v", err)
	}
	if gotAfterUnlock, wantAfterUnlock := string(rawDirAfterUnlock["children"]), siblingDigest+"\n"; gotAfterUnlock != wantAfterUnlock {
		t.Fatalf("raw stored children after Unlock = %q, want %q", gotAfterUnlock, wantAfterUnlock)
	}

	// 3. In-root symlink at db/current is not followed by lockReferencePermInRoot
	// or readCurrentPermFromRoots / ensureRepCacheFile.
	if runtime.GOOS == "windows" {
		return
	}
	dbDir := filepath.Join(repoDir, "db")
	curPath := filepath.Join(dbDir, "current")
	curOrig := testutil.ReadFile(t, curPath)
	_ = os.Remove(curPath)
	if err = os.Chmod(filepath.Join(dbDir, "write-lock"), 0o660); err != nil {
		t.Fatalf("Chmod(write-lock): %v", err)
	}
	if err = os.Symlink("write-lock", curPath); err != nil {
		t.Fatalf("Symlink(current -> write-lock): %v", err)
	}
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if gotPerm := lockReferencePermInRoot(dbRoot); gotPerm != txnHashFileMode {
		t.Fatalf("lockReferencePermInRoot(symlink current) = %04o, want fallback %04o", gotPerm, txnHashFileMode)
	}
	_ = os.Remove(filepath.Join(dbDir, "rep-cache.db"))
	if rcErr := ensureRepCacheFile(dbDir, filepath.Join(dbDir, "rep-cache.db")); !errors.Is(rcErr, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(symlink current) = %v, want ErrFSCorrupt", rcErr)
	}
	_ = os.Remove(curPath)
	if err = os.WriteFile(curPath, curOrig, 0o600); err != nil {
		t.Fatalf("restore current: %v", err)
	}
	if !bytes.Equal(testutil.ReadFile(t, curPath), curOrig) {
		t.Fatal("failed to restore current")
	}
}
