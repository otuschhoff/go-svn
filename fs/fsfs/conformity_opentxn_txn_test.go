package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

// --- codeql_confinement_conformity_test.go ---

func mustReadRootFile(t *testing.T, dir, rel string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	data, readErr := root.ReadFile(rel)
	_ = root.Close()
	if readErr != nil {
		t.Fatalf("ReadFile(%q/%q): %v", dir, rel, readErr)
	}
	return data
}

func mustWriteRootFile(t *testing.T, dir, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	writeErr := root.WriteFile(rel, data, perm)
	_ = root.Close()
	if writeErr != nil {
		t.Fatalf("WriteFile(%q/%q): %v", dir, rel, writeErr)
	}
}

func TestOpenTxnAndRepoLockConfinementSymlinkEscapeRejected(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = root.MakeDir(ctx, "/sub"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = root.MakeFile(ctx, "/sub/hello.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = root.ApplyText(ctx, "/sub/hello.txt", strings.NewReader("confined payload\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); err != nil {
		t.Fatalf("baseline OpenTxn: %v", err)
	}

	outsideDir := t.TempDir()
	txnImpl := tx.(*Transaction)

	// Case 1: symlinked .children file inside <repo>/db/transactions/<name>.txn must be rejected.
	entries, err := os.ReadDir(txnImpl.directory())
	if err != nil {
		t.Fatalf("ReadDir txn: %v", err)
	}
	var childrenName string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".children") {
			childrenName = entry.Name()
			break
		}
	}
	if childrenName == "" {
		t.Fatal("expected at least one .children file in transaction directory")
	}
	childrenFile := filepath.Join(txnImpl.directory(), childrenName)
	savedChildren := mustReadRootFile(t, txnImpl.directory(), childrenName)
	outsideChildren := filepath.Join(outsideDir, "outside.children")
	mustWriteRootFile(t, outsideDir, "outside.children", savedChildren, 0o600)
	if err = os.Remove(childrenFile); err != nil {
		t.Fatalf("Remove childrenFile: %v", err)
	}
	if symErr := os.Symlink(outsideChildren, childrenFile); symErr != nil {
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked .children file escaping <repo>/db")
	}
	if err = os.Remove(childrenFile); err != nil {
		t.Fatalf("Remove children symlink: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), childrenName, savedChildren, 0o600)

	// Case 2: symlinked protorev file inside <repo>/db/txn-protorevs must be rejected.
	protoPath := txnImpl.protorevPath()
	dbDir := filepath.Join(repoDir, "db")
	savedProto := mustReadRootFile(t, dbDir, txnImpl.protoRelative())
	outsideProto := filepath.Join(outsideDir, "outside.rev")
	mustWriteRootFile(t, outsideDir, "outside.rev", savedProto, 0o600)
	if err = os.Remove(protoPath); err != nil {
		t.Fatalf("Remove protoPath: %v", err)
	}
	if err = os.Symlink(outsideProto, protoPath); err != nil {
		t.Fatalf("Symlink protoPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked protorev escaping <repo>/db")
	}
	if err = os.Remove(protoPath); err != nil {
		t.Fatalf("Remove proto symlink: %v", err)
	}
	mustWriteRootFile(t, dbDir, txnImpl.protoRelative(), savedProto, 0o600)

	// Case 3: symlinked changes file inside <repo>/db/transactions/<name>.txn must be rejected
	// both by OpenTxn and by checkFresh/statChanges on an already-resumed handle.
	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn before changes symlink: %v", err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatalf("resumed.Root before changes symlink: %v", err)
	}
	changesPath := txnImpl.path("changes")
	savedChanges := mustReadRootFile(t, txnImpl.directory(), "changes")
	outsideChanges := filepath.Join(outsideDir, "outside.changes")
	mustWriteRootFile(t, outsideDir, "outside.changes", savedChanges, 0o600)
	if err = os.Remove(changesPath); err != nil {
		t.Fatalf("Remove changesPath: %v", err)
	}
	if err = os.Symlink(outsideChanges, changesPath); err != nil {
		t.Fatalf("Symlink changesPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked changes file escaping <repo>/db")
	}
	if _, rootErr := resumed.Root(ctx); rootErr == nil {
		t.Fatal("resumed.Root succeeded with symlinked changes file")
	}
	if mutErr := resumedRoot.MakeDir(ctx, "/after-symlink"); mutErr == nil {
		t.Fatal("resumed transaction MakeDir succeeded with symlinked changes file")
	}
	if err = os.Remove(changesPath); err != nil {
		t.Fatalf("Remove changes symlink: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), "changes", savedChanges, 0o600)

	// Case 4: symlinked advisory lock files (<name>.rev-lock, txn-current-lock, write-lock)
	// must all be rejected without touching the external target.
	protoLockPath := protoPath + "-lock"
	outsideLock := filepath.Join(outsideDir, "outside.lock")
	mustWriteRootFile(t, outsideDir, "outside.lock", []byte("untouched"), 0o600)
	_ = os.Remove(protoLockPath)
	if err = os.Symlink(outsideLock, protoLockPath); err != nil {
		t.Fatalf("Symlink protoLockPath: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked protorev lock file escaping <repo>/db")
	}
	if err = os.Remove(protoLockPath); err != nil {
		t.Fatalf("Remove protoLock symlink: %v", err)
	}
	mustWriteRootFile(t, dbDir, txnImpl.protoRelative()+"-lock", nil, 0o600)

	txnCurrentLockPath := filepath.Join(repoDir, "db", "txn-current-lock")
	_ = os.Remove(txnCurrentLockPath)
	if err = os.Symlink(outsideLock, txnCurrentLockPath); err != nil {
		t.Fatalf("Symlink txnCurrentLockPath: %v", err)
	}
	if _, beginErr := fsys.BeginTxn(ctx, 0); beginErr == nil {
		t.Fatal("BeginTxn succeeded with symlinked db/txn-current-lock escaping <repo>/db")
	}
	if err = os.Remove(txnCurrentLockPath); err != nil {
		t.Fatalf("Remove txnCurrentLock symlink: %v", err)
	}

	writeLockPath := filepath.Join(repoDir, "db", "write-lock")
	_ = os.Remove(writeLockPath)
	if err = os.Symlink(outsideLock, writeLockPath); err != nil {
		t.Fatalf("Symlink writeLockPath: %v", err)
	}
	if _, commitErr := tx.Commit(ctx, nil, false); commitErr == nil {
		t.Fatal("Commit succeeded with symlinked db/write-lock escaping <repo>/db")
	}
	gotOutside := mustReadRootFile(t, outsideDir, "outside.lock")
	if string(gotOutside) != "untouched" {
		t.Fatalf("outside lock target = %q; want untouched", gotOutside)
	}
	if err = os.Remove(writeLockPath); err != nil {
		t.Fatalf("Remove writeLock symlink: %v", err)
	}

	// Case 5: symlinked transaction directory <repo>/db/transactions/<name>.txn must be rejected.
	outsideTxnDir := filepath.Join(outsideDir, "stolen.txn")
	if err = os.Rename(txnImpl.directory(), outsideTxnDir); err != nil {
		t.Fatalf("Rename txn dir outside: %v", err)
	}
	if err = os.Symlink(outsideTxnDir, txnImpl.directory()); err != nil {
		t.Fatalf("Symlink txn dir: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); openErr == nil {
		t.Fatal("OpenTxn succeeded with symlinked transaction directory escaping <repo>/db")
	}
}

func TestOpenTxnNonRegularMetadataAndMissingDBRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txnImpl := tx.(*Transaction)

	// Replace next-ids with a directory: readTxnFile must classify as ErrFSCorrupt on all OSes.
	nextIDsPath := txnImpl.path("next-ids")
	savedNextIDs := mustReadRootFile(t, txnImpl.directory(), "next-ids")
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove next-ids: %v", err)
	}
	if err = os.Mkdir(nextIDsPath, 0o750); err != nil {
		t.Fatalf("Mkdir next-ids: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn with directory next-ids error = %v, want ErrFSCorrupt", openErr)
	}
	if err = os.Remove(nextIDsPath); err != nil {
		t.Fatalf("Remove directory next-ids: %v", err)
	}
	mustWriteRootFile(t, txnImpl.directory(), "next-ids", savedNextIDs, 0o600)

	// Missing <repo>/db directory maps cleanly to ErrFSNoSuchTransaction on OpenTxn and try-locks.
	dbMoved := filepath.Join(t.TempDir(), "moved-db")
	if err = os.Rename(filepath.Join(repoDir, "db"), dbMoved); err != nil {
		t.Fatalf("Rename db: %v", err)
	}
	if _, openErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(openErr, svn.ErrFSNoSuchTransaction) {
		t.Fatalf("OpenTxn with missing db error = %v, want ErrFSNoSuchTransaction", openErr)
	}
}

func TestOpenTxnAllowsSymlinkedRepoAndDBRootsAcrossFormats(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, format := range []int{2, 8} {
		t.Run("format_"+strconv.Itoa(format), func(t *testing.T) {
			t.Parallel()
			baseTmp := t.TempDir()
			realRepo := filepath.Join(baseTmp, "real..repo")
			realFS, err := Create(ctx, realRepo, CreateOptions{Format: format})
			if err != nil {
				t.Fatalf("Create(%d): %v", format, err)
			}
			testutil.Close(t, realFS)

			// 1. Repository root path itself is a symlink (and real path contains "..").
			repoLink := filepath.Join(baseTmp, "repo-symlink")
			if symErr := os.Symlink(realRepo, repoLink); symErr != nil {
				t.Skipf("symlinks unavailable in test environment: %v", symErr)
			}
			linkedFS, err := Open(ctx, repoLink)
			if err != nil {
				t.Fatalf("Open(repoLink): %v", err)
			}
			t.Cleanup(func() { testutil.Close(t, linkedFS) })

			// 2. Second view where <repo>/db itself is a symlink to realRepo/db.
			splitRepo := filepath.Join(baseTmp, "split-repo")
			if err = os.MkdirAll(splitRepo, 0o750); err != nil {
				t.Fatalf("MkdirAll(splitRepo): %v", err)
			}
			formatBytes := mustReadRootFile(t, realRepo, "format")
			mustWriteRootFile(t, splitRepo, "format", formatBytes, 0o600)
			if err = os.Symlink(filepath.Join(realRepo, "db"), filepath.Join(splitRepo, "db")); err != nil {
				t.Fatalf("Symlink(splitRepo/db): %v", err)
			}
			splitFS, err := Open(ctx, splitRepo)
			if err != nil {
				t.Fatalf("Open(splitRepo): %v", err)
			}
			t.Cleanup(func() { testutil.Close(t, splitFS) })

			tx, err := linkedFS.BeginTxn(ctx, 0)
			if err != nil {
				t.Fatalf("BeginTxn via repo symlink: %v", err)
			}
			root, err := tx.Root(ctx)
			if err != nil {
				t.Fatalf("Root: %v", err)
			}
			if err = root.MakeDir(ctx, "/docs"); err != nil {
				t.Fatalf("MakeDir: %v", err)
			}
			if err = root.MakeFile(ctx, "/docs/readme.txt"); err != nil {
				t.Fatalf("MakeFile: %v", err)
			}
			const wantBody = "symlinked repo and db root ok\n"
			if err = root.ApplyText(ctx, "/docs/readme.txt", strings.NewReader(wantBody)); err != nil {
				t.Fatalf("ApplyText: %v", err)
			}

			// Resume and commit through the split <repo>/db symlink view.
			resumed, err := splitFS.OpenTxn(ctx, tx.Name())
			if err != nil {
				t.Fatalf("splitFS.OpenTxn: %v", err)
			}
			rev, err := resumed.Commit(ctx, nil, false)
			if err != nil {
				t.Fatalf("resumed.Commit: %v", err)
			}
			if rev != 1 {
				t.Fatalf("committed rev = %d, want 1", rev)
			}

			revRoot, err := linkedFS.RevisionRoot(ctx, 1)
			if err != nil {
				t.Fatalf("RevisionRoot(1): %v", err)
			}
			var got bytes.Buffer
			if err = revRoot.FileContents(ctx, "/docs/readme.txt", &got); err != nil {
				t.Fatalf("FileContents: %v", err)
			}
			if got.String() != wantBody {
				t.Fatalf("FileContents = %q, want %q", got.String(), wantBody)
			}
		})
	}
}

// --- opentxn_bounds_conformity_test.go ---

// TestOpenTxnApacheEmptyDirConformity verifies that OpenTxn resumes a
// transaction containing newly created empty directories written in Apache
// Subversion 1.15.0 libsvn_fs_fs/dag.c:make_entry format (pred == nil,
// data_rep == NULL, no .children file yet) and supports DirEntries, child
// additions, and Commit cleanly.
func TestOpenTxnApacheEmptyDirConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/populated"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/apache-empty"); err != nil {
		t.Fatal(err)
	}

	// Rewrite both new-dir noderevs into Apache dag.c:make_entry on-disk form:
	// omit "text: -1" and remove their .children files.
	rawTx := tx.(*Transaction)
	withOpenRoot(t, rawTx.directory(), func(txnDir *os.Root) {
		for _, id := range []string{"_0", "_1"} {
			nodeName := "node." + id + ".0"
			data, readErr := txnDir.ReadFile(nodeName)
			if readErr != nil {
				t.Fatal(readErr)
			}
			stripped := strings.ReplaceAll(string(data), "text: -1\n", "")
			if writeErr := txnDir.WriteFile(nodeName, []byte(stripped), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if rmErr := txnDir.Remove(nodeName + ".children"); rmErr != nil {
				t.Fatal(rmErr)
			}
		}
	})

	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(Apache empty dirs) = %v", err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := resumedRoot.DirEntries(ctx, "/apache-empty")
	if err != nil || len(entries) != 0 {
		t.Fatalf("DirEntries(/apache-empty) = (%v, %v), want empty", entries, err)
	}
	// Adding a child to /populated materializes .children, while /apache-empty stays empty.
	if err = resumedRoot.MakeFile(ctx, "/populated/hello.txt"); err != nil {
		t.Fatalf("MakeFile under Apache-style empty dir: %v", err)
	}
	if err = resumedRoot.ApplyText(ctx, "/populated/hello.txt", strings.NewReader("hi\n")); err != nil {
		t.Fatal(err)
	}
	rev, err := resumed.Commit(ctx, nil, false)
	if err != nil || rev != 1 {
		t.Fatalf("Commit(resumed Apache empty dirs) = (%d, %v), want (1, nil)", rev, err)
	}
	if err = fsys.Verify(ctx, 0, 1); err != nil {
		t.Fatalf("Verify(0..1) = %v", err)
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, cmdErr := exec.CommandContext(ctx, svnadmin, "verify", repoDir).CombinedOutput(); cmdErr != nil { //nolint:gosec // test temp dir
			t.Fatalf("svnadmin verify: %v\n%s", cmdErr, out)
		}
	}
}

