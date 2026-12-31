package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type shortAcceptWriter struct {
	limit int
}

func (w *shortAcceptWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return min(w.limit, len(p)-1), nil
}

func TestRootFileContentsShortWriteOnCachedAndUncachedPaths(t *testing.T) {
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
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	const smallBody = "cached fulltext payload\n"
	largeBody := bytes.Repeat([]byte("L"), maxCachedFulltextBytes+1024)

	for _, f := range []struct {
		path string
		body []byte
	}{
		{path: "/small.txt", body: []byte(smallBody)},
		{path: "/large.txt", body: largeBody},
	} {
		if err = txRoot.MakeFile(ctx, f.path); err != nil {
			t.Fatalf("MakeFile(%s): %v", f.path, err)
		}
		if err = txRoot.ApplyText(ctx, f.path, bytes.NewReader(f.body)); err != nil {
			t.Fatalf("ApplyText(%s): %v", f.path, err)
		}
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	root, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}

	// First call populates Cache.texts and checks short write; second call hits Cache.texts directly.
	for i := range 2 {
		if err = root.FileContents(ctx, "/small.txt", &shortAcceptWriter{limit: 4}); !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("small FileContents attempt %d = %v, want io.ErrShortWrite", i, err)
		}
	}
	if err = root.FileContents(ctx, "/large.txt", &shortAcceptWriter{limit: 16}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("large FileContents = %v, want io.ErrShortWrite", err)
	}
}

