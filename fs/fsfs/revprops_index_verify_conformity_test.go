package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestRevpropManifestLineFormatAndExactShardCountConformity(t *testing.T) {
	t.Parallel()

	// 1. Standalone parseRevpropManifestBytes rejects empty, NUL, unterminated,
	// blank, space/tab-separated, and r0 ("0.0") entries, while accepting CRLF.
	badInputs := []struct {
		name  string
		raw   string
		count int
	}{
		{"empty", "", 0},
		{"nul", "1.0\x00\n", 0},
		{"unterminated-single", "1.0", 0},
		{"unterminated-multi", "1.0\n1.0\n1.0", 3},
		{"blank-line", "1.0\n\n1.0\n", 0},
		{"trailing-blank", "1.0\n1.0\n\n", 0},
		{"space-separated", "1.0 1.0 1.0\n", 3},
		{"tab-separated", "1.0\t1.0\n", 0},
		{"r0-entry", "0.0\n", 0},
		{"truncated-shard0", "1.0\n1.0\n", 3},
		{"oversized-shard0", "1.0\n1.0\n1.0\n1.0\n", 3},
	}
	for _, tc := range badInputs {
		if _, _, err := parseRevpropManifestBytes([]byte(tc.raw), tc.count); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
			t.Fatalf("parseRevpropManifestBytes(%s) = %v, want ErrFSCorruptRevpropManifest", tc.name, err)
		}
	}

	files, cost, err := parseRevpropManifestBytes([]byte("1.0\r\n1.0\r\n3.1\r\n"), 3)
	if err != nil || len(files) != 3 || cost != len("1.0")+len("3.1") {
		t.Fatalf("parseRevpropManifestBytes(CRLF, count=3) = (%v, %d, %v)", files, cost, err)
	}

	// 2. Repository-level loadRevpropManifest enforces ShardSize-1 on shard 0
	// and ShardSize on shard 1 across both uncached and cached lookups.
	verifyPackedShardEntryCountInRepo(t)
}