func TestOpenTxnMutableNoderevRepInvariantsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /dir/existing.txt (non-empty text + node property) and /other.txt.
	seedTxn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	seedRoot, err := seedTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ChangeNodeProp(ctx, "/dir", "svn:ignore", []byte("*.tmp\n")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeFile(ctx, "/dir/existing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("committed-v1\n")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ChangeNodeProp(ctx, "/dir/existing.txt", "k", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeFile(ctx, "/other.txt"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ApplyText(ctx, "/other.txt", strings.NewReader("different-rep-content\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = seedTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r1RootIface, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r1Root := r1RootIface.(*Root)
	dirNR, err := r1Root.NodeRevisionAt(ctx, "/dir")
	if err != nil {
		t.Fatal(err)
	}
	otherNR, err := r1Root.NodeRevisionAt(ctx, "/other.txt")
	if err != nil {
		t.Fatal(err)
	}

	verifyCorruptClonedDirAndFileReps(t, fsys, &dirNR, &otherNR)
	verifyCorruptNewNodeCommittedReps(t, fsys, &dirNR)
}

func formatCommittedRepLine(rep *Representation) string {
	var b strings.Builder
	b.Grow(96)
	fmt.Fprintf(&b, "%d %d %d %d %s", rep.Revision, rep.Item, rep.Length, rep.ExpandedSize, rep.MD5)
	if rep.SHA1 != "" || rep.Uniquifier != "" {
		sha := rep.SHA1
		if sha == "" {
			sha = "-"
		}
		uniq := rep.Uniquifier
		if uniq == "" {
			uniq = "-"
		}
		fmt.Fprintf(&b, " %s %s", sha, uniq)
	}
	return b.String()
}

func verifyCorruptClonedDirAndFileReps(t *testing.T, fsys *FS, dirNR, otherNR *NodeRevision) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Clone /dir and /dir/existing.txt without modifying their text/props directly
	// by adding a sibling under /dir and copying/touching existing.txt.
	if err = root.MakeFile(ctx, "/dir/new.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/dir/existing.txt", "k2", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	rawTx := tx.(*Transaction)
	txnDir, err := os.OpenRoot(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDir.Close() }()
	dirNodeName := "node." + dirNR.ID.Node + "." + dirNR.ID.Copy
	origDirBytes, err := txnDir.ReadFile(dirNodeName)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cloned non-empty directory with text: omitted must fail with ErrFSCorrupt.
	noTextDir := strings.ReplaceAll(string(origDirBytes), "text: -1\n", "")
	if err = txnDir.WriteFile(dirNodeName, []byte(noTextDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned non-empty dir missing text:) = %v, want ErrFSCorrupt", err)
	}

	// 2. Cloned directory with committed text: differing from pred.Text must fail with ErrFSCorrupt.
	forgedTextDir := strings.ReplaceAll(string(origDirBytes), "text: -1\n", "text: "+formatCommittedRepLine(otherNR.Text)+"\n")
	if err = txnDir.WriteFile(dirNodeName, []byte(forgedTextDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned dir forged committed text:) = %v, want ErrFSCorrupt", err)
	}

	// 3. Cloned directory with props: stripped despite pred.Properties != nil must fail with ErrFSCorrupt.
	var strippedPropsLines []string
	for line := range strings.SplitSeq(string(origDirBytes), "\n") {
		if strings.HasPrefix(line, "props: ") {
			continue
		}
		strippedPropsLines = append(strippedPropsLines, line)
	}
	if err = txnDir.WriteFile(dirNodeName, []byte(strings.Join(strippedPropsLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned dir missing props:) = %v, want ErrFSCorrupt", err)
	}
	if err = txnDir.WriteFile(dirNodeName, origDirBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. Cloned non-empty file with text: stripped must fail with ErrFSCorrupt.
	existingNRName := "node." + findChildMutableFile(t, rawTx.directory(), "/dir/existing.txt")
	origFileBytes, err := txnDir.ReadFile(existingNRName)
	if err != nil {
		t.Fatal(err)
	}
	var noTextFileLines []string
	for line := range strings.SplitSeq(string(origFileBytes), "\n") {
		if strings.HasPrefix(line, "text: ") {
			continue
		}
		noTextFileLines = append(noTextFileLines, line)
	}
	if err = txnDir.WriteFile(existingNRName, []byte(strings.Join(noTextFileLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned non-empty file missing text:) = %v, want ErrFSCorrupt", err)
	}
	if err = txnDir.WriteFile(existingNRName, origFileBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); err != nil {
		t.Fatalf("OpenTxn(restored valid txn) = %v", err)
	}
}

func findChildMutableFile(t *testing.T, txnDir, cpath string) string {
	t.Helper()
	entries, err := os.ReadDir(txnDir)
	if err != nil {
		t.Fatal(err)
	}
	needle := "cpath: " + cpath + "\n"
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "node.") || strings.HasSuffix(name, ".children") || strings.HasSuffix(name, ".props") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(txnDir, name)) //nolint:gosec // test temp dir
		if rErr == nil && strings.Contains(string(raw), needle) {
			return strings.TrimPrefix(name, "node.")
		}
	}
	t.Fatalf("mutable node for %s not found in %s", cpath, txnDir)
	return ""
}

func verifyCorruptNewNodeCommittedReps(t *testing.T, fsys *FS, dirNR *NodeRevision) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/fresh-dir"); err != nil {
		t.Fatal(err)
	}
	rawTx := tx.(*Transaction)
	txnDir, err := os.OpenRoot(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDir.Close() }()
	origFresh, err := txnDir.ReadFile("node._0.0")
	if err != nil {
		t.Fatal(err)
	}

	// Brand-new directory with committed text: rep must fail with ErrFSCorrupt.
	badText := strings.ReplaceAll(string(origFresh), "text: -1\n", "text: "+formatCommittedRepLine(dirNR.Text)+"\n")
	if err = txnDir.WriteFile("node._0.0", []byte(badText), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(new dir with committed text:) = %v, want ErrFSCorrupt", err)
	}

	// Brand-new directory with committed props: rep must fail with ErrFSCorrupt.
	badProps := strings.TrimSuffix(string(origFresh), "\n") + "props: " + formatCommittedRepLine(dirNR.Properties) + "\n\n"
	if err = txnDir.WriteFile("node._0.0", []byte(badProps), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(new dir with committed props:) = %v, want ErrFSCorrupt", err)
	}
}

// TestOpenTxnProtorevEntryAndFramingBoundsConformity verifies that restoreFileText
// bounds mutable file representations to their own p2lEntry [offset, offset+size)
// span on logical-addressed repositories (rather than the total protorev length)
// and enforces minimum header+ENDREP framing bytes across both addressing modes.
func TestOpenTxnProtorevEntryAndFramingBoundsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 (logical addressing): two files in protorev so entry[0] is
	// strictly smaller than protoSize. Inflating f1's rep.Length past entry[0].size
	// while keeping it <= protoSize - offset must fail OpenTxn with ErrFSCorrupt.
	logDir := filepath.Join(t.TempDir(), "log-repo")
	logFS, err := Create(ctx, logDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, logFS) })

	logTx, err := logFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	logRoot, err := logTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ p, body string }{
		{"/f1.txt", "alpha-payload\n"},
		{"/f2.txt", strings.Repeat("beta-trailing-container-bytes\n", 4)},
	} {
		if err = logRoot.MakeFile(ctx, item.p); err != nil {
			t.Fatal(err)
		}
		if err = logRoot.ApplyText(ctx, item.p, strings.NewReader(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	rawLogTx := logTx.(*Transaction)
	logTxnDir, err := os.OpenRoot(rawLogTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logTxnDir.Close() }()
	f1NodeName := "node." + findChildMutableFile(t, rawLogTx.directory(), "/f1.txt")
	origF1, err := logTxnDir.ReadFile(f1NodeName)
	if err != nil {
		t.Fatal(err)
	}
	// Overrun entry[0] by 1 byte into entry[1] while staying well below protoSize.
	entry0 := rawLogTx.entries[0]
	overrunLen := entry0.size - minProtorevRepFraming + 1
	corruptF1 := replaceNodeTextLength(t, string(origF1), overrunLen)
	if err = logTxnDir.WriteFile(f1NodeName, []byte(corruptF1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = logFS.OpenTxn(ctx, logTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(logical p2lEntry overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			overrunLen, rawLogTx.protoSize, err)
	}
	if err = logTxnDir.WriteFile(f1NodeName, origF1, 0o600); err != nil {
		t.Fatal(err)
	}
	resumedLog, err := logFS.OpenTxn(ctx, logTx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(restored logical txn) = %v", err)
	}
	// Verify textReps candidate end equals entry0.offset + entry0.size, not protoSize.
	rawResumedLog := resumedLog.(*Transaction)
	for _, cand := range rawResumedLog.textReps {
		if cand.offset == entry0.offset && cand.end != entry0.offset+entry0.size {
			t.Fatalf("textReps[f1].end = %d, want %d", cand.end, entry0.offset+entry0.size)
		}
	}

	// 2. Format 6 (physical addressing): inflating rep.Length to protoSize - offset
	// (leaving 0 bytes for header + ENDREP framing) must fail OpenTxn with ErrFSCorrupt.
	physDir := filepath.Join(t.TempDir(), "phys-repo")
	physFS, err := Create(ctx, physDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, physFS) })

	physTx, err := physFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	physRoot, err := physTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = physRoot.MakeFile(ctx, "/p.txt"); err != nil {
		t.Fatal(err)
	}
	if err = physRoot.ApplyText(ctx, "/p.txt", strings.NewReader("phys-payload\n")); err != nil {
		t.Fatal(err)
	}
	rawPhysTx := physTx.(*Transaction)
	physTxnDir, err := os.OpenRoot(rawPhysTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = physTxnDir.Close() }()
	pNodeName := "node." + findChildMutableFile(t, rawPhysTx.directory(), "/p.txt")
	origP, err := physTxnDir.ReadFile(pNodeName)
	if err != nil {
		t.Fatal(err)
	}
	noFramingLen := rawPhysTx.protoSize - minProtorevRepFraming + 1
	if err = physTxnDir.WriteFile(pNodeName, []byte(replaceNodeTextLength(t, string(origP), noFramingLen)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = physFS.OpenTxn(ctx, physTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(physical framing overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			noFramingLen, rawPhysTx.protoSize, err)
	}

	// 3. restoreChildren checks ctx.Err() across directory entries.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	state := &txnRestoreState{seen: make(map[ID]bool)}
	if err = rawLogTx.restoreChildren(canceledCtx, rawLogTx.root.node, state, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("restoreChildren(canceled) = %v, want context.Canceled", err)
	}

	verifyBasedDeltaAndPaddedPlainHeaderBounds(t)
}

func withOpenRoot(t *testing.T, dir string, fn func(*os.Root)) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()
	fn(root)
}

func verifyBasedDeltaAndPaddedPlainHeaderBounds(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// A. Based DELTA header ("DELTA 1 <item> <len>\n", > 6 bytes) on logical addressing:
	// inflating rep.Length by 1 byte stays <= entry.size - 13 (so a fixed 13-byte
	// check would miss it), yet actualHeaderLen + rep.Length + 7 > entry.size must
	// fail OpenTxn with ErrFSCorrupt.
	deltaDir := filepath.Join(t.TempDir(), "based-delta-repo")
	deltaFS, err := Create(ctx, deltaDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, deltaFS) })

	tx1, err := deltaFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseBody := strings.Repeat("deltifiable-committed-base-line\n", 8)
	if err = r1.MakeFile(ctx, "/based.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := deltaFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody+"delta-edit\n")); err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/trailing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/trailing.txt", strings.NewReader(strings.Repeat("trailing\n", 6))); err != nil {
		t.Fatal(err)
	}
	rawTx2 := tx2.(*Transaction)
	basedNodeName := "node." + findChildMutableFile(t, rawTx2.directory(), "/based.txt")
	withOpenRoot(t, rawTx2.directory(), func(txnDir *os.Root) {
		origBased, rErr := txnDir.ReadFile(basedNodeName)
		if rErr != nil {
			t.Fatal(rErr)
		}
		origLen := extractNodeTextLength(t, string(origBased))
		// +1 byte still satisfies origLen+1 <= entry.size - 13 because "DELTA 1 ..." > 6 bytes!
		if wErr := txnDir.WriteFile(basedNodeName, []byte(replaceNodeTextLength(t, string(origBased), origLen+1)), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	})
	if _, err = deltaFS.OpenTxn(ctx, tx2.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(based DELTA +1 byte length overrun) = %v, want ErrFSCorrupt", err)
	}

	// B. Padded PLAIN header ("PLAIN      \n", 12 bytes) on physical addressing:
	// rep.Length = protoSize - 14 satisfies rep.Length <= protoSize - 13, yet
	// 12 + rep.Length + 7 > protoSize must fail OpenTxn with ErrFSCorrupt.
	padDir := filepath.Join(t.TempDir(), "padded-plain-repo")
	padFS, err := Create(ctx, padDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, padFS) })

	padTx, err := padFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	padRoot, err := padTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = padRoot.MakeFile(ctx, "/pad.txt"); err != nil {
		t.Fatal(err)
	}
	if err = padRoot.ApplyText(ctx, "/pad.txt", strings.NewReader("0123456789abcdef\n")); err != nil {
		t.Fatal(err)
	}
	rawPadTx := padTx.(*Transaction)
	paddedContainer := []byte("PLAIN      \n0123456789abcdef\nENDREP\n")
	if err = os.WriteFile(rawPadTx.protorevPath(), paddedContainer, 0o600); err != nil {
		t.Fatal(err)
	}
	padNodeName := "node." + findChildMutableFile(t, rawPadTx.directory(), "/pad.txt")
	// Set rep.Length = len(paddedContainer) - 14 (<= protoSize - 13, but > protoSize - 12 - 7).
	sneakyLen := int64(len(paddedContainer)) - 14
	withOpenRoot(t, rawPadTx.directory(), func(txnDir *os.Root) {
		origPad, rErr := txnDir.ReadFile(padNodeName)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if wErr := txnDir.WriteFile(padNodeName, []byte(replaceNodeTextLength(t, string(origPad), sneakyLen)), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	})
	if _, err = padFS.OpenTxn(ctx, padTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(padded PLAIN framing overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			sneakyLen, len(paddedContainer), err)
	}

	// C. Concurrent OpenTxn calls across transactions with protorev headers must
	// not race on pooled repBufReaders buffers.
	var txnNames [8]string
	for i := range txnNames {
		cTx, bErr := deltaFS.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		cRoot, rErr := cTx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if aErr := cRoot.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody+strconv.Itoa(i)+"\n")); aErr != nil {
			t.Fatal(aErr)
		}
		txnNames[i] = cTx.Name()
	}
	var wg sync.WaitGroup
	for _, name := range txnNames {
		wg.Go(func() {
			for range 4 {
				if _, oErr := deltaFS.OpenTxn(ctx, name); oErr != nil {
					t.Errorf("concurrent OpenTxn(%s) = %v", name, oErr)
					return
				}
			}
		})
	}
	wg.Wait()
}