func TestRootFileChecksumConcurrentPooledDigests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Format 2 omits SHA-1 from on-disk representations, exercising the streaming
	// pooled SHA-1 and FNV-1a paths in (*Root).FileChecksum.
	repoDir := filepath.Join(t.TempDir(), "f2")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format=2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	payload := []byte("format-2 checksum payload for pooled hasher verification\n")
	if err = txRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/f.txt", bytes.NewReader(payload)); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	root, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}

	wantMD5 := svn.Sum(svn.ChecksumMD5, payload)
	wantSHA1 := svn.Sum(svn.ChecksumSHA1, payload)
	wantFNV := svn.Sum(svn.ChecksumFNV1a32, payload)

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for range 4 {
		wg.Go(func() {
			for _, tc := range []struct {
				kind svn.ChecksumKind
				want svn.Checksum
			}{
				{kind: svn.ChecksumMD5, want: wantMD5},
				{kind: svn.ChecksumSHA1, want: wantSHA1},
				{kind: svn.ChecksumFNV1a32, want: wantFNV},
			} {
				got, cErr := root.FileChecksum(ctx, "/f.txt", tc.kind)
				if cErr != nil {
					errCh <- cErr
					return
				}
				if got == nil || !bytes.Equal(got.Digest, tc.want.Digest) {
					errCh <- errors.New("checksum mismatch for " + tc.kind.String())
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent FileChecksum: %v", cErr)
	}
}

func TestDirectoryValuesCorruptIDAndSortDirEntriesFastPath(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Malformed committed directory entry ID must report ErrFSCorrupt (not ErrFSGeneral).
	corruptHash := []byte("K 5\nhello\nV 11\nfile bad-id\nEND\n")
	if _, err := parseDirectoryEntries(corruptHash); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("parseDirectoryEntries(corrupt ID) = %v, want ErrFSCorrupt", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeDir(ctx, "/sub"); err != nil {
		t.Fatalf("MakeDir: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/sub/a.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	rIface, err := fsys.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}
	r := rIface.(*Root)

	if err = r.SortDirEntries(ctx, "/sub", nil); err != nil {
		t.Fatalf("SortDirEntries(nil): %v", err)
	}
	single := []string{"a.txt"}
	if err = r.SortDirEntries(ctx, "/sub", single); err != nil || single[0] != "a.txt" {
		t.Fatalf("SortDirEntries(single) = (%v, %v)", single, err)
	}
	if err = r.SortDirEntries(ctx, "/sub/a.txt", []string{"x"}); !errors.Is(err, svn.ErrFSNotDirectory) {
		t.Fatalf("SortDirEntries(file) = %v, want ErrFSNotDirectory", err)
	}
	if err = r.SortDirEntries(ctx, "/missing", nil); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("SortDirEntries(missing) = %v, want ErrFSNotFound", err)
	}
}

func TestNodeOriginsConfinementAndRevisionRootCreatedPathValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Symlinked db/node-origins/<shard> escaping <repo>/db must be rejected.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format=2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	tx, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txRoot, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = txRoot.MakeFile(ctx, "/origin.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = txRoot.ApplyText(ctx, "/origin.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	rev, err := tx.Commit(ctx, nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outsideDir): %v", err)
	}
	if writeErr := outsideRoot.WriteFile("stolen-origins", []byte("END\n"), 0o600); writeErr != nil {
		_ = outsideRoot.Close()
		t.Fatalf("WriteFile(stolen-origins): %v", writeErr)
	}
	_ = outsideRoot.Close()

	shard0 := filepath.Join(f2Dir, "db", "node-origins", "0")
	_ = os.Remove(shard0)
	verifyNodeOriginsSymlinkConfinement(ctx, t, f2, f2Dir, outsideDir, shard0, rev)

	// 2. Revision root whose CreatedPath != "/" must fail RevisionRoot with ErrFSCorrupt.
	badRootRepo := filepath.Join(t.TempDir(), "badroot")
	badFS, err := Create(ctx, badRootRepo, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(badroot): %v", err)
	}
	testutil.Close(t, badFS)

	dbRoot, err := os.OpenRoot(filepath.Join(badRootRepo, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(badroot/db): %v", err)
	}
	r0Bytes, err := dbRoot.ReadFile(filepath.Join("revs", "0"))
	if err != nil {
		_ = dbRoot.Close()
		t.Fatalf("ReadFile(revs/0): %v", err)
	}
	// Replace "cpath: /\n" with "cpath: /x\n" and recompute the physical trailer changesOffset.
	corrupted := bytes.Replace(r0Bytes, []byte("cpath: /\n"), []byte("cpath: /x\n"), 1)
	if nlIdx := bytes.Index(corrupted, []byte("\n\n\n")); nlIdx > 0 {
		changesOff := nlIdx + 2
		rootOffIdx := bytes.Index(corrupted, []byte("id: 0.0.r0/"))
		corrupted = corrupted[:changesOff+1]
		corrupted = append(corrupted, strconv.Itoa(rootOffIdx)...)
		corrupted = append(corrupted, ' ')
		corrupted = append(corrupted, strconv.Itoa(changesOff)...)
		corrupted = append(corrupted, '\n')
	}
	if err = os.Chmod(filepath.Join(badRootRepo, "db", "revs", "0"), 0o600); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("Chmod(revs/0): %v", err)
	}
	if err = dbRoot.WriteFile(filepath.Join("revs", "0"), corrupted, 0o600); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("WriteFile(revs/0): %v", err)
	}
	_ = dbRoot.Close()

	reopened, err := Open(ctx, badRootRepo)
	if err != nil {
		t.Fatalf("Open(badroot): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	if _, err = reopened.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(cpath=/x) = %v, want ErrFSCorrupt", err)
	}

	// 3. Updating an existing 0o600 node-origins shard preserves 0o600 even when db/current is 0o644.
	if runtime.GOOS == "windows" {
		return
	}
	permDir := filepath.Join(t.TempDir(), "perm-db")
	if err = os.MkdirAll(filepath.Join(permDir, "node-origins"), 0o750); err != nil {
		t.Fatalf("MkdirAll(perm-db): %v", err)
	}
	permRoot, pErr := os.OpenRoot(permDir)
	if pErr != nil {
		t.Fatalf("OpenRoot(permDir): %v", pErr)
	}
	if err = permRoot.WriteFile("current", []byte("1\n"), 0o644); err != nil {
		_ = permRoot.Close()
		t.Fatalf("WriteFile(current): %v", err)
	}
	if err = permRoot.WriteFile(filepath.Join("node-origins", "0"), []byte("END\n"), 0o600); err != nil {
		_ = permRoot.Close()
		t.Fatalf("WriteFile(node-origins/0): %v", err)
	}
	_ = permRoot.Close()
	shardFile := filepath.Join(permDir, "node-origins", "0")
	if err = os.Chmod(shardFile, 0o600); err != nil {
		t.Fatalf("Chmod(0600): %v", err)
	}
	if err = persistNodeOriginToFile(shardFile, "1", "1.0.r1/10"); err != nil {
		t.Fatalf("persistNodeOriginToFile(0600 shard): %v", err)
	}
	st, err := os.Stat(shardFile)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("updated shard mode = %o (err=%v), want 0600", st.Mode().Perm(), err)
	}
}

func verifyNodeOriginsSymlinkConfinement(
	ctx context.Context,
	t *testing.T,
	f2 *FS,
	f2Dir, outsideDir, shard0 string,
	rev svn.Revnum,
) {
	t.Helper()
	if symErr := os.Symlink(filepath.Join(outsideDir, "stolen-origins"), shard0); symErr != nil {
		return
	}
	r1, err := f2.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot: %v", err)
	}
	if _, originErr := r1.NodeOrigin(ctx, "/origin.txt"); originErr == nil {
		t.Fatal("NodeOrigin succeeded with symlinked db/node-origins/0 escaping <repo>/db")
	}
	_ = os.Remove(shard0)

	originsDir := filepath.Join(f2Dir, "db", "node-origins")
	if err = os.RemoveAll(originsDir); err != nil {
		t.Fatalf("RemoveAll(node-origins): %v", err)
	}
	if err = os.Symlink(outsideDir, originsDir); err != nil {
		t.Fatalf("Symlink(node-origins -> outsideDir): %v", err)
	}
	if persistErr := persistNodeOriginToFile(filepath.Join(originsDir, "0"), "1", "1.0.r1/10"); persistErr == nil {
		t.Fatal("persistNodeOriginToFile succeeded with symlinked db/node-origins escaping <repo>/db")
	}
	if _, statOutside := os.Stat(filepath.Join(outsideDir, "0")); !errors.Is(statOutside, os.ErrNotExist) {
		t.Fatalf("outsideDir/0 created through symlinked db/node-origins: err=%v", statOutside)
	}
}