func verifyPackedShardEntryCountInRepo(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "packed-shards")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for rev := 1; rev <= 7; rev++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(rev-1))
		if bErr != nil {
			t.Fatalf("BeginTxn(%d): %v", rev, bErr)
		}
		if pErr := tx.ChangeProperty(ctx, svnprops.Log, []byte("log-"+strconv.Itoa(rev))); pErr != nil {
			t.Fatalf("ChangeProperty(%d): %v", rev, pErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root(%d): %v", rev, rErr)
		}
		if mkErr := tr.MakeDir(ctx, "/d"+strconv.Itoa(rev)); mkErr != nil {
			t.Fatalf("MakeDir(%d): %v", rev, mkErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatalf("Commit(%d): %v", rev, cErr)
		}
	}
	testutil.Close(t, fsys)

	// Pack shard 0 (r1..r3 = 3 entries) and shard 1 (r4..r7 = 4 entries).
	writeShardPack := func(shard, first, count int) string {
		var vals [][]byte
		for r := first; r < first+count; r++ {
			var raw bytes.Buffer
			if wErr := hashfile.Write(&raw, svn.Props{svnprops.Log: []byte("log-" + strconv.Itoa(r))}); wErr != nil {
				t.Fatalf("hashfile.Write(%d): %v", r, wErr)
			}
			vals = append(vals, raw.Bytes())
		}
		packBytes, eErr := encodeRevpropPack(int64(first), vals, true, maxPackedRevpropExpansionFactor)
		if eErr != nil {
			t.Fatalf("encodeRevpropPack(%d): %v", shard, eErr)
		}
		packDir := filepath.Join(repoDir, "db", "revprops", strconv.Itoa(shard)+".pack")
		if mkErr := os.MkdirAll(packDir, 0o750); mkErr != nil {
			t.Fatalf("MkdirAll(%s): %v", packDir, mkErr)
		}
		packName := strconv.Itoa(first) + ".0"
		if wErr := os.WriteFile(filepath.Join(packDir, packName), packBytes, 0o444); wErr != nil {
			t.Fatalf("WriteFile(pack): %v", wErr)
		}
		manifestPath := filepath.Join(packDir, "manifest")
		if wErr := os.WriteFile(manifestPath, []byte(strings.Repeat(packName+"\n", count)), 0o600); wErr != nil {
			t.Fatalf("WriteFile(manifest): %v", wErr)
		}
		return manifestPath
	}
	shard0Manifest := writeShardPack(0, 1, 3)
	shard1Manifest := writeShardPack(1, 4, 4)
	if err = os.WriteFile(filepath.Join(repoDir, "db", "min-unpacked-rev"), []byte("8\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(min-unpacked-rev): %v", err)
	}

	reopened, err := OpenWithCache(ctx, repoDir, NewCache(DefaultCacheConfig()))
	if err != nil {
		t.Fatalf("OpenWithCache: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	// Valid 3-entry shard 0 and 4-entry shard 1 both read cleanly.
	if p1, rErr := reopened.RevisionProps(ctx, 1); rErr != nil || string(p1[svnprops.Log]) != "log-1" {
		t.Fatalf("RevisionProps(1) = (%v, %v)", p1, rErr)
	}
	if p5, rErr := reopened.RevisionProps(ctx, 5); rErr != nil || string(p5[svnprops.Log]) != "log-5" {
		t.Fatalf("RevisionProps(5) = (%v, %v)", p5, rErr)
	}

	// Truncating shard 0 manifest to 1 line or shard 1 manifest to 3 lines fails
	// with ErrFSCorruptRevpropManifest even for r1 / r4.
	if err = os.WriteFile(shard0Manifest, []byte("1.0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(trunc shard0): %v", err)
	}
	if _, err = reopened.RevisionProps(ctx, 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("RevisionProps(1, truncated shard 0 manifest) = %v, want ErrFSCorruptRevpropManifest", err)
	}
	if err = os.WriteFile(shard1Manifest, []byte("4.0\n4.0\n4.0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(trunc shard1): %v", err)
	}
	if _, err = reopened.RevisionProps(ctx, 4); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("RevisionProps(4, truncated shard 1 manifest) = %v, want ErrFSCorruptRevpropManifest", err)
	}
}

func TestPinnedRevpropWriteCacheHeaderIsolationAndRootNodeVerify(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. sleepMetadataRetry honors immediate context cancellation.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	var timer *time.Timer
	delay := time.Millisecond
	if err := sleepMetadataRetry(cCtx.Done(), cCtx.Err, &timer, &delay); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleepMetadataRetry(canceled) = %v, want context.Canceled", err)
	}

	// 2. Cache.headers isolates cached l2pHeader entries by cachePrefix (UUID +
	// instanceID) even if two repository instances share the exact same path,
	// file size, mtime, and os.FileInfo in Cache.headers.
	sharedCache := NewCache(DefaultCacheConfig())
	samePath := filepath.Join(t.TempDir(), "recreated-repo")
	fs1, err := Create(ctx, samePath, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(fs1): %v", err)
	}
	testutil.Close(t, fs1)
	fs1Cached, err := OpenWithCache(ctx, samePath, sharedCache)
	if err != nil {
		t.Fatalf("OpenWithCache(fs1): %v", err)
	}
	if _, err = fs1Cached.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("fs1 RevisionRoot(0): %v", err)
	}
	r0Path := fs1Cached.unpackedRevisionPath(0)
	hdr1, ok := sharedCache.headers.get(headerCacheKey{repo: fs1Cached.cachePrefix, path: r0Path})
	if !ok || hdr1 == nil {
		t.Fatal("expected fs1 r0 header in sharedCache.headers")
	}
	gen1 := hdr1.generation
	testutil.Close(t, fs1Cached)
	if err = os.RemoveAll(samePath); err != nil {
		t.Fatalf("RemoveAll(samePath): %v", err)
	}

	fs2, err := Create(ctx, samePath, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(fs2): %v", err)
	}
	testutil.Close(t, fs2)
	fs2Cached, err := OpenWithCache(ctx, samePath, sharedCache)
	if err != nil {
		t.Fatalf("OpenWithCache(fs2): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fs2Cached) })
	// Force hdr1.info to match fs2's r0 FileInfo so only cachePrefix distinguishes them.
	r0Info2, err := os.Stat(r0Path)
	if err != nil {
		t.Fatalf("Stat(fs2 r0): %v", err)
	}
	hdr1.info = r0Info2
	if _, err = fs2Cached.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("fs2 RevisionRoot(0): %v", err)
	}
	hdr2, ok := sharedCache.headers.get(headerCacheKey{repo: fs2Cached.cachePrefix, path: r0Path})
	if !ok || hdr2 == nil || hdr2.generation == gen1 {
		t.Fatalf("sharedCache.headers reused stale fs1 l2pHeader across recreated instance")
	}
	verifyOverlappingReadIndexLoadsIsolated(t, fs2Cached, r0Path, r0Info2, sharedCache)
	verifySplitManifestPublishCleanupSemantics(t)

	// 3. In-root symlink at loose revprop target is rejected on replaceRevpropInRoot
	// without altering db/current permissions or contents.
	verifyInRootLooseRevpropSymlinkGuard(t, fs2Cached, samePath)

	// 4. validateLogicalIndexesReader rejects item == logicalRootNodeItem (2)
	// when kind != p2lNodeRevision, while accepting valid p2lNodeRevision at item 2
	// and non-root p2lNodeRevision at item 3.
	payload := []byte("abcdefghijkl")
	badRootTypeErr := validateLogicalIndexesReader(
		ctx,
		bytes.NewReader(payload),
		int64(len(payload)),
		map[svn.Revnum][]int64{0: {-1, 0, 4}},
		[]p2lEntry{
			{offset: 0, size: 4, kind: p2lChanges, checksum: fnv1a32x4(payload[:4]), revision: 0, item: 1},
			{offset: 4, size: 8, kind: p2lFileRepresentation, checksum: fnv1a32x4(payload[4:]), revision: 0, item: 2},
			{offset: 12, size: 4, kind: 0, checksum: 0, revision: 0, item: 0},
		},
	)
	if !errors.Is(badRootTypeErr, svn.ErrFSCorrupt) || !strings.Contains(badRootTypeErr.Error(), "invalid root node item type") {
		t.Fatalf("validateLogicalIndexesReader(item 2 file rep) = %v, want ErrFSCorrupt('invalid root node item type')", badRootTypeErr)
	}

	validErr := validateLogicalIndexesReader(
		ctx,
		bytes.NewReader(payload),
		int64(len(payload)),
		map[svn.Revnum][]int64{0: {-1, 0, 4, 8}},
		[]p2lEntry{
			{offset: 0, size: 4, kind: p2lChanges, checksum: fnv1a32x4(payload[:4]), revision: 0, item: 1},
			{offset: 4, size: 4, kind: p2lNodeRevision, checksum: fnv1a32x4(payload[4:8]), revision: 0, item: 2},
			{offset: 8, size: 4, kind: p2lNodeRevision, checksum: fnv1a32x4(payload[8:12]), revision: 0, item: 3},
			{offset: 12, size: 4, kind: 0, checksum: 0, revision: 0, item: 0},
		},
	)
	if validErr != nil {
		t.Fatalf("validateLogicalIndexesReader(valid item 1..3) = %v, want nil", validErr)
	}
}