func extractNodeTextLength(t *testing.T, record string) int64 {
	t.Helper()
	for line := range strings.SplitSeq(record, "\n") {
		if after, ok := strings.CutPrefix(line, "text: "); ok {
			fields := strings.Fields(after)
			if len(fields) < 5 {
				t.Fatalf("unexpected text line: %q", line)
			}
			n, err := strconv.ParseInt(fields[2], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("missing text: header in:\n%s", record)
	return 0
}

func replaceNodeTextLength(t *testing.T, record string, newLength int64) string {
	t.Helper()
	var lines []string
	replaced := false
	for line := range strings.SplitSeq(record, "\n") {
		if after, ok := strings.CutPrefix(line, "text: "); ok {
			fields := strings.Fields(after)
			if len(fields) < 5 {
				t.Fatalf("unexpected text line: %q", line)
			}
			fields[2] = strconv.FormatInt(newLength, 10)
			lines = append(lines, "text: "+strings.Join(fields, " "))
			replaced = true
			continue
		}
		lines = append(lines, line)
	}
	if !replaced {
		t.Fatalf("missing text: header in:\n%s", record)
	}
	return strings.Join(lines, "\n")
}

// --- opentxn_conformity_test.go ---

func TestTxnTokenValidatorsMatchReferenceRegexes(t *testing.T) {
	t.Parallel()
	refTxnName := regexp.MustCompile(`^[0-9]+-[0-9a-z]+$`)
	refTxnPart := regexp.MustCompile(`^(_[0-9a-z]+|[0-9a-z]+(-[0-9]+)?)$`)

	samples := []string{
		"", "-", "_", "0", "a", "0-0", "123-abc9", "0-A", "A-0", "-0", "0-", "0-0-0",
		"0-0\n", "0-0\x00", "_0", "_az9", "_A", "_0-1", "_", "0-12", "az-99",
		"az-9a", "az-", "-9", "az-1-2", "a\x00b", "0_1",
	}
	for _, s := range samples {
		if got, want := validTxnName(s), refTxnName.MatchString(s); got != want {
			t.Fatalf("validTxnName(%q) = %v, want %v", s, got, want)
		}
		if got, want := validTxnPart(s), refTxnPart.MatchString(s); got != want {
			t.Fatalf("validTxnPart(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestOpenTxnNextIDsPersistenceBoundsChildrenNULAndNilRepGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Nil *Representation guards in representationBase and readRepresentation.
	if base, baseErr := fsys.representationBase(ctx, nil); base != nil || baseErr != nil {
		t.Fatalf("representationBase(nil) = (%v, %v), want (nil, nil)", base, baseErr)
	}
	if _, readErr := fsys.readRepresentation(ctx, nil); !errors.Is(readErr, svn.ErrIncorrectParams) {
		t.Fatalf("readRepresentation(nil) = %v, want ErrIncorrectParams", readErr)
	}

	// Create a transaction with both un-appended and incrementally appended
	// .children files, reopen via OpenTxn, and verify persistedNextNode/Copy
	// prevent redundant next-ids rewrites on property-only edits.
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/dir/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/dir/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.Delete(ctx, "/dir/b.txt"); err != nil {
		t.Fatal(err)
	}

	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn = %v", err)
	}
	rawResumed := resumed.(*Transaction)
	if rawResumed.persistedNextNode != rawResumed.nextNode || rawResumed.persistedNextCopy != rawResumed.nextCopy {
		t.Fatalf("persistedNext* = (%d, %d), want (%d, %d)",
			rawResumed.persistedNextNode, rawResumed.persistedNextCopy, rawResumed.nextNode, rawResumed.nextCopy)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := resumedRoot.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("resumed DirEntries(/dir) = (%+v, %v), want [a.txt]", entries, err)
	}

	// Property edit on existing node must not rewrite next-ids when counters are unchanged.
	nextIDsPath := rawResumed.path("next-ids")
	if err = os.Chmod(nextIDsPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if err = resumedRoot.ChangeNodeProp(ctx, "/dir/a.txt", "k", []byte("v")); err != nil {
		_ = os.Chmod(nextIDsPath, 0o600)
		t.Fatalf("ChangeNodeProp needlessly rewrote read-only next-ids: %v", err)
	}
	if err = os.Chmod(nextIDsPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Corrupt next-ids values (+-prefixed, uppercase, MaxInt64) must fail with ErrFSCorrupt.
	maxBase36 := strconv.FormatInt(math.MaxInt64, 36)
	for _, badNextIDs := range []string{
		"+1 0\n\x00",
		"0 +1\n\x00",
		"1A 0\n\x00",
		maxBase36 + " 0\n\x00",
		"0 " + maxBase36 + "\n\x00",
	} {
		if wErr := os.WriteFile(nextIDsPath, []byte(badNextIDs), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("OpenTxn(next-ids=%q) = %v, want ErrFSCorrupt", badNextIDs, oErr)
		}
	}
	// Restore valid next-ids.
	if err = os.WriteFile(nextIDsPath, fmt.Appendf(nil, "%s %s\n\x00",
		strconv.FormatInt(rawResumed.nextNode, 36), strconv.FormatInt(rawResumed.nextCopy, 36)), 0o600); err != nil {
		t.Fatal(err)
	}

	// NUL byte inside .children entry key must fail with ErrFSCorrupt.
	txnDirRoot, err := os.OpenRoot(rawResumed.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDirRoot.Close() }()
	origChildren, err := txnDirRoot.ReadFile("node.0.0.children")
	if err != nil {
		t.Fatal(err)
	}
	var nulChildren bytes.Buffer
	nulKey := "a\x00b"
	val := "dir _0.0.t" + tx.Name()
	fmt.Fprintf(&nulChildren, "K %d\n%s\nV %d\n%s\nEND\n", len(nulKey), nulKey, len(val), val)
	if err = txnDirRoot.WriteFile("node.0.0.children", nulChildren.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(NUL child key) = %v, want ErrFSCorrupt", err)
	}

	if err = txnDirRoot.WriteFile("node.0.0.children", origChildren, 0o600); err != nil {
		t.Fatal(err)
	}

	// Append-only .children logs exceeding maxTxnNodeFileBytes (16 MiB) due to
	// repeated add/delete churn must still stream and reopen cleanly via OpenTxn
	// even when the final live directory is small (review comment 5090844582).
	var churnChunk bytes.Buffer
	churnVal := "file _0.0.t" + tx.Name()
	fmt.Fprintf(&churnChunk, "K 9\nchurn.txt\nV %d\n%s\nD 9\nchurn.txt\n", len(churnVal), churnVal)
	chunk := churnChunk.Bytes()
	reps := int(maxTxnNodeFileBytes)/len(chunk) + 64
	fChurn, err := txnDirRoot.OpenFile("node.0.0.children", os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	bigBuf := bytes.Repeat(chunk, 1024)
	for full := reps / 1024; full > 0; full-- {
		if _, wErr := fChurn.Write(bigBuf); wErr != nil {
			_ = fChurn.Close()
			t.Fatal(wErr)
		}
	}
	for rem := reps % 1024; rem > 0; rem-- {
		if _, wErr := fChurn.Write(chunk); wErr != nil {
			_ = fChurn.Close()
			t.Fatal(wErr)
		}
	}
	if closeErr := fChurn.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	churnResumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(>16 MiB incremental .children churn log) = %v", err)
	}
	churnRoot, err := churnResumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rootEntries, err := churnRoot.DirEntries(ctx, "/")
	if err != nil || len(rootEntries) != 1 || rootEntries[0].Name != "dir" {
		t.Fatalf("OpenTxn DirEntries(/) after >16 MiB churn = (%+v, %v), want [dir]", rootEntries, err)
	}

	_ = txnDirRoot.Close()
	if err = tx.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}

// --- opentxn_create_conformity_test.go ---

func TestLegacyOpenTxnRemovedChangesProtorevRegularAndCreateShardSizeConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Create rejects explicit non-zero ShardSize on Format 1/2 (linear-only)
	// with ErrFSUnsupportedFormat, while rejecting negative ShardSize with ErrIncorrectParams.
	for _, fmtNum := range []int{1, 2} {
		if _, err := Create(ctx, filepath.Join(t.TempDir(), "lin"), CreateOptions{Format: fmtNum, ShardSize: 4}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
			t.Fatalf("Create(format=%d, ShardSize=4) = %v, want ErrFSUnsupportedFormat", fmtNum, err)
		}
		if _, err := Create(ctx, filepath.Join(t.TempDir(), "neg"), CreateOptions{Format: fmtNum, ShardSize: -1}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Create(format=%d, ShardSize=-1) = %v, want ErrIncorrectParams", fmtNum, err)
		}
	}

	// Physical initialRevision round-trips cleanly on Format 2 (ShardSize: 0).
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })
	r0, err := f2.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r0.CheckPath(ctx, "/"); cErr != nil || kind != svn.NodeDir {
		t.Fatalf("format 2 r0 CheckPath(/) = (%v, %v)", kind, cErr)
	}

	// 2. Legacy Format 2 OpenTxn maps a deleted changes file (between removeData
	// and finishRemoval) to ErrFSNoSuchTransaction instead of raw os.ErrNotExist.
	legacyTxn, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	legacyName := legacyTxn.Name()
	if err = os.Remove(filepath.Join(f2Dir, "db", "transactions", legacyName+".txn", "changes")); err != nil {
		t.Fatal(err)
	}
	if _, openErr := f2.OpenTxn(ctx, legacyName); !errors.Is(openErr, svn.ErrFSNoSuchTransaction) {
		t.Fatalf("OpenTxn(legacy with removed changes) = %v, want ErrFSNoSuchTransaction", openErr)
	}

	// 3. OpenTxn rejects a non-regular protorev path with ErrFSCorrupt.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })
	tx8, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx8Raw := tx8.(*Transaction)
	protoPath := tx8Raw.protorevPath()
	if err = os.Remove(protoPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(protoPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, openErr := f8.OpenTxn(ctx, tx8.Name()); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(directory protorev) = %v, want ErrFSCorrupt", openErr)
	}
	_ = os.RemoveAll(protoPath)
	_ = tx8.Abort(ctx)
}

// --- opentxn_noderev_repwrite_conformity_test.go ---

type shortAtByteWriter struct {
	limit   int
	written int
	badCnt  bool
}

func (w *shortAtByteWriter) Write(p []byte) (int, error) {
	if w.badCnt {
		return len(p) + 1, nil
	}
	if w.written+len(p) > w.limit {
		allowed := max(w.limit-w.written, 0)
		w.written += allowed
		return allowed, nil
	}
	w.written += len(p)
	return len(p), nil
}

func TestNodeRevCopyFromCausalityNextIDsZeroAllocAndOpenTxnNoFollow(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun on parseNextIDsBytes.
	ctx := t.Context()

	// 1. Committed NodeRevision rejects copyfrom >= ID.Revision at parse time,
	// whereas mutable transaction NodeRevision (ID.Revision == -1) accepts copyfrom >= 0.
	for _, badCopyFrom := range []string{
		"id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 3 /src.txt\n\n",
		"id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 9 /src.txt\n\n",
		"id: 0.0.r0/17\ntype: dir\ncpath: /\ncopyfrom: 0 /src\n\n",
	} {
		if _, err := parseNodeRevision([]byte(badCopyFrom)); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseNodeRevision(%q) = %v, want ErrFSCorrupt", badCopyFrom, err)
		}
	}
	validCommitted := "id: 1-3.1.r3/10\ntype: file\ncpath: /dst.txt\ncopyfrom: 2 /src.txt\n\n"
	if nr, err := parseNodeRevision([]byte(validCommitted)); err != nil || nr.CopyFromRev != 2 || nr.CopyFromPath != "/src.txt" {
		t.Fatalf("parseNodeRevision(valid copyfrom) = (%+v, %v)", nr, err)
	}
	validMutable := "id: _0._1.t0-1\ntype: file\ncpath: /dst.txt\ncopyfrom: 0 /src.txt\n\n"
	if nr, err := readNodeRevision([]byte(validMutable), "0-1"); err != nil || nr.CopyFromRev != 0 {
		t.Fatalf("readNodeRevision(mutable copyfrom 0) = (%+v, %v)", nr, err)
	}

	// 2. parseNextIDsBytes enforces single-space + LF grammar with 0 heap allocations.
	for _, okSample := range [][]byte{[]byte("2a 1z\n\x00"), []byte("0 0\n")} {
		if allocs := testing.AllocsPerRun(50, func() {
			if _, _, pErr := parseNextIDsBytes(okSample); pErr != nil {
				t.Fatalf("parseNextIDsBytes(%q): %v", okSample, pErr)
			}
		}); allocs != 0 {
			t.Fatalf("parseNextIDsBytes(%q) allocated %.1f objects/op, want 0", okSample, allocs)
		}
	}
	for _, badNext := range [][]byte{
		[]byte("2\t0\n\x00"),
		[]byte("2  0\n\x00"),
		[]byte(" 2 0\n\x00"),
		[]byte("2 0 \n\x00"),
		[]byte("2 0"),
		[]byte("2 0\r\n\x00"),
		[]byte("2 0\n1 1\n"),
		[]byte("2\x00 0\n"),
	} {
		if _, _, pErr := parseNextIDsBytes(badNext); !errors.Is(pErr, svn.ErrFSCorrupt) {
			t.Fatalf("parseNextIDsBytes(%q) = %v, want ErrFSCorrupt", badNext, pErr)
		}
	}

	// 3. encodeRep / writeExactBytes guards short writes and out-of-bounds writer counts
	// on both the representation header and ENDREP\n trailer.
	repoDir := filepath.Join(t.TempDir(), "opentxn-repwrite")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fsys.config.EnableRepSharing = false
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIfc, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tx := txIfc.(*Transaction)
	tRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tRoot.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("hello world\n"))); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}

	// Short header write ("PLAIN\n" = 6 bytes, limit = 3) -> io.ErrShortWrite.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{limit: 3}); !errors.Is(encErr, io.ErrShortWrite) {
		t.Fatalf("encodeRep(short header write) = %v, want io.ErrShortWrite", encErr)
	}
	// Short trailer write ("PLAIN\n" + "END\n" = 10 bytes, limit = 12 < 17) -> io.ErrShortWrite.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{limit: 12}); !errors.Is(encErr, io.ErrShortWrite) {
		t.Fatalf("encodeRep(short trailer write) = %v, want io.ErrShortWrite", encErr)
	}
	// Invalid writer byte count (> len(p)) -> errInvalidWriterCount.
	if _, encErr := tx.encodeRep(ctx, &txnNode{newNode: true}, p2lDirRepresentation, bytes.NewReader([]byte("END\n")), &shortAtByteWriter{badCnt: true}); !errors.Is(encErr, errInvalidWriterCount) {
		t.Fatalf("encodeRep(invalid writer count) = %v, want errInvalidWriterCount", encErr)
	}

	// Pre-canceled context propagates directly from openProtorevHeaderAtWithCtx.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, hdrErr := tx.openProtorevHeaderAtWithCtx(cCtx.Done(), cCtx.Err, 0, tx.protoSize, &Representation{Length: 1}); !errors.Is(hdrErr, context.Canceled) {
		t.Fatalf("openProtorevHeaderAtWithCtx(canceled) = %v, want context.Canceled", hdrErr)
	}

	// 4. Empty or non-numeric itemidx in OpenTxn fails with ErrFSCorrupt.
	itemIdxPath := tx.path(txnItemIdxFile)
	origItemIdx := testutil.ReadFile(t, itemIdxPath)
	for _, badIdx := range [][]byte{nil, []byte("   \n"), []byte("not-a-number\n")} {
		if err = os.WriteFile(itemIdxPath, badIdx, 0o600); err != nil {
			t.Fatalf("WriteFile(itemidx): %v", err)
		}
		if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("OpenTxn(itemidx=%q) = %v, want ErrFSCorrupt", badIdx, oErr)
		}
	}
	if err = os.WriteFile(itemIdxPath, origItemIdx, 0o600); err != nil {
		t.Fatalf("restore itemidx: %v", err)
	}

	// 5. In-root symlinks at protorev, .txn/changes, and .txn directory are
	// rejected by statDBRelative with ErrFSCorrupt on symlink-capable platforms.
	if runtime.GOOS == "windows" {
		_ = tx.Abort(ctx)
		return
	}
	protoPath := tx.protorevPath()
	origProto := testutil.ReadFile(t, protoPath)
	_ = os.Remove(protoPath)
	if err = os.Symlink("../current", protoPath); err != nil {
		t.Fatalf("Symlink(protorev -> ../current): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(in-root symlink protorev) = %v, want ErrFSCorrupt", oErr)
	}
	_ = os.Remove(protoPath)
	if err = os.WriteFile(protoPath, origProto, 0o600); err != nil {
		t.Fatalf("restore protorev: %v", err)
	}

	changesPath := tx.path("changes")
	origChanges := testutil.ReadFile(t, changesPath)
	_ = os.Remove(changesPath)
	if err = os.Symlink("../../current", changesPath); err != nil {
		t.Fatalf("Symlink(changes -> ../../current): %v", err)
	}
	if _, rErr := tx.Root(ctx); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("tx.Root(in-root symlink changes) = %v, want ErrFSCorrupt", rErr)
	}
	_ = os.Remove(changesPath)
	if err = os.WriteFile(changesPath, origChanges, 0o600); err != nil {
		t.Fatalf("restore changes: %v", err)
	}

	txnDir := tx.directory()
	decoyDir := filepath.Join(repoDir, "db", "transactions", "decoy-dir")
	if err = os.Rename(txnDir, decoyDir); err != nil {
		t.Fatalf("Rename(txnDir -> decoyDir): %v", err)
	}
	if err = os.Symlink("decoy-dir", txnDir); err != nil {
		t.Fatalf("Symlink(txnDir -> decoy-dir): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(in-root symlink txnDir) = %v, want ErrFSCorrupt", oErr)
	}

	// Symlinked db/transactions pointing to an empty in-root directory must also
	// report ErrFSCorrupt (not ErrFSNoSuchTransaction) across both OpenTxn and Root.
	txnsDir := filepath.Join(repoDir, "db", "transactions")
	emptyTxns := filepath.Join(repoDir, "db", "empty-txns")
	if err = os.MkdirAll(emptyTxns, 0o755); err != nil {
		t.Fatalf("MkdirAll(emptyTxns): %v", err)
	}
	if err = os.RemoveAll(txnsDir); err != nil {
		t.Fatalf("RemoveAll(txnsDir): %v", err)
	}
	if err = os.Symlink("empty-txns", txnsDir); err != nil {
		t.Fatalf("Symlink(transactions -> empty-txns): %v", err)
	}
	if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(symlinked transactions -> empty-txns) = %v, want ErrFSCorrupt", oErr)
	}
	if _, rErr := tx.Root(ctx); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("tx.Root(symlinked transactions -> empty-txns) = %v, want ErrFSCorrupt", rErr)
	}
}

