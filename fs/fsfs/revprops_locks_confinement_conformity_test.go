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

func TestRevpropSplitPreservesPrivatePermissionsAndConfinesWrites(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun on encodePackedUintInto.
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "revprop-split-perms")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for base := range svn.Revnum(3) {
		tx, bErr := fsys.BeginTxn(ctx, base)
		if bErr != nil {
			t.Fatalf("BeginTxn(%d): %v", base, bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root(%d): %v", base, rErr)
		}
		if mErr := tr.MakeFile(ctx, "/f"+string(rune('1'+base))); mErr != nil {
			t.Fatalf("MakeFile(%d): %v", base, mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatalf("Commit(%d): %v", base, cErr)
		}
	}

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// Synthesize packed revprops shard 0 (r1..r3 -> 1.0) with private 0600 permissions.
	rawProps := make([][]byte, 0, 3)
	for _, rel := range []string{"revprops/0/1", "revprops/0/2", "revprops/0/3"} {
		b, rErr := dbRoot.ReadFile(rel)
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", rel, rErr)
		}
		rawProps = append(rawProps, b)
	}
	packed, err := encodeRevpropPack(1, rawProps, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatalf("encodeRevpropPack: %v", err)
	}
	if err = dbRoot.MkdirAll("revprops/0.pack", 0o750); err != nil {
		t.Fatalf("MkdirAll(0.pack): %v", err)
	}
	if err = dbRoot.WriteFile("revprops/0.pack/1.0", packed, 0o600); err != nil {
		t.Fatalf("WriteFile(1.0): %v", err)
	}
	if err = dbRoot.WriteFile("revprops/0.pack/manifest", []byte("1.0\n1.0\n1.0\n"), 0o640); err != nil {
		t.Fatalf("WriteFile(manifest): %v", err)
	}
	if err = dbRoot.WriteFile("min-unpacked-rev", []byte("4\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(min-unpacked-rev): %v", err)
	}
	seedRevpropSplitFixturePerms(t, dbRoot)

	// Trigger a 3-way split on r2 (> 16 KiB uncompressed RevPropPackSize).
	largeLog := bytes.Repeat([]byte("private-log-line\n"), 1200)
	if err = fsys.ChangeRevisionProp(ctx, 2, "svn:log", largeLog, nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(split r2): %v", err)
	}
	if runtime.GOOS != "windows" {
		for _, chunk := range []string{"revprops/0.pack/1.1", "revprops/0.pack/2.1", "revprops/0.pack/3.1"} {
			st, statErr := dbRoot.Stat(chunk)
			if statErr != nil {
				t.Fatalf("Stat(%s): %v", chunk, statErr)
			}
			if got := st.Mode().Perm(); got != 0o600 {
				t.Fatalf("%s permissions = %04o, want 0600 (never world-readable 0444)", chunk, got)
			}
		}
	}
	gotProps, err := fsys.RevisionProps(ctx, 2)
	if err != nil || !bytes.Equal(gotProps["svn:log"], largeLog) {
		t.Fatalf("RevisionProps(2) after split = (len=%d, err=%v)", len(gotProps["svn:log"]), err)
	}
	if _, splitManifest, rErr := fsys.revpropPathResolved(ctx, 2, true); rErr != nil || len(splitManifest) != 3 || splitManifest[1] != "2.1" {
		t.Fatalf("revpropPathResolved(2) = (%v, %v), want [1.1 2.1 3.1]", splitManifest, rErr)
	}
	verifyZeroModeAndInRootPackSymlinkGuards(t, fsys, repoDir, dbRoot)

	verifyRevpropAndLockSymlinkConfinement(t, fsys, repoDir)

	var buf [packedUintMaxBytes]byte
	allocs := testing.AllocsPerRun(100, func() {
		s := encodePackedUintInto(&buf, 1<<35+12345)
		if len(s) == 0 {
			t.Fatal("empty encoded uint")
		}
	})
	if allocs != 0 {
		t.Fatalf("encodePackedUintInto allocated %.1f objects/op, want 0", allocs)
	}
}

func seedRevpropSplitFixturePerms(t *testing.T, dbRoot *os.Root) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	if err := dbRoot.Chmod("current", 0o640); err != nil {
		t.Fatalf("Chmod(current): %v", err)
	}
	if err := dbRoot.Chmod("revprops/0.pack/1.0", 0o600); err != nil {
		t.Fatalf("Chmod(1.0): %v", err)
	}
	// Pre-seed an unreferenced world-readable 0444 orphan 1.1 chunk from a
	// simulated interrupted split: splitting 1.0 (0600) must overwrite 1.1
	// with 0600 rather than preserving the orphan's 0444 mode.
	if err := dbRoot.WriteFile("revprops/0.pack/1.1", []byte("orphan"), 0o444); err != nil {
		t.Fatalf("WriteFile(orphan 1.1): %v", err)
	}
	if err := dbRoot.Chmod("revprops/0.pack/1.1", 0o444); err != nil {
		t.Fatalf("Chmod(orphan 1.1): %v", err)
	}
}