func verifyInRootLooseRevpropSymlinkGuard(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	curPath := filepath.Join(repoDir, "db", "current")
	if err := os.Chmod(curPath, 0o640); err != nil {
		t.Fatalf("Chmod(current): %v", err)
	}
	r0Prop := fsys.unpackedRevpropPath(0)
	origR0 := testutil.ReadFile(t, r0Prop)
	_ = os.Chmod(r0Prop, 0o600)
	_ = os.Remove(r0Prop)
	if err := os.Symlink("../../current", r0Prop); err != nil {
		t.Fatalf("Symlink(r0 -> ../../current): %v", err)
	}
	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	published, repErr := replaceRevpropInRoot(dbRoot, filepath.Join("revprops", "0", "0"), []byte("END\n"), 0o444, true)
	_ = dbRoot.Close()
	if published || !errors.Is(repErr, svn.ErrFSCorrupt) {
		t.Fatalf("replaceRevpropInRoot(in-root symlink) = (%v, %v), want (false, ErrFSCorrupt)", published, repErr)
	}
	_ = os.Remove(r0Prop)
	if err = os.WriteFile(r0Prop, origR0, 0o444); err != nil {
		t.Fatalf("restore r0 revprop: %v", err)
	}
	curInfo, err := os.Stat(curPath)
	if err != nil || curInfo.Mode().Perm() != 0o640 || string(testutil.ReadFile(t, curPath)) != "0\n" {
		t.Fatalf("db/current mutated after symlink revprop write: info=%v err=%v", curInfo, err)
	}
}