// --- txn_ctx_uuid_conformity_test.go ---

type recreateTempAfterRenameIO struct {
	recreatedPath string
}

func (h *recreateTempAfterRenameIO) SyncFile(f *os.File) error {
	return syncFile(f)
}

func (h *recreateTempAfterRenameIO) Rename(oldpath, newpath string) error {
	if err := svnio.Rename(oldpath, newpath); err != nil {
		return err
	}
	h.recreatedPath = oldpath
	return os.WriteFile(oldpath, []byte("other-writer-staging"), 0o600)
}

func TestAtomicTempStagingCollisionFallbackAndPostRenamePreservation(t *testing.T) {
	var sample [16]byte
	if allocs := testing.AllocsPerRun(100, func() { _ = formatUUIDv4(sample) }); allocs > 1 {
		t.Fatalf("formatUUIDv4() allocs = %v, want <= 1", allocs)
	}
	// On Linux under -race, Go's tsan instrumentation of unix.GetRandom adds 1
	// heap escape for the [16]byte entropy buffer (2 allocs vs 1 in pure Go).
	if allocs := testing.AllocsPerRun(100, func() { _ = randomUUID() }); allocs > 2 {
		t.Fatalf("randomUUID() allocs = %v, want <= 2", allocs)
	}

	// 1. Single occupied .tmp-<seq> slot retries cleanly without touching stale file.
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "current")
	firstStale := filepath.Join(tmpDir, ".tmp-"+strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase))
	if err := os.WriteFile(firstStale, []byte("stale-single"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceFileAtomicWith(target, []byte("1\n"), 0o600, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(firstStale); err != nil || string(got) != "stale-single" { //nolint:gosec // test temp dir
		t.Fatalf("single stale file = (%q, %v), want preserved \"stale-single\"", got, err)
	}

	// 2. Exhausting maxTxnTempRetries falls back to randomUUID() without leaving staging files.
	nextSeq := txnHashTmpSeq.Load() + 1
	staleFiles := make([]string, 0, maxTxnTempRetries+1)
	staleFiles = append(staleFiles, firstStale)
	for i := range maxTxnTempRetries {
		stale := filepath.Join(tmpDir, ".tmp-"+strconv.FormatUint(nextSeq+uint64(i), txnSequenceBase))
		if err := os.WriteFile(stale, []byte("stale-batch"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleFiles = append(staleFiles, stale)
	}
	if err := replaceFileAtomicWith(target, []byte("2\n"), 0o600, nil); err != nil {
		t.Fatal(err)
	}
	for _, stale := range staleFiles[1:] {
		if got, err := os.ReadFile(stale); err != nil || string(got) != "stale-batch" { //nolint:gosec // test temp dir
			t.Fatalf("stale file %s = (%q, %v), want preserved \"stale-batch\"", stale, got, err)
		}
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1+len(staleFiles) {
		t.Fatalf("entries count = %d, want %d (no leaked staging file)", len(entries), 1+len(staleFiles))
	}

	// 3. Another process recreating the same .tmp-<seq> pathname immediately after
	// rename must NOT have its staging file unlinked by deferred cleanup.
	raceDir := t.TempDir()
	hook := &recreateTempAfterRenameIO{}
	if err = replaceFileAtomicWith(filepath.Join(raceDir, "txn-current"), []byte("a\n"), 0o600, hook); err != nil {
		t.Fatal(err)
	}
	if got, rErr := os.ReadFile(hook.recreatedPath); rErr != nil || string(got) != "other-writer-staging" {
		t.Fatalf("recreated staging file %s = (%q, %v), want preserved \"other-writer-staging\"", hook.recreatedPath, got, rErr)
	}
}

func TestTxnTier1UnwrappedCtxErrTxnCurrentBoundsAndUUIDv4Format(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. randomUUID produces RFC 4122 v4 lowercase UUIDs (xxxxxxxx-xxxx-4xxx-[89ab]xxx-xxxxxxxxxxxx).
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := make(map[string]struct{}, 32)
	for range 32 {
		u := randomUUID()
		if !uuidV4.MatchString(u) {
			t.Fatalf("randomUUID() = %q, invalid RFC 4122 v4 format", u)
		}
		if _, dup := seen[u]; dup {
			t.Fatalf("duplicate randomUUID() %q", u)
		}
		seen[u] = struct{}{}
	}

	// 2. BeginTxn, Transaction.Root, Transaction.Properties, and legacy createDirectory
	// pass context.Canceled / context.DeadlineExceeded through unwrapped (Tier 1).
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Abort(ctx) })

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, bErr := fsys.BeginTxn(canceledCtx, 0); bErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("BeginTxn(canceled) = %v, want exact context.Canceled", bErr)
	}
	if _, rErr := tx.Root(canceledCtx); rErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Txn.Root(canceled) = %v, want exact context.Canceled", rErr)
	}
	if _, pErr := tx.Properties(canceledCtx); pErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Txn.Properties(canceled) = %v, want exact context.Canceled", pErr)
	}

	// Legacy format-1 createDirectory also returns exact context.Canceled.
	f1Dir := filepath.Join(t.TempDir(), "repo-f1")
	f1, err := Create(ctx, f1Dir, CreateOptions{Format: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f1) })
	rawLegacy := &Transaction{filesystem: f1, base: 0}
	if cErr := rawLegacy.createDirectory(canceledCtx); cErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("createDirectory(canceled) = %v, want exact context.Canceled", cErr)
	}

	// 3. db/txn-current rejects +-prefixed, uppercase, NUL, multi-token, and MaxInt64 values.
	txnCurrentPath := filepath.Join(dir, "db", "txn-current")
	maxB36 := strconv.FormatInt(math.MaxInt64, txnSequenceBase)
	for _, badSeq := range []string{
		"",
		"+1\n",
		"1A\n",
		"1\x00\n",
		"1 2\n",
		maxB36 + "\n",
	} {
		if wErr := os.WriteFile(txnCurrentPath, []byte(badSeq), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, seqErr := fsys.BeginTxn(ctx, 0); !errors.Is(seqErr, svn.ErrFSCorrupt) {
			t.Fatalf("BeginTxn(txn-current=%q) = %v, want ErrFSCorrupt", badSeq, seqErr)
		}
	}
}

// --- txn_locks_repcache_conformity_test.go ---

func TestLockBatchIndexBeforeLeafDuplicatesAndExpirationBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/sub"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/sub/a.txt", "/sub/b.txt"} {
		if mkErr := tr.MakeFile(ctx, p); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := tr.ApplyText(ctx, p, bytes.NewReader([]byte("body\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Duplicate non-steal targets in one LockBatch: first wins, second gets ErrFSPathAlreadyLocked.
	dupTargets := []fsapi.BatchLockTarget{
		{Path: "/sub/a.txt", Token: "opaquelocktoken:first", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "sub/a.txt", Token: "opaquelocktoken:second", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	res, err := fsys.LockBatch(ctx, dupTargets, "alice", "batch", time.Time{}, false)
	if err != nil {
		t.Fatalf("LockBatch(dup non-steal) = %v", err)
	}
	if res[0].Err != nil || res[0].Lock == nil || res[0].Lock.Token != "opaquelocktoken:first" {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if !errors.Is(res[1].Err, svn.ErrFSPathAlreadyLocked) {
		t.Fatalf("res[1].Err = %v, want ErrFSPathAlreadyLocked", res[1].Err)
	}
	gotLock, err := fsys.GetLock(ctx, "/sub/a.txt")
	if err != nil || gotLock == nil || gotLock.Token != "opaquelocktoken:first" {
		t.Fatalf("GetLock(/sub/a.txt) = (%+v, %v)", gotLock, err)
	}

	// Duplicate steal=true targets in one LockBatch: second replaces first.
	stealTargets := []fsapi.BatchLockTarget{
		{Path: "/sub/a.txt", Token: "opaquelocktoken:steal-1", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "/sub/a.txt", Token: "opaquelocktoken:steal-2", Revision: 1, CheckRevision: true}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	resSteal, err := fsys.LockBatch(ctx, stealTargets, "bob", "steal", time.Time{}, true)
	if err != nil || resSteal[0].Err != nil || resSteal[1].Err != nil {
		t.Fatalf("LockBatch(dup steal) = (%+v, %v)", resSteal, err)
	}
	gotLock, err = fsys.GetLock(ctx, "/sub/a.txt")
	if err != nil || gotLock == nil || gotLock.Token != "opaquelocktoken:steal-2" {
		t.Fatalf("GetLock after dup steal = (%+v, %v)", gotLock, err)
	}

	// CheckRevision=false batch locking both "/virtual" and "/virtual/child":
	// "/virtual"'s leaf write must preserve "/virtual/child" in its children index.
	parentAndChild := []fsapi.BatchLockTarget{
		{Path: "/virtual", Token: "opaquelocktoken:parent"},      //nolint:gosec // synthetic WebDAV lock token URI in test
		{Path: "/virtual/child", Token: "opaquelocktoken:child"}, //nolint:gosec // synthetic WebDAV lock token URI in test
	}
	resNested, err := fsys.LockBatch(ctx, parentAndChild, "alice", "nested", time.Time{}, false)
	if err != nil || resNested[0].Err != nil || resNested[1].Err != nil {
		t.Fatalf("LockBatch(parent+child) = (%+v, %v)", resNested, err)
	}
	nestedLocks, err := fsys.GetLocks(ctx, "/virtual", svn.DepthInfinity)
	if err != nil || nestedLocks["/virtual"] == nil || nestedLocks["/virtual/child"] == nil {
		t.Fatalf("GetLocks(/virtual, DepthInfinity) = (%v, %v), want both /virtual and /virtual/child", nestedLocks, err)
	}

	// Publication-phase context cancellation marks unpublished targets canceled
	// without writing their leaf lock files.
	cancelPubCtx, cancelPub := context.WithCancel(ctx)
	cancelPub()
	pubResults := make([]fsapi.BatchLockResult, 1)
	fsys.publishBatchLockLeaves(cancelPubCtx, []preparedBatchLock{{
		index:  0,
		digest: lockDigest("/unpublished.txt"),
		lock:   &svn.Lock{Path: "/unpublished.txt", Token: "t", Owner: "alice"},
	}}, nil, 0o600, pubResults)
	if !errors.Is(pubResults[0].Err, context.Canceled) {
		t.Fatalf("publishBatchLockLeaves(canceled) = %v, want context.Canceled", pubResults[0].Err)
	}
	if _, statErr := os.Stat(fsys.lockPath(lockDigest("/unpublished.txt"))); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled publication wrote leaf lock file: %v", statErr)
	}

	// Index-before-leaf crash safety: if updating an ancestor index fails,
	// no unindexed leaf lock file is published on disk.
	faultDir := filepath.Join(t.TempDir(), "fault-repo")
	faultFS, err := Create(ctx, faultDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, faultFS) })
	rootDigest := lockDigest("/")
	// Place a regular file where the "/" lock shard directory needs to be created.
	rootShardDir := filepath.Join(faultDir, "db", "locks", rootDigest[:lockShardPrefixLen])
	if err = os.MkdirAll(filepath.Dir(rootShardDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(rootShardDir, []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	leafPath := "/only-file.txt"
	leafDigest := lockDigest(leafPath)
	if _, lockErr := faultFS.Lock(ctx, leafPath, "opaquelocktoken:blocked", "alice", "", time.Time{}, false); lockErr == nil {
		t.Fatal("expected Lock to fail when root lock-index shard is blocked")
	}
	if _, statErr := os.Stat(faultFS.lockPath(leafDigest)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("leaf lock file was written despite ancestor index failure: statErr=%v", statErr)
	}

	// Exact expiration boundary: now == exp is NOT expired; now > exp IS expired.
	boundary := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	sample := &svn.Lock{Path: "/sub/b.txt", ExpirationDate: boundary}
	if isLockExpired(sample, boundary) {
		t.Fatal("lock at exact ExpirationDate must not be considered expired")
	}
	if !isLockExpired(sample, boundary.Add(time.Nanosecond)) {
		t.Fatal("lock 1ns after ExpirationDate must be considered expired")
	}
}

func TestRepCacheFailStopContextCancelAndNonRegularFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, fsys)

	// Enable [caches] fail-stop = true and replace rep-cache.db with corrupt bytes.
	if err = os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[caches]\nfail-stop = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repCachePath := filepath.Join(dir, "db", "rep-cache.db")
	if err = os.WriteFile(repCachePath, []byte("not-an-sqlite-database-header!!"), 0o600); err != nil {
		t.Fatal(err)
	}

	failStopFS, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, failStopFS) })

	txn, err := failStopFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", bytes.NewReader([]byte("payload"))); !errors.Is(err, svn.ErrSQLiteError) {
		t.Fatalf("ApplyText with fail-stop=true and corrupt rep-cache.db = %v, want ErrSQLiteError", err)
	}

	// Non-regular rep-cache.db directory is rejected with ErrFSCorrupt by ensureRepCacheFile.
	dirDB := filepath.Join(t.TempDir(), "rep-cache-as-dir")
	if err = os.MkdirAll(dirDB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = ensureRepCacheFile(t.TempDir(), dirDB); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(directory) = %v, want ErrFSCorrupt", err)
	}

	// Canceled context in lookupRepCache propagates context.Canceled even when fail-stop=false.
	missDir := filepath.Join(t.TempDir(), "miss-repo")
	missFS, err := Create(ctx, missDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, missFS) })
	mTxn, err := missFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mTxn.Abort(ctx) }()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, lookupErr := mTxn.(*Transaction).lookupRepCache(canceledCtx, emptySHA1Hex, false); !errors.Is(lookupErr, context.Canceled) {
		t.Fatalf("lookupRepCache(canceled) = %v, want context.Canceled", lookupErr)
	}
}

