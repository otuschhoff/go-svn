package fsfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func mustReadInRootW12(t *testing.T, dir, rel string) []byte {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	data, readErr := r.ReadFile(rel)
	_ = r.Close()
	if readErr != nil {
		t.Fatalf("ReadFile(%q/%q): %v", dir, rel, readErr)
	}
	return data
}

func mustWriteInRootW12(t *testing.T, dir, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%q): %v", dir, err)
	}
	writeErr := r.WriteFile(rel, data, perm)
	_ = r.Close()
	if writeErr != nil {
		t.Fatalf("WriteFile(%q/%q): %v", dir, rel, writeErr)
	}
}

func createPackedShardRepo(t *testing.T, repoDir string, cache *Cache) *FS {
	t.Helper()
	ctx := t.Context()
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for range 2 {
		tx, bErr := fsys.BeginTxn(ctx, -1)
		if bErr != nil {
			tx, bErr = fsys.BeginTxn(ctx, 0)
			if bErr != nil {
				t.Fatalf("BeginTxn: %v", bErr)
			}
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatalf("Commit: %v", cErr)
		}
	}
	// Synthesize packed revprops for shard 0 (r1) matching FSFS format 8 layout.
	dbDir := filepath.Join(repoDir, "db")
	r1Loose := mustReadInRootW12(t, dbDir, filepath.Join("revprops", "0", "1"))
	packBytes, err := encodeRevpropPack(1, [][]byte{r1Loose}, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatalf("encodeRevpropPack: %v", err)
	}
	packDir := filepath.Join(dbDir, "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatalf("MkdirAll(0.pack): %v", err)
	}
	mustWriteInRootW12(t, packDir, "1.0", packBytes, 0o600)
	mustWriteInRootW12(t, packDir, "manifest", []byte("1.0\n"), 0o600)
	if err = os.Chmod(filepath.Join(dbDir, "min-unpacked-rev"), 0o600); err != nil {
		t.Fatalf("Chmod(min-unpacked-rev): %v", err)
	}
	mustWriteInRootW12(t, dbDir, "min-unpacked-rev", []byte("2\n"), 0o600)
	testutil.Close(t, fsys)

	reopened, err := OpenWithCache(ctx, repoDir, cache)
	if err != nil {
		t.Fatalf("OpenWithCache: %v", err)
	}
	return reopened
}

