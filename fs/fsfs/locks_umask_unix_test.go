//go:build unix

package fsfs

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
)

// TestWriteLockFilePreservesCurrentPermsUnderRestrictiveUmask verifies that
// digest and index files inherit db/current's mode bits even when the process
// umask masks group/other bits (matching libsvn_fs_fs/lock.c:write_digest_file
// calling svn_io_copy_perms). Not parallel because syscall.Umask is process-wide.
func TestWriteLockFilePreservesCurrentPermsUnderRestrictiveUmask(t *testing.T) {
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
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/trunk/a.txt", strings.NewReader("hello\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	const wantPerm = os.FileMode(0o640)
	if err = os.Chmod(filepath.Join(filesystem.path, "db", "current"), wantPerm); err != nil {
		t.Fatal(err)
	}

	oldMask := syscall.Umask(0o077)
	defer syscall.Umask(oldMask)

	target := fsapi.BatchLockTarget{Path: "/trunk/a.txt", Revision: 1, CheckRevision: true}
	target.Token = "opaquelocktoken:" + randomUUID()
	res, err := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{target}, "alice", "umask test", time.Time{}, false)
	if err != nil || len(res) != 1 || res[0].Err != nil {
		t.Fatalf("LockBatch under umask 0077 = (%+v, %v)", res, err)
	}

	for _, target := range []string{"/trunk/a.txt", "/trunk", "/"} {
		info, statErr := os.Stat(filesystem.lockPath(lockDigest(target)))
		if statErr != nil {
			t.Fatalf("stat lock digest for %q: %v", target, statErr)
		}
		if got := info.Mode().Perm(); got != wantPerm {
			t.Fatalf("lock digest for %q has perm %04o under umask 0077, want %04o", target, got, wantPerm)
		}
	}
}