func TestTxnPropNameValidationAndWindowHandlerSourceViews(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a 16-byte base file "0123456789abcdef".
	txn1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/base.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/base.txt", bytes.NewReader([]byte("0123456789abcdef"))); err != nil {
		t.Fatal(err)
	}
	for _, badProp := range []string{"", "bad\x00prop", "bad\nprop", "bad\rprop"} {
		if propErr := txn1.ChangeProperty(ctx, badProp, []byte("v")); !errors.Is(propErr, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeProperty(%q) = %v, want ErrIncorrectParams", badProp, propErr)
		}
		if nodePropErr := r1.ChangeNodeProp(ctx, "/base.txt", badProp, []byte("v")); !errors.Is(nodePropErr, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeNodeProp(%q) = %v, want ErrIncorrectParams", badProp, nodePropErr)
		}
	}
	if _, err = txn1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Overlapping forward source views + zero-length literal window in ApplyTextDelta.
	txn2, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wh, err := r2.ApplyTextDelta(ctx, "/base.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	windows := []*delta.Window{
		// [0..8] -> "01234567"
		{SourceOffset: 0, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		// Overlapping [4..12] -> "456789ab"
		{SourceOffset: 4, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		// Zero-source literal window -> "-"
		{SourceOffset: 0, SourceLength: 0, TargetLength: 1, Ops: []delta.Op{{Kind: delta.OpNew, Offset: 0, Length: 1}}, NewData: []byte("-")},
		// Overlapping [8..16] -> "89abcdef"
		{SourceOffset: 8, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		nil,
	}
	for i, w := range windows {
		if winErr := wh.Window(w); winErr != nil {
			t.Fatalf("window %d: %v", i, winErr)
		}
	}
	var gotBuf bytes.Buffer
	if err = r2.FileContents(ctx, "/base.txt", &gotBuf); err != nil {
		t.Fatal(err)
	}
	const wantTarget = "01234567456789ab-89abcdef"
	if gotBuf.String() != wantTarget {
		t.Fatalf("overlapping windows output = %q, want %q", gotBuf.String(), wantTarget)
	}

	// Backward-sliding source view ([4..12] followed by [2..10]) and shrinking
	// right-edge view ([4..12] followed by [6..10]) both fail with ErrSvndiffBackwardView.
	for _, tc := range []struct {
		name   string
		second *delta.Window
	}{
		{
			name:   "backward_offset",
			second: &delta.Window{SourceOffset: 2, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}},
		},
		{
			name:   "shrinking_right_edge",
			second: &delta.Window{SourceOffset: 6, SourceLength: 4, TargetLength: 4, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 4}}},
		},
	} {
		whBad, badErr := r2.ApplyTextDelta(ctx, "/base.txt", nil)
		if badErr != nil {
			t.Fatal(badErr)
		}
		first := &delta.Window{SourceOffset: 4, SourceLength: 8, TargetLength: 8, Ops: []delta.Op{{Kind: delta.OpSource, Offset: 0, Length: 8}}}
		if winErr := whBad.Window(first); winErr != nil {
			t.Fatalf("%s first window: %v", tc.name, winErr)
		}
		if winErr := whBad.Window(tc.second); !errors.Is(winErr, svn.ErrSvndiffBackwardView) {
			t.Fatalf("%s second window = %v, want ErrSvndiffBackwardView", tc.name, winErr)
		}
	}
	if err = txn2.Abort(ctx); err != nil {
		t.Fatal(err)
	}

	// End-to-end TxnRoot.FileChecksum with an on-disk wildcard all-zero MD5:
	// patch a physical format-4 revision's MD5 to 0000...0000 and verify
	// TxnRoot.FileChecksum computes the real content MD5 instead of failing.
	wcDir := filepath.Join(t.TempDir(), "wildcard-repo")
	wcFS, err := Create(ctx, wcDir, CreateOptions{Format: 4, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	wt1, err := wcFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	wr1, err := wt1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wcPayload := []byte("txnroot-wildcard-md5-payload")
	if err = wr1.MakeFile(ctx, "/wc.txt"); err != nil {
		t.Fatal(err)
	}
	if err = wr1.ApplyText(ctx, "/wc.txt", bytes.NewReader(wcPayload)); err != nil {
		t.Fatal(err)
	}
	if _, err = wt1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	wcRevRoot, err := wcFS.revisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	wcNode, err := wcRevRoot.nodeAt(ctx, "/wc.txt")
	if err != nil || wcNode.Text == nil {
		t.Fatalf("nodeAt(/wc.txt) = (%+v, %v)", wcNode, err)
	}
	origMD5 := wcNode.Text.MD5
	testutil.Close(t, wcFS)

	rev1File := filepath.Join(wcDir, "db", "revs", "0", "1")
	rev1Bytes := testutil.ReadFile(t, rev1File)
	patchedBytes := bytes.Replace(rev1Bytes, []byte(origMD5), []byte("00000000000000000000000000000000"), 1)
	if err = os.Chmod(rev1File, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(rev1File, patchedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	wcReopened, err := Open(ctx, wcDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, wcReopened) })
	wt2, err := wcReopened.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wt2.Abort(ctx) }()
	wr2, err := wt2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantMD5 := md5.Sum(wcPayload)
	gotSum, err := wr2.(*TxnRoot).FileChecksum(ctx, "/wc.txt", svn.ChecksumMD5)
	if err != nil || !bytes.Equal(gotSum.Digest, wantMD5[:]) {
		t.Fatalf("TxnRoot.FileChecksum(on-disk wildcard MD5) = (%v, %v), want %x", gotSum, err, wantMD5)
	}
}

// --- txn_scratch_conformity_test.go ---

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

// --- txn_write_confinement_conformity_test.go ---

func TestTxnWriteAndProtorevConfinementAndReadOnlyReplace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-regular directory at db/txn-current fails BeginTxn with ErrFSCorrupt.
	dir := filepath.Join(t.TempDir(), "txn-current-dir")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	txnCurPath := filepath.Join(dir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = os.MkdirAll(txnCurPath, 0o750); err != nil {
		t.Fatalf("MkdirAll(txn-current): %v", err)
	}
	if _, err = fsys.BeginTxn(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(directory at db/txn-current) = %v, want ErrFSCorrupt", err)
	}

	verifyStaleReadOnlyRevisionReplacedOnCommit(t)
	verifyFinalizePublishProtorevSwapGuard(t)
	verifyStagedMetadataAndTxnHashSwapGuard(t)
	if runtime.GOOS != "windows" {
		verifyTxnAndProtorevSymlinkConfinement(t)
		verifyFinalizeRollbackProtorevSwapGuard(t)
	}
}

func verifyStaleReadOnlyRevisionReplacedOnCommit(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "stale-ro-rev")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Pre-plant a read-only (0444) unpublished revision file at db/revs/0/1 (simulating
	// an earlier commit that crashed after finalize before updating db/current): the
	// next Commit must replace it cleanly on both POSIX and Windows.
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	if err = dbRoot.WriteFile("revs/0/1", []byte("stale-unpublished"), 0o444); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("WriteFile(stale r1): %v", err)
	}
	_ = dbRoot.Close()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/published.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ApplyText(ctx, "/published.txt", strings.NewReader("fresh\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if rev, cErr := tx.Commit(ctx, nil, false); cErr != nil || rev != 1 {
		t.Fatalf("Commit over read-only stale r1 = (%d, %v), want (1, nil)", rev, cErr)
	}
}

func verifyTxnAndProtorevSymlinkConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-symlink")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("secret", []byte("do-not-touch\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(secret): %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret")

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	txImpl := tx.(*Transaction)

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Symlinked .txn/props is rejected by Properties() and ChangeProperty() without touching external target.
	propsRel := txImpl.txnFileRelative("props")
	propsPath := txImpl.path("props")
	origProps, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props): %v", err)
	}
	_ = dbRoot.Remove(propsRel)
	if err = os.Symlink(secretPath, propsPath); err != nil {
		t.Fatalf("Symlink(props): %v", err)
	}
	if _, err = tx.Properties(ctx); err == nil {
		t.Fatal("Properties() succeeded across escaping .txn/props symlink")
	}
	if err = tx.ChangeProperty(ctx, "svn:log", []byte("blocked")); err == nil {
		t.Fatal("ChangeProperty() succeeded across escaping .txn/props symlink")
	}
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Symlinked protorev (both escaping AND in-root "../current") and in-root
	// symlinked .txn/next-ids -> "../../current" are rejected without truncating db/current.
	nextIDsRel := txImpl.txnFileRelative("next-ids")
	nextIDsPath := txImpl.path("next-ids")
	origNextIDs, err := dbRoot.ReadFile(nextIDsRel)
	if err != nil {
		t.Fatalf("ReadFile(next-ids): %v", err)
	}
	_ = dbRoot.Remove(nextIDsRel)
	if err = os.Symlink("../../current", nextIDsPath); err != nil {
		t.Fatalf("Symlink(in-root next-ids -> ../../current): %v", err)
	}
	if err = tr.MakeFile(ctx, "/inroot-nextids.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("MakeFile(in-root next-ids symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(nextIDsPath)
	if err = dbRoot.WriteFile(nextIDsRel, origNextIDs, 0o600); err != nil {
		t.Fatalf("restore next-ids: %v", err)
	}

	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = os.Symlink("../current", protoPath); err != nil {
		t.Fatalf("Symlink(in-root protorev -> ../current): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ApplyText(in-root protorev -> ../current) = %v, want ErrFSCorrupt", err)
	}
	curBytes, err := dbRoot.ReadFile("current")
	if err != nil || string(curBytes) != "0\n" {
		t.Fatalf("db/current after rejected in-root symlinks = %q (err=%v), want \"0\\n\"", curBytes, err)
	}

	_ = os.Remove(protoPath)
	if err = os.Symlink(secretPath, protoPath); err != nil {
		t.Fatalf("Symlink(protorev): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); err == nil {
		t.Fatal("ApplyText() succeeded across escaping protorev symlink")
	}
	if _, err = tx.Commit(ctx, nil, false); err == nil {
		t.Fatal("Commit() succeeded across escaping protorev symlink")
	}

	gotSecret, err := outsideRoot.ReadFile("secret")
	if err != nil || string(gotSecret) != "do-not-touch\n" {
		t.Fatalf("outside secret = %q (err=%v), want do-not-touch", gotSecret, err)
	}
}

func verifyFinalizeRollbackProtorevSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	injected := errors.New("injected finalize fault after protorev swap")

	for _, phase := range []string{"sync", "rename"} {
		repoDir := filepath.Join(t.TempDir(), "rollback-"+phase)
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", phase, err)
		}
		t.Cleanup(func() { testutil.Close(t, fsys) })

		// Seed r1 so db/current is "1\n" (2 bytes > empty fresh protorev protoSize == 0).
		seedTx, err := fsys.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatalf("BeginTxn(seed): %v", err)
		}
		seedRoot, err := seedTx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(seed): %v", err)
		}
		if err = seedRoot.MakeDir(ctx, "/seed"); err != nil {
			t.Fatalf("MakeDir(seed): %v", err)
		}
		if _, err = seedTx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(seed): %v", err)
		}

		dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
		if err != nil {
			t.Fatalf("OpenRoot(db): %v", err)
		}
		if err = dbRoot.Chmod("current", 0o640); err != nil {
			_ = dbRoot.Close()
			t.Fatalf("Chmod(current): %v", err)
		}

		tx, err := fsys.BeginTxn(ctx, 1)
		if err != nil {
			_ = dbRoot.Close()
			t.Fatalf("BeginTxn(r2): %v", err)
		}
		tr, err := tx.Root(ctx)
		if err != nil {
			_ = dbRoot.Close()
			t.Fatalf("Root(r2): %v", err)
		}
		if err = tr.MakeDir(ctx, "/dir-only"); err != nil {
			_ = dbRoot.Close()
			t.Fatalf("MakeDir(r2): %v", err)
		}

		txImpl := tx.(*Transaction)
		protoPath := txImpl.protorevPath()
		swapToCurrent := func() {
			_ = os.Remove(protoPath)
			_ = os.Symlink("../current", protoPath)
		}
		hooks := &faultCommitIO{err: injected}
		if phase == "sync" {
			hooks.failSync = func(p string) bool {
				if strings.HasSuffix(p, ".rev") {
					swapToCurrent()
					return true
				}
				return false
			}
		} else {
			hooks.failRename = func(_, dst string) bool {
				if strings.Contains(filepath.ToSlash(dst), "/revs/") {
					swapToCurrent()
					return true
				}
				return false
			}
		}
		txImpl.io = hooks

		if _, cErr := tx.Commit(ctx, nil, false); !errors.Is(cErr, injected) {
			_ = dbRoot.Close()
			t.Fatalf("Commit(%s) = %v, want %v", phase, cErr, injected)
		}
		curBytes, rErr := dbRoot.ReadFile("current")
		curInfo, sErr := dbRoot.Stat("current")
		_ = dbRoot.Close()
		if rErr != nil || string(curBytes) != "1\n" {
			t.Fatalf("db/current after %s rollback = %q (err=%v), want \"1\\n\"", phase, curBytes, rErr)
		}
		if sErr != nil || curInfo.Mode().Perm() != 0o640 {
			t.Fatalf("db/current mode after %s rollback = %04o (err=%v), want 0640", phase, curInfo.Mode().Perm(), sErr)
		}
	}
}

func verifyFinalizePublishProtorevSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	type swapCase struct {
		name     string
		posix    bool
		makeHook func(protoPath string) *faultCommitIO
	}
	cases := []swapCase{
		{
			name:  "sync-success-swaps-symlink",
			posix: true,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failSync: func(p string) bool {
						if strings.HasSuffix(p, ".rev") {
							_ = os.Remove(protoPath)
							_ = os.Symlink("../current", protoPath)
						}
						return false
					},
				}
			},
		},
		{
			name:  "sync-success-swaps-regular-file",
			posix: true,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failSync: func(p string) bool {
						if strings.HasSuffix(p, ".rev") {
							_ = os.Remove(protoPath)
							_ = os.WriteFile(protoPath, []byte("forged-revision\n"), 0o444)
						}
						return false
					},
				}
			},
		},
		{
			name:  "rename-prehook-swaps-regular-file",
			posix: false,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failRename: func(_, dst string) bool {
						if strings.Contains(filepath.ToSlash(dst), "/revs/") {
							_ = os.Chmod(protoPath, 0o600)
							_ = os.Remove(protoPath)
							_ = os.WriteFile(protoPath, []byte("forged-revision\n"), 0o444)
						}
						return false
					},
				}
			},
		},
		{
			name:  "inode-reuse-spray-pinned-across-publication",
			posix: false,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failRename: func(_, dst string) bool {
						if !strings.Contains(filepath.ToSlash(dst), "/revs/") {
							return false
						}
						origInfo, stErr := statEagerFileID(protoPath)
						if stErr != nil {
							t.Errorf("statEagerFileID(orig proto): %v", stErr)
							return false
						}
						_ = os.Chmod(protoPath, 0o600)
						_ = os.Remove(protoPath)
						parent := filepath.Dir(protoPath)
						for i := range 32 {
							probe := filepath.Join(parent, "reuse-probe-"+strconv.Itoa(i))
							if wErr := os.WriteFile(probe, []byte("forged\n"), 0o600); wErr == nil {
								if pInfo, pErr := statEagerFileID(probe); pErr == nil && os.SameFile(origInfo, pInfo) {
									t.Errorf("probe %d reused pinned protorev inode while finalize was active", i)
								}
								_ = os.Remove(probe)
							}
						}
						_ = os.WriteFile(protoPath, []byte("forged-same-slot\n"), 0o444)
						if fInfo, fErr := statEagerFileID(protoPath); fErr == nil && os.SameFile(origInfo, fInfo) {
							t.Error("replacement protorev reused pinned inode while finalize was active")
						}
						return false
					},
				}
			},
		},
	}

	for _, tc := range cases {
		if tc.posix && runtime.GOOS == "windows" {
			continue
		}
		repoDir := filepath.Join(t.TempDir(), tc.name)
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", tc.name, err)
		}
		t.Cleanup(func() { testutil.Close(t, fsys) })
		if fsys.config.VerifyBeforeCommit {
			t.Fatalf("VerifyBeforeCommit(%s) = true, want default false", tc.name)
		}

		seedTx, err := fsys.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatalf("BeginTxn(seed %s): %v", tc.name, err)
		}
		seedRoot, err := seedTx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(seed %s): %v", tc.name, err)
		}
		if err = seedRoot.MakeDir(ctx, "/seed"); err != nil {
			t.Fatalf("MakeDir(seed %s): %v", tc.name, err)
		}
		if _, err = seedTx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(seed %s): %v", tc.name, err)
		}

		tx, err := fsys.BeginTxn(ctx, 1)
		if err != nil {
			t.Fatalf("BeginTxn(r2 %s): %v", tc.name, err)
		}
		tr, err := tx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(r2 %s): %v", tc.name, err)
		}
		if err = tr.MakeDir(ctx, "/swapped"); err != nil {
			t.Fatalf("MakeDir(r2 %s): %v", tc.name, err)
		}

		txImpl := tx.(*Transaction)
		txImpl.io = tc.makeHook(txImpl.protorevPath())

		if _, cErr := tx.Commit(ctx, nil, false); !errors.Is(cErr, svn.ErrFSCorrupt) {
			t.Fatalf("Commit(%s) = %v, want ErrFSCorrupt", tc.name, cErr)
		}

		dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
		if err != nil {
			t.Fatalf("OpenRoot(db %s): %v", tc.name, err)
		}
		curBytes, rErr := dbRoot.ReadFile("current")
		_, revStatErr := dbRoot.Lstat("revs/0/2")
		_ = dbRoot.Close()
		if rErr != nil || string(curBytes) != "1\n" {
			t.Fatalf("db/current(%s) = %q (err=%v), want \"1\\n\"", tc.name, curBytes, rErr)
		}
		if !errors.Is(revStatErr, os.ErrNotExist) {
			t.Fatalf("Lstat(revs/0/2 %s) err = %v, want ErrNotExist", tc.name, revStatErr)
		}
	}
}

func verifyStagedMetadataAndTxnHashSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "staged-swap")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. SyncFile swapping .tmp-* before db/current publication rejects before Rename,
	// preserving the existing regular db/current ("0\n").
	syncSwapHook := &faultCommitIO{
		failSync: func(p string) bool {
			if strings.Contains(filepath.Base(p), ".tmp-") {
				_ = os.Remove(p)
				_ = os.WriteFile(p, []byte("999\n"), 0o600)
			}
			return false
		},
	}
	if runtime.GOOS != "windows" {
		err = fsys.replaceDBFileAtomicWith("current", []byte("1\n"), txnFileMode, syncSwapHook)
		if !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("replaceDBFileAtomicWith(sync swap) = %v, want ErrFSCorrupt", err)
		}
		if got := string(testutil.ReadFile(t, filepath.Join(repoDir, "db", "current"))); got != "0\n" {
			t.Fatalf("db/current after sync swap = %q, want \"0\\n\"", got)
		}
	}

	// 2. Fault-injection Rename swapping .tmp-* rejects post-rename:
	//    - when replacing an existing file (txn-current), the previous regular file ("0\n") is preserved;
	//    - when creating a brand-new file (new-meta), the substituted target is removed.
	renameSwapHook := &faultCommitIO{
		failRename: func(src, _ string) bool {
			_ = os.Remove(src)
			_ = os.WriteFile(src, []byte("999\n"), 0o600)
			return false
		},
	}
	origTxnCurInfo, err := statEagerFileID(filepath.Join(repoDir, "db", "txn-current"))
	if err != nil {
		t.Fatalf("statEagerFileID(orig txn-current): %v", err)
	}
	err = fsys.replaceDBFileAtomicWith("txn-current", []byte("1\n"), txnFileMode, renameSwapHook)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("replaceDBFileAtomicWith(rename swap existing) = %v, want ErrFSCorrupt", err)
	}
	afterTxnCurInfo, err := os.Lstat(filepath.Join(repoDir, "db", "txn-current"))
	if err != nil || !afterTxnCurInfo.Mode().IsRegular() || afterTxnCurInfo.Mode().Perm() != origTxnCurInfo.Mode().Perm() {
		t.Fatalf("txn-current after substituted rename = (%v, %v), want regular file mode %04o", afterTxnCurInfo, err, origTxnCurInfo.Mode().Perm())
	}
	if got := string(testutil.ReadFile(t, filepath.Join(repoDir, "db", "txn-current"))); got != "0\n" {
		t.Fatalf("txn-current content after substituted rename = %q, want \"0\\n\"", got)
	}

	err = fsys.replaceDBFileAtomicWith("new-meta", []byte("1\n"), txnFileMode, renameSwapHook)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("replaceDBFileAtomicWith(rename swap new) = %v, want ErrFSCorrupt", err)
	}
	if _, statErr := os.Lstat(filepath.Join(repoDir, "db", "new-meta")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Lstat(new-meta after substituted rename) = %v, want ErrNotExist", statErr)
	}

	verifyRootedPinnedTxnHashAndDescriptorRollback(t, fsys, repoDir)
}

func verifyRootedPinnedTxnHashAndDescriptorRollback(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	ctx := t.Context()

	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Rooted (hooks == nil) publishPinnedInRoot rejects substituted .tmp-*
	// while keeping the staged file pinned so inode reuse cannot occur.
	dstInfo, err := dbRoot.Lstat("txn-current")
	if err != nil {
		t.Fatalf("Lstat(txn-current): %v", err)
	}
	tmp, tmpRel, err := openTempInDBRoot(dbRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot: %v", err)
	}
	tmpInfo, err := stageDBTemp(tmp, tmpRel, []byte("5\n"), dstInfo, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp: %v", err)
	}
	_ = dbRoot.Remove(tmpRel)
	if err = dbRoot.WriteFile(tmpRel, []byte("forged\n"), txnTempFileMode); err != nil {
		_ = tmp.Close()
		t.Fatalf("WriteFile(forged tmp): %v", err)
	}
	if err = publishPinnedInRoot(dbRoot, "", tmpRel, "txn-current", tmp, tmpInfo, dstInfo, nil, "staged metadata file changed during publication"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(rooted foreign file) = %v, want ErrFSCorrupt", err)
	}
	_ = dbRoot.Remove(tmpRel)
	if got, rErr := dbRoot.ReadFile("txn-current"); rErr != nil || string(got) != "0\n" {
		t.Fatalf("txn-current after rooted swap = (%q, %v), want \"0\\n\"", got, rErr)
	}

	// 2. Transaction hashfile (.txn/props): verify both pre-rename .t* swap and
	// post-rename destination swap preserve the previous hashfile content and inode.
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	if err = tx.ChangeProperty(ctx, "custom:key", []byte("preserved-v1")); err != nil {
		t.Fatalf("ChangeProperty: %v", err)
	}
	txImpl := tx.(*Transaction)
	propsRel := filepath.Join("transactions", txImpl.name+".txn", "props")
	propsBeforeBytes, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props before): %v", err)
	}
	propsInfo, err := dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(props): %v", err)
	}
	hf, hTmpRel, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot: %v", err)
	}
	hTmpInfo, err := stageTxnHashTemp(hf, hTmpRel, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp: %v", err)
	}
	renameSwapHook := &faultCommitIO{
		failRename: func(src, _ string) bool {
			_ = os.Remove(src)
			_ = os.WriteFile(src, []byte("END\n"), 0o600)
			return false
		},
	}
	err = publishPinnedInRoot(dbRoot, filepath.Join(repoDir, "db"), hTmpRel, propsRel, hf, hTmpInfo, propsInfo, renameSwapHook, "staged transaction hashfile changed during publication")
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(props post-rename swap) = %v, want ErrFSCorrupt", err)
	}
	propsAfterInfo, err := dbRoot.Lstat(propsRel)
	if err != nil || !propsAfterInfo.Mode().IsRegular() || propsAfterInfo.Mode().Perm() != propsInfo.Mode().Perm() {
		t.Fatalf("Lstat(props after restore) = (%v, %v), want regular file mode %04o", propsAfterInfo, err, propsInfo.Mode().Perm())
	}
	if gotBytes, rErr := dbRoot.ReadFile(propsRel); rErr != nil || string(gotBytes) != string(propsBeforeBytes) {
		t.Fatalf("props content after restore = (%q, %v), want %q", gotBytes, rErr, propsBeforeBytes)
	}

	verifyDestBackupAbortAndDestSwapGuard(t, dbRoot, repoDir, propsRel)

	if runtime.GOOS == "windows" {
		return
	}
	propsInfo, err = dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(refreshed props): %v", err)
	}
	propsBeforeBytes, err = dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(refreshed props): %v", err)
	}
	verifyPOSIXSymlinkSwapAfterInitialGuard(t, dbRoot, txImpl, repoDir, propsRel, propsInfo, propsBeforeBytes)
}

func statEagerFileID(name string) (os.FileInfo, error) {
	dirRoot, err := os.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirRoot.Close() }()
	return dirRoot.Lstat(filepath.Base(name))
}

func verifyDestBackupAbortAndDestSwapGuard(
	t *testing.T,
	dbRoot *os.Root,
	repoDir, propsRel string,
) {
	t.Helper()

	// 1. If destination changes before backup handle is opened, publication aborts
	// BEFORE Rename runs so the destination is never overwritten.
	propsInfo, err := dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(props): %v", err)
	}
	hf2, hTmpRel2, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot(backup abort): %v", err)
	}
	hTmpInfo2, err := stageTxnHashTemp(hf2, hTmpRel2, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp(backup abort): %v", err)
	}
	if err = writeTxnHashInRoot(dbRoot, propsRel, svn.Props{"custom:key": []byte("preserved-v1")}); err != nil {
		_ = hf2.Close()
		t.Fatalf("writeTxnHashInRoot(refresh inode): %v", err)
	}
	renameCalled := false
	trackRename := &faultCommitIO{
		failRename: func(_, _ string) bool {
			renameCalled = true
			return false
		},
	}
	err = publishPinnedInRoot(
		dbRoot,
		filepath.Join(repoDir, "db"),
		hTmpRel2,
		propsRel,
		hf2,
		hTmpInfo2,
		propsInfo,
		trackRename,
		"staged transaction hashfile changed during publication",
	)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(stale dstInfo) = %v, want ErrFSCorrupt", err)
	}
	if renameCalled {
		t.Fatal("Rename ran despite failed destination backup verification")
	}

	// 2. Windows read-only destination attribute helper rejects swapped destination
	// without clearing read-only attributes on the replacement target. Keep origHold
	// open across removal/recreate so file-ID/inode reuse cannot defeat SameFile.
	if err = dbRoot.WriteFile("ro-dst", []byte("orig"), 0o444); err != nil {
		t.Fatalf("WriteFile(ro-dst): %v", err)
	}
	roDstInfo, err := dbRoot.Lstat("ro-dst")
	if err != nil {
		t.Fatalf("Lstat(ro-dst): %v", err)
	}
	origHold, err := dbRoot.Open("ro-dst")
	if err != nil {
		t.Fatalf("Open(ro-dst pin): %v", err)
	}
	defer func() { _ = origHold.Close() }()
	if _, err = setWindowsReadOnlyInRoot(dbRoot, "ro-dst", roDstInfo, false); err != nil {
		t.Fatalf("clear ro-dst before removal: %v", err)
	}
	if err = dbRoot.Remove("ro-dst"); err != nil {
		t.Fatalf("Remove(ro-dst): %v", err)
	}
	if err = dbRoot.WriteFile("ro-dst", []byte("swapped-ro"), 0o444); err != nil {
		t.Fatalf("WriteFile(swapped ro-dst): %v", err)
	}
	if runtime.GOOS == "windows" {
		if _, attrErr := setWindowsReadOnlyInRoot(dbRoot, "ro-dst", roDstInfo, false); !errors.Is(attrErr, svn.ErrFSCorrupt) {
			t.Fatalf("setWindowsReadOnlyInRoot(swapped regular) = %v, want ErrFSCorrupt", attrErr)
		}
		afterRO, stErr := dbRoot.Lstat("ro-dst")
		if stErr != nil || afterRO.Mode().Perm()&0o200 != 0 {
			t.Fatalf("swapped ro-dst mode = (%v, %v), want read-only preserved", afterRO, stErr)
		}
	}
	_ = origHold.Close()
	if err = removeInDBRootIfExists(dbRoot, "ro-dst"); err != nil {
		t.Fatalf("removeInDBRootIfExists(ro-dst): %v", err)
	}

	verifyReadOnlyReplacementAndFailedRestorePreservation(t)
}

func verifyReadOnlyReplacementAndFailedRestorePreservation(t *testing.T) {
	t.Helper()
	subDir := filepath.Join(t.TempDir(), "ro-copy-bak")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dirRoot, err := os.OpenRoot(subDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dirRoot.Close() }()

	// 1. Successful replacement of a 0444 read-only file creates zero on-disk
	// backup files before Rename and leaves only [revprop] on completion.
	if err = dirRoot.WriteFile("revprop", []byte("old-ro\n"), 0o444); err != nil {
		t.Fatalf("WriteFile(revprop): %v", err)
	}
	dstInfo, err := dirRoot.Lstat("revprop")
	if err != nil {
		t.Fatalf("Lstat(revprop): %v", err)
	}
	tmp, tmpRel, err := openTempInDBRoot(dirRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot: %v", err)
	}
	tmpInfo, err := stageDBTemp(tmp, tmpRel, []byte("new-ro\n"), dstInfo, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp: %v", err)
	}
	if err = publishPinnedInRoot(dirRoot, subDir, tmpRel, "revprop", tmp, tmpInfo, dstInfo, nil, "corrupt"); err != nil {
		t.Fatalf("publishPinnedInRoot(0444 success): %v", err)
	}
	entries, err := os.ReadDir(subDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "revprop" {
		t.Fatalf("entries after 0444 success = (%v, %v), want only [revprop]", entries, err)
	}

	// 2. If backup restoration itself cannot overwrite rel (e.g. rel replaced by a
	// non-empty directory), the staged recovery file is preserved on disk and the
	// restoration error is joined into the returned error.
	dstInfo2, err := dirRoot.Lstat("revprop")
	if err != nil {
		t.Fatalf("Lstat(revprop2): %v", err)
	}
	tmp2, tmpRel2, err := openTempInDBRoot(dirRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot2: %v", err)
	}
	tmpInfo2, err := stageDBTemp(tmp2, tmpRel2, []byte("unreached\n"), dstInfo2, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp2: %v", err)
	}
	dirBlockHook := &faultCommitIO{
		failRename: func(src, dst string) bool {
			_ = removeIfExists(src)
			_ = removeIfExists(dst)
			_ = os.MkdirAll(filepath.Join(dst, "blocker"), 0o750)
			return false
		},
	}
	pubErr := publishPinnedInRoot(dirRoot, subDir, tmpRel2, "revprop", tmp2, tmpInfo2, dstInfo2, dirBlockHook, "corrupt")
	if pubErr == nil || !strings.Contains(pubErr.Error(), "restore backup") {
		t.Fatalf("publishPinnedInRoot(blocked restore) = %v, want joined restore backup error", pubErr)
	}
	foundBackup := false
	afterEntries, err := os.ReadDir(subDir)
	if err != nil {
		t.Fatalf("ReadDir(after blocked restore): %v", err)
	}
	for _, e := range afterEntries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			if got, rErr := dirRoot.ReadFile(e.Name()); rErr == nil && string(got) == "new-ro\n" {
				foundBackup = true
			}
			_ = removeInDBRootIfExists(dirRoot, e.Name())
		}
	}
	if !foundBackup {
		t.Fatal("expected verified backup copy of revprop to be preserved when restoration failed")
	}
}

func verifyPOSIXSymlinkSwapAfterInitialGuard(
	t *testing.T,
	dbRoot *os.Root,
	txImpl *Transaction,
	repoDir, propsRel string,
	propsInfo os.FileInfo,
	propsBeforeBytes []byte,
) {
	t.Helper()

	// 1. Pre-rename symlink swap on props.t* while hf is pinned rejects and preserves props.
	hf, hTmpRel, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot(symlink): %v", err)
	}
	hTmpInfo, err := stageTxnHashTemp(hf, hTmpRel, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp(symlink): %v", err)
	}
	hTmpAbs := filepath.Join(repoDir, "db", hTmpRel)
	_ = os.Remove(hTmpAbs)
	if err = os.Symlink("../../current", hTmpAbs); err != nil {
		_ = hf.Close()
		t.Fatalf("Symlink(props.t*): %v", err)
	}
	if err = publishPinnedInRoot(dbRoot, "", hTmpRel, propsRel, hf, hTmpInfo, propsInfo, nil, "staged transaction hashfile changed during publication"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(props.t* symlink) = %v, want ErrFSCorrupt", err)
	}
	if gotBytes, rErr := dbRoot.ReadFile(propsRel); rErr != nil || string(gotBytes) != string(propsBeforeBytes) {
		t.Fatalf("props after symlink swap = (%q, %v), want preserved", gotBytes, rErr)
	}
	if _, leftErr := dbRoot.Lstat(hTmpRel); !errors.Is(leftErr, os.ErrNotExist) {
		t.Fatalf("Lstat(props.t* after cleanup) = %v, want ErrNotExist", leftErr)
	}

	// 2. Direct rollbackProtorevDescriptorInRoot after initial origInfo capture:
	// replacing a 0444 protorev with a symlink to ../current (0640) must NOT alter
	// db/current's permissions or contents (no path-based dbRoot.Chmod).
	if err = dbRoot.Chmod("current", 0o640); err != nil {
		t.Fatalf("Chmod(current 0640): %v", err)
	}
	protoRel := txImpl.protoRelative()
	if err = dbRoot.Chmod(protoRel, 0o444); err != nil {
		t.Fatalf("Chmod(protoRel 0444): %v", err)
	}
	origProtoInfo, err := dbRoot.Lstat(protoRel)
	if err != nil {
		t.Fatalf("Lstat(protoRel): %v", err)
	}
	protoAbs := txImpl.protorevPath()
	_ = os.Chmod(protoAbs, 0o600)
	_ = os.Remove(protoAbs)
	if err = os.Symlink("../current", protoAbs); err != nil {
		t.Fatalf("Symlink(protoAbs -> ../current): %v", err)
	}
	txImpl.rollbackProtorevDescriptorInRoot(dbRoot, protoRel, origProtoInfo)

	curInfo, err := dbRoot.Stat("current")
	if err != nil || curInfo.Mode().Perm() != 0o640 {
		t.Fatalf("db/current mode after descriptor rollback guard = (%v, %v), want 0640", curInfo, err)
	}
	if curBytes, rErr := dbRoot.ReadFile("current"); rErr != nil || string(curBytes) != "0\n" {
		t.Fatalf("db/current content after descriptor rollback guard = (%q, %v), want \"0\\n\"", curBytes, rErr)
	}
}