func TestRevpropsConfinementUnderDBRootAndNonRegularErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys := createPackedShardRepo(t, repoDir, NewCache(DefaultCacheConfig()))
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	dbDir := filepath.Join(repoDir, "db")

	// 1. Loose revprop (r0) symlink escaping <repo>/db -> ErrFSCorrupt ("not a regular file").
	r0Rel := filepath.Join("revprops", "0", "0")
	r0Full := filepath.Join(dbDir, r0Rel)
	savedR0 := mustReadInRootW12(t, dbDir, r0Rel)
	mustWriteInRootW12(t, outsideDir, "outside-r0", savedR0, 0o600)
	if err := os.Chmod(r0Full, 0o600); err != nil {
		t.Fatalf("Chmod(r0): %v", err)
	}
	if err := os.Remove(r0Full); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if symErr := os.Symlink(filepath.Join(outsideDir, "outside-r0"), r0Full); symErr != nil {
		t.Skipf("symlinks unavailable in test environment: %v", symErr)
	}
	if _, err := fsys.RevisionProps(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("RevisionProps(symlinked r0) = %v, want ErrFSCorrupt not a regular file", err)
	}
	if err := fsys.ChangeRevisionProp(ctx, 0, "svn:log", []byte("x"), nil, true); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ChangeRevisionProp(symlinked r0) = %v, want ErrFSCorrupt", err)
	}
	if err := os.Remove(r0Full); err != nil {
		t.Fatalf("Remove(r0 symlink): %v", err)
	}
	mustWriteInRootW12(t, dbDir, r0Rel, savedR0, 0o600)

	// 2. Packed revprop chunk (1.0) symlink escaping <repo>/db -> ErrFSPackedRevpropReadFailure ("not a regular file").
	packRel := filepath.Join("revprops", "0.pack", "1.0")
	packFull := filepath.Join(dbDir, packRel)
	savedPack := mustReadInRootW12(t, dbDir, packRel)
	mustWriteInRootW12(t, outsideDir, "outside-pack", savedPack, 0o600)
	if err := os.Remove(packFull); err != nil {
		t.Fatalf("Remove(1.0): %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "outside-pack"), packFull); err != nil {
		t.Fatalf("Symlink(1.0): %v", err)
	}
	if _, err := fsys.RevisionProps(ctx, 1); !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("RevisionProps(symlinked pack) = %v, want ErrFSPackedRevpropReadFailure not a regular file", err)
	}
	if err := os.Remove(packFull); err != nil {
		t.Fatalf("Remove(1.0 symlink): %v", err)
	}
	mustWriteInRootW12(t, dbDir, packRel, savedPack, 0o600)

	// 3. Packed revprop manifest symlink escaping <repo>/db -> ErrFSCorruptRevpropManifest ("invalid revprop manifest file").
	manifestRel := filepath.Join("revprops", "0.pack", "manifest")
	manifestFull := filepath.Join(dbDir, manifestRel)
	savedManifest := mustReadInRootW12(t, dbDir, manifestRel)
	mustWriteInRootW12(t, outsideDir, "outside-manifest", savedManifest, 0o600)
	if err := os.Remove(manifestFull); err != nil {
		t.Fatalf("Remove(manifest): %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "outside-manifest"), manifestFull); err != nil {
		t.Fatalf("Symlink(manifest): %v", err)
	}
	if _, err := fsys.RevisionProps(ctx, 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) || !strings.Contains(err.Error(), "invalid revprop manifest file") {
		t.Fatalf("RevisionProps(symlinked manifest) = %v, want ErrFSCorruptRevpropManifest invalid revprop manifest file", err)
	}
	if err := os.Remove(manifestFull); err != nil {
		t.Fatalf("Remove(manifest symlink): %v", err)
	}
	mustWriteInRootW12(t, dbDir, manifestRel, savedManifest, 0o600)

	// Check standalone readRevpropManifestFromDisk returns valid FileInfo too.
	diskFiles, diskInfo, _, err := readRevpropManifestFromDisk(manifestFull)
	if err != nil || len(diskFiles) != 1 || diskInfo == nil || !diskInfo.Mode().IsRegular() {
		t.Fatalf("readRevpropManifestFromDisk = (%v, %v, %v)", diskFiles, diskInfo, err)
	}

	// 4. Symlinked <repo> root itself continues to read & mutate packed revprops cleanly.
	repoLink := filepath.Join(t.TempDir(), "repo-link")
	if err = os.Symlink(repoDir, repoLink); err != nil {
		t.Fatalf("Symlink(repoLink): %v", err)
	}
	linkedFS, err := Open(ctx, repoLink)
	if err != nil {
		t.Fatalf("Open(repoLink): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, linkedFS) })
	if err = linkedFS.ChangeRevisionProp(ctx, 1, "svn:log", []byte("updated via repo symlink"), nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp via symlinked repo: %v", err)
	}
	props, err := linkedFS.RevisionProps(ctx, 1)
	if err != nil || string(props["svn:log"]) != "updated via repo symlink" {
		t.Fatalf("RevisionProps(1) = (%v, %v)", props, err)
	}
}

func TestRevpropManifestCacheKeyIsolatedAcrossSharedCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	sharedCache := NewCache(DefaultCacheConfig())
	repoA := createPackedShardRepo(t, filepath.Join(t.TempDir(), "repoA"), sharedCache)
	t.Cleanup(func() { testutil.Close(t, repoA) })
	repoB := createPackedShardRepo(t, filepath.Join(t.TempDir(), "repoB"), sharedCache)
	t.Cleanup(func() { testutil.Close(t, repoB) })

	if _, err := repoA.RevisionProps(ctx, 1); err != nil {
		t.Fatalf("repoA.RevisionProps(1): %v", err)
	}
	if _, err := repoB.RevisionProps(ctx, 1); err != nil {
		t.Fatalf("repoB.RevisionProps(1): %v", err)
	}
	if got := sharedCache.revpropManifests.entryCount(); got != 2 {
		t.Fatalf("sharedCache.revpropManifests.entryCount() = %d, want 2", got)
	}

	// Mutating repoA invalidates repoA's manifest key without evicting repoB's cached manifest.
	if err := repoA.ChangeRevisionProp(ctx, 1, "svn:log", []byte("edit-A"), nil, true); err != nil {
		t.Fatalf("repoA.ChangeRevisionProp: %v", err)
	}
	if _, ok := sharedCache.revpropManifests.get(repoB.revpropManifestCacheKey("0")); !ok {
		t.Fatal("repoB manifest entry was evicted when repoA updated its packed revprops")
	}
}

func TestReadP2LHeaderZeroDeclaredSizeRejectedWithoutUnderflow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var buf [32]byte
	n := 0
	n += binary.PutUvarint(buf[n:], 0)    // firstRevision = 0
	n += binary.PutUvarint(buf[n:], 0)    // declaredSize = 0
	n += binary.PutUvarint(buf[n:], 1024) // pageSize = 1024
	n += binary.PutUvarint(buf[n:], 1)    // pageCount = 1

	for _, fileSize := range []int64{0, 64} {
		reader := varintReader{r: bytes.NewReader(buf[:n]), limit: int64(n)}
		if _, _, err := reader.readP2LHeader(ctx, fileSize, 0); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("readP2LHeader(declaredSize=0, fileSize=%d) = %v, want ErrFSCorrupt", fileSize, err)
		}
	}
}