func verifyRevpropAndLockSymlinkConfinement(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	ctx := t.Context()
	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("secret", []byte("untouched\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(secret): %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret")

	// 1. Loose r0 revprop replaced with escaping symlink -> ChangeRevisionProp fails without touching external file.
	r0Revprop := filepath.Join(repoDir, "db", "revprops", "0", "0")
	_ = os.Remove(r0Revprop)
	if err = os.Symlink(secretPath, r0Revprop); err != nil {
		t.Fatalf("Symlink(r0 revprop): %v", err)
	}
	if err = fsys.ChangeRevisionProp(ctx, 0, "svn:log", []byte("blocked"), nil, true); err == nil {
		t.Fatal("ChangeRevisionProp(0) succeeded across escaping loose revprop symlink")
	}

	// 2. Lock leaf replaced with escaping symlink -> GetLock, Lock(steal), and Unlock(break) fail with ErrFSCorrupt.
	lockTarget := fsys.lockPath(lockDigest("/f1"))
	if err = os.MkdirAll(filepath.Dir(lockTarget), 0o750); err != nil {
		t.Fatalf("MkdirAll(lock shard): %v", err)
	}
	if err = os.Symlink(secretPath, lockTarget); err != nil {
		t.Fatalf("Symlink(lock leaf): %v", err)
	}
	if _, err = fsys.GetLock(ctx, "/f1"); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("GetLock(escaping symlink) = %v, want ErrFSCorrupt not a regular file", err)
	}
	if _, err = fsys.Lock(ctx, "/f1", "", "alice", "steal", time.Time{}, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(escaping symlink) = %v, want ErrFSCorrupt", err)
	}
	if err = fsys.Unlock(ctx, "/f1", "", true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Unlock(escaping symlink) = %v, want ErrFSCorrupt", err)
	}

	// 3. Entire db/locks directory replaced with escaping symlink -> Lock fails with ErrFSCorrupt without writing outside.
	locksDir := filepath.Join(repoDir, "db", "locks")
	_ = os.RemoveAll(locksDir)
	if err = os.Symlink(outsideDir, locksDir); err != nil {
		t.Fatalf("Symlink(db/locks): %v", err)
	}
	if _, err = fsys.Lock(ctx, "/f2", "", "alice", "blocked", time.Time{}, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Lock(symlinked db/locks) = %v, want ErrFSCorrupt", err)
	}

	gotSecret, err := outsideRoot.ReadFile("secret")
	if err != nil || string(gotSecret) != "untouched\n" {
		t.Fatalf("outside secret = %q (err=%v), want untouched", gotSecret, err)
	}
}

func verifyZeroModeAndInRootPackSymlinkGuards(t *testing.T, fsys *FS, repoDir string, dbRoot *os.Root) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	ctx := t.Context()

	// 1. Explicit 0000 mode is applied by both writeLockFile and replaceRevpropInRoot.
	zeroDir := t.TempDir()
	zeroLock := filepath.Join(zeroDir, "locks", "abc", "abcdef0123456789abcdef0123456789")
	if err := writeLockFile(zeroLock, svn.Props{"children": []byte("0123456789abcdef0123456789abcdef\n")}, 0); err != nil {
		t.Fatalf("writeLockFile(perm=0): %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(zeroLock, 0o600) })
	if st, err := os.Stat(zeroLock); err != nil || st.Mode().Perm() != 0 {
		t.Fatalf("writeLockFile(perm=0) mode = %04o (err=%v), want 0000", st.Mode().Perm(), err)
	}

	zeroRoot, err := os.OpenRoot(zeroDir)
	if err != nil {
		t.Fatalf("OpenRoot(zeroDir): %v", err)
	}
	defer func() { _ = zeroRoot.Close() }()
	if _, err = replaceRevpropInRoot(zeroRoot, "zero-revprop", []byte("END\n"), 0, false); err != nil {
		t.Fatalf("replaceRevpropInRoot(perm=0): %v", err)
	}
	t.Cleanup(func() { _ = zeroRoot.Chmod("zero-revprop", 0o600) })
	if st, sErr := zeroRoot.Stat("zero-revprop"); sErr != nil || st.Mode().Perm() != 0 {
		t.Fatalf("replaceRevpropInRoot(perm=0) mode = %04o (err=%v), want 0000", st.Mode().Perm(), sErr)
	}

	// 2. In-root symlinked pack file is rejected with ErrFSCorrupt on split rather than falling back to db/current mode.
	real11, err := dbRoot.ReadFile("revprops/0.pack/1.1")
	if err != nil {
		t.Fatalf("ReadFile(1.1): %v", err)
	}
	if err = dbRoot.WriteFile("revprops/0.pack/backing-1.1", real11, 0o600); err != nil {
		t.Fatalf("WriteFile(backing-1.1): %v", err)
	}
	_ = dbRoot.Remove("revprops/0.pack/1.1")
	if err = os.Symlink("backing-1.1", filepath.Join(repoDir, "db", "revprops", "0.pack", "1.1")); err != nil {
		t.Fatalf("Symlink(in-root 1.1): %v", err)
	}
	if err = fsys.ChangeRevisionProp(ctx, 1, "svn:log", bytes.Repeat([]byte("x"), 20<<10), nil, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ChangeRevisionProp(in-root symlinked pack) = %v, want ErrFSCorrupt", err)
	}
	_ = dbRoot.Remove("revprops/0.pack/1.1")
	if err = dbRoot.WriteFile("revprops/0.pack/1.1", real11, 0o600); err != nil {
		t.Fatalf("restore 1.1: %v", err)
	}
}