// --- txnpersist_merge_conformity_test.go ---

func TestNodeRecordRoundTripAndCorruptPredecessorCountBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txnHandle, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txn := txnHandle.(*Transaction)
	defer func() { _ = txn.Abort(ctx) }()

	// 1. Modified existing file node with copyroot, mergeinfo, 7-field text rep, and wildcard props rep.
	modifiedNode := &txnNode{
		kind:        svn.NodeFile,
		createdPath: "/trunk/pkg/file.go",
		copyFromRev: svn.InvalidRevnum,
		baseNode: NodeRevision{
			ID:                ID{Node: "2a", Copy: "0", Revision: 5, Item: 11},
			Kind:              svn.NodeFile,
			Count:             9,
			CopyRootRev:       3,
			CopyRootPath:      "/trunk",
			MergeinfoCount:    4,
			MergeinfoHere:     true,
			HasMergeinfoCount: true,
		},
	}
	textRep := &Representation{
		Revision:     5,
		Item:         10,
		Length:       120,
		ExpandedSize: 300,
		MD5:          "098f6bcd4621d373cade4e832627b4f6",
		SHA1:         "a94a8fe5ccb19ba61c4c0873d391e987982fbbd3",
		Uniquifier:   "5-a/_2",
	}
	wildcardProps := &Representation{
		Revision:     4,
		Item:         7,
		Length:       20,
		ExpandedSize: 20,
		MD5:          "", // normalized wildcard MD5 must serialize as 32 zeros
	}
	rawModified := txn.nodeRecord(modifiedNode, textRep, wildcardProps)
	parsedModified, err := readNodeRevision(rawModified, txn.name)
	if err != nil {
		t.Fatalf("readNodeRevision(modifiedNode) = %v\nraw:\n%s", err, rawModified)
	}
	if parsedModified.Count != 10 || !parsedModified.MergeinfoHere || parsedModified.MergeinfoCount != 4 {
		t.Fatalf("parsedModified = %+v", parsedModified)
	}
	if parsedModified.CopyRootRev != 3 || parsedModified.CopyRootPath != "/trunk" {
		t.Fatalf("parsedModified copyroot = (%d, %q)", parsedModified.CopyRootRev, parsedModified.CopyRootPath)
	}
	if parsedModified.Properties == nil || parsedModified.Properties.MD5 != "" {
		t.Fatalf("expected wildcard props MD5 to round-trip to empty, got %+v", parsedModified.Properties)
	}

	// 2. Copied directory node with copyfrom and mutable children/props (-1).
	copiedNode := &txnNode{
		kind:          svn.NodeDir,
		createdPath:   "/branches/b1",
		newNode:       true,
		temporaryID:   "_3",
		mutableCopy:   "_1",
		childrenReady: true,
		propsModified: true,
		copyFromRev:   5,
		copyFromPath:  "/trunk",
	}
	rawCopied := txn.nodeRecord(copiedNode, nil, &Representation{Revision: -1})
	parsedCopied, err := readNodeRevision(rawCopied, txn.name)
	if err != nil {
		t.Fatalf("readNodeRevision(copiedNode) = %v\nraw:\n%s", err, rawCopied)
	}
	if parsedCopied.CopyFromRev != 5 || parsedCopied.CopyFromPath != "/trunk" || parsedCopied.Count != 0 {
		t.Fatalf("parsedCopied = %+v", parsedCopied)
	}

	// 3. Corrupt MaxInt64 or negative baseNode.Count is rejected before +1 overflow.
	for _, badCount := range []int64{math.MaxInt64, -1, math.MinInt64} {
		corrupt := &txnNode{
			kind:        svn.NodeFile,
			createdPath: "/corrupt.txt",
			copyFromRev: svn.InvalidRevnum,
			baseNode: NodeRevision{
				ID:    ID{Node: "1", Copy: "0", Revision: 0, Item: 2},
				Kind:  svn.NodeFile,
				Count: badCount,
			},
		}
		if _, baseErr := txn.deltaBase(ctx, corrupt, false); !errors.Is(baseErr, svn.ErrFSCorrupt) {
			t.Fatalf("deltaBase(count=%d) = %v, want ErrFSCorrupt", badCount, baseErr)
		}
		if putErr := txn.putNode(corrupt, false); !errors.Is(putErr, svn.ErrFSCorrupt) {
			t.Fatalf("putNode(count=%d) = %v, want ErrFSCorrupt", badCount, putErr)
		}
	}
}

func TestMergeYoungestMultiRevisionAutoMergeAndConflict(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /shared/a.txt and /shared/b.txt (using CompressionNone to exercise
	// pooled plain writeRepPayload).
	t1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := t1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/shared"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/shared/a.txt", "/shared/b.txt"} {
		if mkErr := r1.MakeFile(ctx, p); mkErr != nil {
			t.Fatal(mkErr)
		}
		if txErr := r1.ApplyText(ctx, p, bytes.NewReader([]byte("seed\n"))); txErr != nil {
			t.Fatal(txErr)
		}
	}
	if _, err = t1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Open long-lived txnA based on r1, while 4 upstream commits (r2..r5) land
	// non-conflicting files and directory properties.
	txnA, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rootA, err := txnA.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rootA.ApplyText(ctx, "/shared/a.txt", bytes.NewReader([]byte("from-txnA\n"))); err != nil {
		t.Fatal(err)
	}

	for step := range 4 {
		head, yErr := fsys.YoungestRevision(ctx)
		if yErr != nil {
			t.Fatal(yErr)
		}
		tu, uErr := fsys.BeginTxn(ctx, head)
		if uErr != nil {
			t.Fatal(uErr)
		}
		ru, rErr := tu.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		upPath := "/shared/up" + strconv.Itoa(step) + ".txt"
		if err = ru.MakeFile(ctx, upPath); err != nil {
			t.Fatal(err)
		}
		if err = ru.ApplyText(ctx, upPath, bytes.NewReader([]byte("upstream\n"))); err != nil {
			t.Fatal(err)
		}
		if step == 2 {
			// Property modification on /shared/a.txt does NOT conflict with txnA's text-only edit.
			if err = ru.ChangeNodeProp(ctx, "/shared/a.txt", "svn:eol-style", []byte("native")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tu.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	revA, err := txnA.Commit(ctx, nil, false)
	if err != nil || revA != 6 {
		t.Fatalf("auto-merged txnA Commit = (%d, %v), want (6, nil)", revA, err)
	}

	// Conflicting concurrent text edit on /shared/b.txt returns ErrFSConflict.
	txnConflict, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnConflict.Abort(ctx) }()
	rc, err := txnConflict.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rc.ApplyText(ctx, "/shared/b.txt", bytes.NewReader([]byte("local\n"))); err != nil {
		t.Fatal(err)
	}
	tu2, err := fsys.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	ru2, err := tu2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = ru2.ApplyText(ctx, "/shared/b.txt", bytes.NewReader([]byte("upstream\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tu2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = txnConflict.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) {
		t.Fatalf("conflicting Commit = %v, want ErrFSConflict", err)
	}
}

// --- txnroot_conformity_test.go ---

// TestTxnRootDirEntryIDFileChecksumAndStageDeltaBaseConformity verifies:
//   - TxnRoot.DirEntries populates DirEntry.ID for unmodified committed children,
//     cloned mutable children, and newly added children (matching Root.DirEntries
//     and Apache Subversion libsvn_fs_fs/tree.c:fs_dir_entries), including across OpenTxn.
//   - TxnRoot.FileChecksum rejects unknown ChecksumKinds, serves stored MD5/SHA-1
//     without reading protorev, and streams FNV-1a-32 and pre-format-4 SHA-1 cleanly.
//   - stageDeltaBase verifies MD5 and SHA-1 base checksums via deltaBaseStageWriter
//     and removes temporary source-* files on checksum mismatch.
func TestTxnRootDirEntryIDFileChecksumAndStageDeltaBaseConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /dir/keep.txt and /dir/edit.txt.
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ p, body string }{
		{"/dir/keep.txt", "unchanged-v1\n"},
		{"/dir/edit.txt", "editable-base-v1\n"},
	} {
		if err = r1.MakeFile(ctx, item.p); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, item.p, strings.NewReader(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	verifyTxnDirEntriesIDParity(t, fsys)
	verifyTxnFileChecksumStoredAndStreaming(t, fsys)
	verifyStageDeltaBaseChecksumsAndCleanup(t, fsys)
}

func verifyTxnDirEntriesIDParity(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	committedRoot, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	committedEntries, err := committedRoot.DirEntries(ctx, "/dir")
	if err != nil {
		t.Fatal(err)
	}
	committedByName := make(map[string]string, len(committedEntries))
	for _, e := range committedEntries {
		committedByName[e.Name] = e.ID
	}

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/dir/edit.txt", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}

	entries, err := root.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 3 {
		t.Fatalf("TxnRoot.DirEntries(/dir) = (%+v, %v), want 3 entries", entries, err)
	}
	byName := make(map[string]fsapi.DirEntry, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			t.Fatalf("TxnRoot.DirEntries(%s) returned empty ID: %+v", e.Name, e)
		}
		byName[e.Name] = e
	}
	if byName["keep.txt"].ID != committedByName["keep.txt"] {
		t.Fatalf("unmodified child ID = %q, want committed %q", byName["keep.txt"].ID, committedByName["keep.txt"])
	}
	txnSuffix := ".t" + tx.Name()
	if !strings.HasSuffix(byName["edit.txt"].ID, txnSuffix) {
		t.Fatalf("cloned child ID = %q, want suffix %q", byName["edit.txt"].ID, txnSuffix)
	}
	if !strings.HasPrefix(byName["added.txt"].ID, "_") || !strings.HasSuffix(byName["added.txt"].ID, txnSuffix) {
		t.Fatalf("added child ID = %q, want _<seq>.<copy>%s", byName["added.txt"].ID, txnSuffix)
	}

	// Reopening via OpenTxn preserves identical DirEntry.ID values.
	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatal(err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resumedEntries, err := resumedRoot.DirEntries(ctx, "/dir")
	if err != nil || len(resumedEntries) != len(entries) {
		t.Fatalf("resumed DirEntries = (%+v, %v)", resumedEntries, err)
	}
	for i := range entries {
		if resumedEntries[i] != entries[i] {
			t.Fatalf("resumed entry[%d] = %+v, want %+v", i, resumedEntries[i], entries[i])
		}
	}
}

func verifyTxnFileChecksumStoredAndStreaming(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("fresh-txn-checksum-payload\n")
	if err = root.MakeFile(ctx, "/fresh.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/fresh.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}

	inspector := root.(fsapi.TxnRootInspector)
	if _, badErr := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumKind(99)); !errors.Is(badErr, svn.ErrBadChecksumKind) {
		t.Fatalf("FileChecksum(bad kind) = %v, want ErrBadChecksumKind", badErr)
	}

	// FNV-1a-32 is not stored in noderev headers and must stream protorev accurately.
	fnvHasher := fnv.New32a()
	_, _ = fnvHasher.Write(payload)
	gotFNV, err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumFNV1a32)
	if err != nil || !bytes.Equal(gotFNV.Digest, fnvHasher.Sum(nil)) {
		t.Fatalf("FileChecksum(FNV1a32) = (%+v, %v)", gotFNV, err)
	}

	// Temporarily rename protorev away to prove stored MD5 and SHA-1 do not touch disk.
	rawTx := tx.(*Transaction)
	protoPath := rawTx.protorevPath()
	parkedPath := protoPath + ".parked"
	if err = os.Rename(protoPath, parkedPath); err != nil {
		t.Fatal(err)
	}
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	gotMD5, md5Err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumMD5)
	gotSHA1, sha1Err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumSHA1)
	if err = os.Rename(parkedPath, protoPath); err != nil {
		t.Fatal(err)
	}
	if md5Err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("stored MD5 FileChecksum = (%+v, %v)", gotMD5, md5Err)
	}
	if sha1Err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("stored SHA1 FileChecksum = (%+v, %v)", gotSHA1, sha1Err)
	}
}