func verifyOverlappingReadIndexLoadsIsolated(t *testing.T, tmpl *FS, r0Path string, info os.FileInfo, sharedCache *Cache) {
	t.Helper()
	ctx := t.Context()

	const (
		oldPrefix = "old-instance-prefix"
		newPrefix = "new-instance-prefix"
	)
	newFS := &FS{Cache: sharedCache, cachePrefix: newPrefix}

	dbRoot, err := tmpl.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	fNew, err := dbRoot.Open(filepath.Join("revs", "0", "0"))
	if err != nil {
		t.Fatalf("dbRoot.Open(revs/0/0): %v", err)
	}
	defer func() { _ = fNew.Close() }()
	newFile := &revisionFile{
		reader: fNew,
		size:   info.Size(),
		first:  0,
		count:  1,
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	oldHdr := &l2pHeader{info: info, generation: new(byte)}
	oldErrCh := make(chan error, 1)
	go func() {
		_, loadErr := sharedCache.headers.getOrLoad(ctx, headerCacheKey{repo: oldPrefix, path: r0Path}, func(context.Context) (*l2pHeader, int, error) {
			close(entered)
			<-release
			return oldHdr, l2pHeaderBaseCost, nil
		})
		oldErrCh <- loadErr
	}()
	<-entered

	// If headers were keyed by path alone, newFS.readIndex would block on release
	// and coalesce onto oldHdr. With headerCacheKey{repo, path}, newFS completes
	// independently with its own loaded l2pHeader while oldFS's load is still blocked.
	doneNew := make(chan error, 1)
	go func() {
		doneNew <- newFS.readIndex(ctx, newFile, r0Path, info)
	}()
	select {
	case rErr := <-doneNew:
		if rErr != nil {
			close(release)
			t.Fatalf("newFS.readIndex during overlapping oldFS load: %v", rErr)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("newFS.readIndex coalesced/blocked on overlapping oldFS load")
	}
	close(release)
	if err = <-oldErrCh; err != nil {
		t.Fatalf("oldFS getOrLoad: %v", err)
	}
	if newFile.index == nil || newFile.index == oldHdr || newFile.index.generation == oldHdr.generation {
		t.Fatalf("overlapping readIndex reused oldHdr: got %p, old %p", newFile.index, oldHdr)
	}
}

func verifySplitManifestPublishCleanupSemantics(t *testing.T) {
	t.Helper()
	rootDir := t.TempDir()
	dbRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if err = dbRoot.MkdirAll("revprops/0.pack", 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Pre-publication failure (published == false) deletes newly staged split packs.
	preChunk := "revprops/0.pack/1.1"
	if err = dbRoot.WriteFile(preChunk, []byte("chunk"), 0o600); err != nil {
		t.Fatalf("WriteFile(preChunk): %v", err)
	}
	preErr := publishSplitRevpropManifest(dbRoot, "revprops/0.pack/manifest", []byte("1.1\n"), 0o600, []string{preChunk}, func(*os.Root, string, []byte, os.FileMode) (bool, error) {
		return false, errors.New("pre-rename failure")
	})
	if preErr == nil {
		t.Fatal("expected pre-rename publishSplitRevpropManifest error")
	}
	if _, stErr := dbRoot.Stat(preChunk); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Stat(preChunk after pre-publication failure) = %v, want os.ErrNotExist", stErr)
	}

	// Post-publication failure (published == true) retains newly referenced split packs.
	postChunk := "revprops/0.pack/2.1"
	if err = dbRoot.WriteFile(postChunk, []byte("live-chunk"), 0o600); err != nil {
		t.Fatalf("WriteFile(postChunk): %v", err)
	}
	postErr := publishSplitRevpropManifest(dbRoot, "revprops/0.pack/manifest", []byte("2.1\n"), 0o600, []string{postChunk}, func(r *os.Root, mRel string, data []byte, perm os.FileMode) (bool, error) {
		if wErr := r.WriteFile(mRel, data, perm); wErr != nil {
			return false, wErr
		}
		return true, errors.New("post-rename finalize failure")
	})
	if postErr == nil {
		t.Fatal("expected post-rename publishSplitRevpropManifest error")
	}
	if got, rErr := dbRoot.ReadFile(postChunk); rErr != nil || string(got) != "live-chunk" {
		t.Fatalf("ReadFile(postChunk after post-publication failure) = (%q, %v), want (\"live-chunk\", nil)", got, rErr)
	}
}