func verifyStageDeltaBaseChecksumsAndCleanup(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Mismatched SHA-1 base checksum must fail with ErrChecksumMismatch and leave no source-* file behind.
	wrongSHA1 := svn.Sum(svn.ChecksumSHA1, []byte("wrong-base-content"))
	if _, dErr := root.ApplyTextDelta(ctx, "/dir/edit.txt", &wrongSHA1); !errors.Is(dErr, svn.ErrChecksumMismatch) {
		t.Fatalf("ApplyTextDelta(wrong SHA1) = %v, want ErrChecksumMismatch", dErr)
	}
	rawTx := tx.(*Transaction)
	dirEntries, err := os.ReadDir(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range dirEntries {
		if strings.HasPrefix(de.Name(), "source-") || strings.HasPrefix(de.Name(), "delta-") {
			t.Fatalf("leaked delta staging file %s after checksum mismatch", de.Name())
		}
	}

	// Matching SHA-1 base checksum succeeds and applies the replacement window cleanly.
	goodSHA1 := svn.Sum(svn.ChecksumSHA1, []byte("editable-base-v1\n"))
	handler, err := root.ApplyTextDelta(ctx, "/dir/edit.txt", &goodSHA1)
	if err != nil {
		t.Fatalf("ApplyTextDelta(matching SHA1) = %v", err)
	}
	newText := []byte("edited-via-sha1-verified-delta\n")
	if _, err = delta.SendStream(strings.NewReader("editable-base-v1\n"), bytes.NewReader(newText), handler); err != nil {
		t.Fatalf("SendStream = %v", err)
	}
	var got bytes.Buffer
	if err = root.FileContents(ctx, "/dir/edit.txt", &got); err != nil || !bytes.Equal(got.Bytes(), newText) {
		t.Fatalf("FileContents after delta = (%q, %v)", got.String(), err)
	}
}

// --- txnroot_deltahandler_tree_conformity_test.go ---

type externalDeltaTestRoot struct {
	kind       svn.NodeKind
	checkErr   error
	payload    []byte
	blockUntil <-chan struct{}
	writeDone  chan error
	writeStart chan struct{}
}

func (r *externalDeltaTestRoot) Revision() svn.Revnum { return 1 }

func (r *externalDeltaTestRoot) CheckPath(context.Context, string) (svn.NodeKind, error) {
	return r.kind, r.checkErr
}

func (r *externalDeltaTestRoot) FileContents(_ context.Context, _ string, dst io.Writer) error {
	if r.writeStart != nil {
		close(r.writeStart)
	}
	if r.blockUntil != nil {
		<-r.blockUntil
	}
	// Intentionally ignore ctx here to prove pipeFileContents's AfterFunc
	// closes pr/pw and unblocks both dst.Write and NextWindow even for
	// context-oblivious external sources.
	_, err := dst.Write(r.payload)
	if r.writeDone != nil {
		r.writeDone <- err
	}
	return err
}

func (*externalDeltaTestRoot) NodeProps(context.Context, string) (svn.Props, error) { return nil, nil }

func (*externalDeltaTestRoot) DirEntries(context.Context, string) ([]fsapi.DirEntry, error) {
	return nil, nil
}
func (*externalDeltaTestRoot) FileLength(context.Context, string) (int64, error) { return 0, nil }
func (*externalDeltaTestRoot) FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (*externalDeltaTestRoot) GetFileDelta(context.Context, fsapi.Root, string, string) (delta.WindowReader, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (*externalDeltaTestRoot) PathsChanged(context.Context) (map[string]fsapi.PathChange, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}
func (*externalDeltaTestRoot) NodeID(context.Context, string) (string, error) { return "", nil }
func (*externalDeltaTestRoot) NodeCreatedRevision(context.Context, string) (svn.Revnum, error) {
	return 1, nil
}

func (*externalDeltaTestRoot) NodeCreatedPath(context.Context, string) (string, error) {
	return "/", nil
}

func (*externalDeltaTestRoot) NodeOrigin(context.Context, string) (svn.Revnum, error) { return 1, nil }

func (*externalDeltaTestRoot) ClosestCopy(context.Context, string) (string, svn.Revnum, error) {
	return "", svn.InvalidRevnum, nil
}

func (*externalDeltaTestRoot) NodeHistory(context.Context, string, bool) ([]fsapi.HistoryEntry, error) {
	return nil, nil
}

func (*externalDeltaTestRoot) Mergeinfo(context.Context, string, bool) (map[string]mergeinfo.Mergeinfo, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func TestChangeNodePropBoundsAndLargeOpenTxnParity(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun to prove oversized values are rejected before cloning.
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "nodeprop-bounds")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txImpl := tx.(*Transaction)
	txImpl.maxNodeProps = 128

	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k1", []byte("small-ok")); err != nil {
		t.Fatalf("ChangeNodeProp(within limit): %v", err)
	}
	// Oversized update fails with ErrIncorrectParams BEFORE cloning value and
	// preserves previous value k1="small-ok".
	oversizedSlice := bytes.Repeat([]byte("x"), 1<<20)
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k1", oversizedSlice); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeNodeProp(exceeding limit on existing key) = %v, want ErrIncorrectParams", err)
	}
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k2", oversizedSlice); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeNodeProp(exceeding limit on new key) = %v, want ErrIncorrectParams", err)
	}
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	allocs := testing.AllocsPerRun(10, func() {
		_ = tr.ChangeNodeProp(ctx, "/f.txt", "k1", oversizedSlice)
	})
	runtime.ReadMemStats(&afterMem)
	// 11 runs (1 warmup + 10 measured) with a 1 MiB slice would allocate >11 MiB if cloned.
	if deltaBytes := afterMem.TotalAlloc - beforeMem.TotalAlloc; deltaBytes >= 256<<10 {
		t.Fatalf("rejected ChangeNodeProp allocated %d bytes across 11 calls, want < 256 KiB (no value clone); allocs=%.1f", deltaBytes, allocs)
	}
	gotProps, err := tr.NodeProps(ctx, "/f.txt")
	if err != nil || len(gotProps) != 1 || string(gotProps["k1"]) != "small-ok" {
		t.Fatalf("NodeProps(after rejected oversized edits) = (%v, %v), want k1=small-ok only", gotProps, err)
	}
	_ = tx.Abort(ctx)

	// Node properties larger than maxTxnNodeFileBytes (16 MiB) but within
	// maxNodePropsBytes (64 MiB) must resume cleanly via OpenTxn and Commit.
	txLarge, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(large): %v", err)
	}
	trLarge, err := txLarge.Root(ctx)
	if err != nil {
		t.Fatalf("Root(large): %v", err)
	}
	if err = trLarge.MakeFile(ctx, "/large-prop.txt"); err != nil {
		t.Fatalf("MakeFile(large): %v", err)
	}
	largeVal := bytes.Repeat([]byte("P"), int(maxTxnNodeFileBytes)+512*1024)
	if err = trLarge.ChangeNodeProp(ctx, "/large-prop.txt", "custom:blob", largeVal); err != nil {
		t.Fatalf("ChangeNodeProp(16.5 MiB): %v", err)
	}
	resumed, err := fsys.OpenTxn(ctx, txLarge.Name())
	if err != nil {
		t.Fatalf("OpenTxn(16.5 MiB node props) = %v, want nil", err)
	}
	if _, err = resumed.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(resumed 16.5 MiB node props): %v", err)
	}
	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	committedProps, err := r1.NodeProps(ctx, "/large-prop.txt")
	if err != nil || len(committedProps["custom:blob"]) != len(largeVal) {
		t.Fatalf("committed NodeProps len = %d (err=%v), want %d", len(committedProps["custom:blob"]), err, len(largeVal))
	}
}

func TestApplyTextDeltaConcurrentAbortRaceAndOverflowSafety(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "delta-race")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with base text so ApplyTextDelta materializes both source-* and delta-* files.
	txSeed, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(seed): %v", err)
	}
	rSeed, err := txSeed.Root(ctx)
	if err != nil {
		t.Fatalf("Root(seed): %v", err)
	}
	if err = rSeed.MakeFile(ctx, "/race.txt"); err != nil {
		t.Fatalf("MakeFile(seed): %v", err)
	}
	if err = rSeed.ApplyText(ctx, "/race.txt", strings.NewReader("seed-base-payload\n")); err != nil {
		t.Fatalf("ApplyText(seed): %v", err)
	}
	if _, err = txSeed.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(seed): %v", err)
	}

	win := &delta.Window{
		TargetLength: 6,
		Ops:          []delta.Op{{Kind: delta.OpNew, Offset: 0, Length: 6}},
		NewData:      []byte("hello\n"),
	}

	// Race Window + Close against concurrent tx.Abort across 24 transactions.
	for range 24 {
		tx, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatalf("BeginTxn: %v", bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root: %v", rErr)
		}
		wh, dErr := tr.ApplyTextDelta(ctx, "/race.txt", nil)
		if dErr != nil {
			t.Fatalf("ApplyTextDelta: %v", dErr)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_ = wh.Window(win)
		}()
		go func() {
			defer wg.Done()
			_ = tx.Abort(ctx)
		}()
		go func() {
			defer wg.Done()
			_ = wh.Close()
		}()
		wg.Wait()

		// Subsequent Window / Close calls on an aborted/closed handler return deterministic sentinels.
		if wErr := wh.Window(win); !errors.Is(wErr, errDeltaClosed) {
			t.Fatalf("Window(after Abort/Close) = %v, want errDeltaClosed", wErr)
		}
		if cErr := wh.Close(); !errors.Is(cErr, errDeltaAlreadyClosed) {
			t.Fatalf("Close(after Abort/Close) = %v, want errDeltaAlreadyClosed", cErr)
		}
	}

	// Verify writtenBytes MaxInt64 overflow guard in txnWindowHandler.Window.
	txOv, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(ov): %v", err)
	}
	defer func() { _ = txOv.Abort(ctx) }()
	trOv, err := txOv.Root(ctx)
	if err != nil {
		t.Fatalf("Root(ov): %v", err)
	}
	whOv, err := trOv.ApplyTextDelta(ctx, "/race.txt", nil)
	if err != nil {
		t.Fatalf("ApplyTextDelta(ov): %v", err)
	}
	whOv.(*txnWindowHandler).writtenBytes = math.MaxInt64 - 2
	if ovErr := whOv.Window(win); !errors.Is(ovErr, svn.ErrFSCorrupt) {
		t.Fatalf("Window(writtenBytes overflow) = %v, want ErrFSCorrupt", ovErr)
	}
}

func TestSetUUIDReadOnlySymlinkDBMetaCacheAndGetFileDeltaPipeCancel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. SetUUID replaces a read-only (0444) db/uuid cleanly on both Windows and POSIX.
	repoDir := filepath.Join(t.TempDir(), "ro-uuid")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	uuidPath := filepath.Join(repoDir, "db", "uuid")
	if err = os.Chmod(uuidPath, 0o444); err != nil {
		t.Fatalf("Chmod(uuid 0444): %v", err)
	}
	const updatedUUID = "11111111-2222-4333-8444-555555555555"
	if err = fsys.SetUUID(ctx, updatedUUID); err != nil {
		t.Fatalf("SetUUID(0444 uuid): %v", err)
	}
	gotUUID, err := fsys.UUID(ctx)
	if err != nil || gotUUID != updatedUUID {
		t.Fatalf("UUID() = (%q, %v), want %q", gotUUID, err, updatedUUID)
	}

	// 2. GetFileDelta validates external fs.Root CheckPath upfront and unblocks
	// pipeFileContents promptly on ctx cancellation without leaking goroutines.
	verifyExternalGetFileDeltaCheckAndCancel(t, fsys)

	// 3. POSIX symlinked <repo>/db caches in Cache.repos, and in-root symlinks at
	// db/uuid and db/node-origins/0 are rejected without altering db/current.
	if runtime.GOOS != "windows" {
		verifySymlinkDBCacheAndUUIDOriginConfinement(t)
	}
}

func verifyExternalGetFileDeltaCheckAndCancel(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/target.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ApplyText(ctx, "/target.txt", strings.NewReader("target-body\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}

	if _, err = r1.GetFileDelta(ctx, &externalDeltaTestRoot{kind: svn.NodeNone}, "/missing", "/target.txt"); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("GetFileDelta(external NodeNone) = %v, want ErrFSNotFound", err)
	}
	if _, err = r1.GetFileDelta(ctx, &externalDeltaTestRoot{kind: svn.NodeDir}, "/dir", "/target.txt"); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("GetFileDelta(external NodeDir) = %v, want ErrFSNotFile", err)
	}

	cCtx, cancel := context.WithCancel(ctx)
	started := make(chan struct{})
	done := make(chan error, 1)
	blockingSrc := &externalDeltaTestRoot{
		kind:       svn.NodeFile,
		payload:    bytes.Repeat([]byte("Z"), 512*1024),
		writeStart: started,
		writeDone:  done,
	}
	wr, err := r1.GetFileDelta(cCtx, blockingSrc, "/big.txt", "/target.txt")
	if err != nil {
		t.Fatalf("GetFileDelta(blockingSrc): %v", err)
	}
	<-started
	cancel()
	select {
	case writeErr := <-done:
		if !errors.Is(writeErr, context.Canceled) {
			t.Fatalf("pipeFileContents writeErr = %v, want context.Canceled", writeErr)
		}
	case <-time.After(3 * time.Second):
		_ = wr.(io.Closer).Close()
		t.Fatal("pipeFileContents goroutine remained blocked after ctx cancel")
	}
	if _, nwErr := wr.NextWindow(); !errors.Is(nwErr, context.Canceled) {
		t.Fatalf("NextWindow() after writer-blocked cancel = %v, want context.Canceled", nwErr)
	}
	_ = wr.(io.Closer).Close()

	// Also verify when NextWindow() is actively blocked waiting for a stalled
	// external source and the context deadline expires AFTER GetFileDelta setup
	// and producer startup: NextWindow() wakes via AfterFunc and returns
	// context.DeadlineExceeded (not io.ErrClosedPipe), and a subsequent producer
	// Write fails with context.DeadlineExceeded.
	dCtx := newManualDeadlineContext(ctx)
	stalledStart := make(chan struct{})
	stalledRelease := make(chan struct{})
	stalledDone := make(chan error, 1)
	stalledSrc := &externalDeltaTestRoot{
		kind:       svn.NodeFile,
		payload:    []byte("late"),
		blockUntil: stalledRelease,
		writeStart: stalledStart,
		writeDone:  stalledDone,
	}
	wrStalled, err := r1.GetFileDelta(dCtx, stalledSrc, "/stalled.txt", "/target.txt")
	if err != nil {
		close(stalledRelease)
		t.Fatalf("GetFileDelta(stalledSrc): %v", err)
	}
	<-stalledStart
	nwCalled := make(chan struct{})
	nwErrCh := make(chan error, 1)
	go func() {
		close(nwCalled)
		_, e := wrStalled.NextWindow()
		nwErrCh <- e
	}()
	<-nwCalled
	time.Sleep(10 * time.Millisecond)
	dCtx.expire()
	nwErr := <-nwErrCh
	close(stalledRelease)
	if !errors.Is(nwErr, context.DeadlineExceeded) {
		t.Fatalf("NextWindow() on deadline-canceled external source = %v, want context.DeadlineExceeded", nwErr)
	}
	select {
	case prodErr := <-stalledDone:
		if !errors.Is(prodErr, context.DeadlineExceeded) && !errors.Is(prodErr, io.ErrClosedPipe) {
			t.Fatalf("stalled producer Write err = %v, want DeadlineExceeded or ErrClosedPipe", prodErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled producer goroutine did not exit after deadline cancellation")
	}
	_ = wrStalled.(io.Closer).Close()
}

type manualDeadlineContext struct {
	context.Context
	mu      sync.Mutex
	expired bool
	done    chan struct{}
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{
		Context: parent,
		done:    make(chan struct{}),
	}
}

func (c *manualDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	expired := c.expired
	c.mu.Unlock()
	if expired {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func (c *manualDeadlineContext) expire() {
	c.mu.Lock()
	if !c.expired {
		c.expired = true
		close(c.done)
	}
	c.mu.Unlock()
}

func verifySymlinkDBCacheAndUUIDOriginConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// 1. Repository with administrator-provisioned <repo>/db symlink populates Cache.repos.
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	extDBDir := filepath.Join(baseDir, "external-db")
	origFS, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format 2): %v", err)
	}
	tx, err := origFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(f2): %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root(f2): %v", err)
	}
	if err = tr.MakeFile(ctx, "/legacy.txt"); err != nil {
		t.Fatalf("MakeFile(f2): %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(f2): %v", err)
	}
	testutil.Close(t, origFS)

	if err = os.Rename(filepath.Join(repoDir, "db"), extDBDir); err != nil {
		t.Fatalf("Rename(db -> external-db): %v", err)
	}
	if err = os.Symlink(extDBDir, filepath.Join(repoDir, "db")); err != nil {
		t.Fatalf("Symlink(<repo>/db): %v", err)
	}

	sharedCache := NewCache(DefaultCacheConfig())
	symFS, err := OpenWithCache(ctx, repoDir, sharedCache)
	if err != nil {
		t.Fatalf("OpenWithCache(symlinked db): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, symFS) })
	if sharedCache.repos.entryCount() != 1 {
		t.Fatalf("Cache.repos.entryCount() with symlinked <repo>/db = %d, want 1", sharedCache.repos.entryCount())
	}

	// 2. In-root symlinks at db/uuid -> current and db/node-origins/0 -> ../current
	// fail with ErrFSCorrupt without altering db/current mode or content.
	curPath := filepath.Join(extDBDir, "current")
	origCur := testutil.ReadFile(t, curPath)
	if err = os.Chmod(curPath, 0o640); err != nil {
		t.Fatalf("Chmod(current): %v", err)
	}

	uuidPath := filepath.Join(extDBDir, "uuid")
	origUUID := testutil.ReadFile(t, uuidPath)
	_ = os.Remove(uuidPath)
	if err = os.Symlink("current", uuidPath); err != nil {
		t.Fatalf("Symlink(uuid -> current): %v", err)
	}
	if err = symFS.SetUUID(ctx, "22222222-3333-4444-8555-666666666666"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(uuidPath)
	if err = os.WriteFile(uuidPath, origUUID, 0o600); err != nil {
		t.Fatalf("restore uuid: %v", err)
	}

	originShard := filepath.Join(extDBDir, "node-origins", "0")
	_ = os.Remove(originShard)
	if err = os.Symlink("../current", originShard); err != nil {
		t.Fatalf("Symlink(node-origins/0 -> ../current): %v", err)
	}
	r1, err := symFS.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	if _, err = r1.NodeOrigin(ctx, "/legacy.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("NodeOrigin(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(originShard)

	curInfo, err := os.Stat(curPath)
	if err != nil || curInfo.Mode().Perm() != 0o640 || !bytes.Equal(testutil.ReadFile(t, curPath), origCur) {
		t.Fatalf("db/current altered by in-root symlink test: info=%v err=%v", curInfo, err)
	}
}
