package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestPackManifestLineFormatExactShardSizeAndRootConfinement(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"0\n120\n240\n360\n",
		"0\r\n120\r\n240\r\n360\r\n",
		"0\n120\n240\n360",
	} {
		offsets, err := parsePackManifestOffsets([]byte(valid), 4)
		if err != nil || len(offsets) != 4 || offsets[3] != 360 {
			t.Fatalf("parsePackManifestOffsets(%q) = (%v, %v), want 4 offsets", valid, offsets, err)
		}
	}

	for _, bad := range []string{
		"",
		"0\n120\n",
		"0\n120\n240\n360\n\n",
		"0\n120\n240\n360\n480\n",
		"0 120\n240\n360\n",
		"0\n\n120\n240\n",
		"0\x00\n120\n240\n360\n",
		"200\n100\n300\n400\n",
		"+0\n120\n240\n360\n",
	} {
		if _, err := parsePackManifestOffsets([]byte(bad), 4); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parsePackManifestOffsets(%q, shardSize=4) = %v, want ErrFSCorrupt", bad, err)
		}
	}

	verifyPhysicalPackTruncatedAndSymlinkManifestRejected(t)
}

func verifyPhysicalPackTruncatedAndSymlinkManifestRejected(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "phys-pack")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 6, ShardSize: 2})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/only-in-r1.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	testutil.Close(t, fsys)

	// Synthesize db/revs/0.pack/{pack,manifest} from loose r0 and r1 under dbRoot.
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	r0Bytes, err := dbRoot.ReadFile("revs/0/0")
	if err != nil {
		t.Fatalf("read r0: %v", err)
	}
	r1Bytes, err := dbRoot.ReadFile("revs/0/1")
	if err != nil {
		t.Fatalf("read r1: %v", err)
	}
	if err = dbRoot.MkdirAll("revs/0.pack", 0o750); err != nil {
		t.Fatalf("MkdirAll(0.pack): %v", err)
	}
	if err = dbRoot.WriteFile("revs/0.pack/pack", append(bytes.Clone(r0Bytes), r1Bytes...), 0o600); err != nil {
		t.Fatalf("write pack: %v", err)
	}
	// First verify that the valid two-entry manifest opens both r0 and r1 cleanly
	// and that a concurrent minUnpackedRev advance after resolving a loose path retries onto 0.pack/pack.
	validManifest := []byte("0\n" + strconv.Itoa(len(r0Bytes)) + "\n")
	if err = dbRoot.WriteFile("revs/0.pack/manifest", validManifest, 0o600); err != nil {
		t.Fatalf("write valid manifest: %v", err)
	}
	if err = dbRoot.WriteFile("min-unpacked-rev", []byte("2\n"), 0o600); err != nil {
		t.Fatalf("write min-unpacked-rev: %v", err)
	}
	_ = dbRoot.RemoveAll("revs/0")

	validFS, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(validFS): %v", err)
	}
	for _, rev := range []svn.Revnum{0, 1} {
		if _, rErr := validFS.RevisionRoot(ctx, rev); rErr != nil {
			testutil.Close(t, validFS)
			t.Fatalf("RevisionRoot(%d) on valid packed fixture: %v", rev, rErr)
		}
	}
	staleLoosePath := formatRevisionFilePath(validFS.path, 0, 1, true, false)
	retriedFile, _, retryErr := validFS.openRevisionDataAt(ctx, 1, 0, staleLoosePath, 0, revEndToEOF)
	if retryErr != nil {
		testutil.Close(t, validFS)
		t.Fatalf("openRevisionDataAt(concurrent minUnpackedRev advance) = %v, want nil", retryErr)
	}
	_ = retriedFile.close()
	testutil.Close(t, validFS)

	// Truncate manifest to 1 line ("0\n") instead of 2: reading r0 must fail with
	// ErrFSCorrupt rather than extending r0's range to EOF (which holds r1's trailer).
	manifestPath := filepath.Join(repoDir, "db", "revs", "0.pack", "manifest")
	if err = dbRoot.WriteFile("revs/0.pack/manifest", []byte("0\n"), 0o600); err != nil {
		t.Fatalf("write truncated manifest: %v", err)
	}

	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer testutil.Close(t, reopened)
	if _, err = reopened.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0) on truncated pack manifest = %v, want ErrFSCorrupt", err)
	}

	if runtime.GOOS == "windows" {
		return
	}
	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("outside-manifest", validManifest, 0o600); err != nil {
		t.Fatalf("write outside manifest: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "outside-manifest")
	_ = os.Remove(manifestPath)
	if symErr := os.Symlink(outsideFile, manifestPath); symErr != nil {
		t.Fatalf("Symlink(manifest): %v", symErr)
	}
	fresh, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open(fresh): %v", err)
	}
	defer testutil.Close(t, fresh)
	if _, err = fresh.loadPackManifest(ctx, "0", filepath.Join("revs", "0.pack", "manifest")); err == nil {
		t.Fatal("loadPackManifest succeeded across escaping pack manifest symlink")
	}
	if _, err = fresh.RevisionRoot(ctx, 0); err == nil {
		t.Fatal("RevisionRoot(0) succeeded across escaping pack manifest symlink")
	}
}

type cancelAfterFirstChunkReaderAt struct {
	cancel context.CancelFunc
	calls  int
}

func (r *cancelAfterFirstChunkReaderAt) ReadAt(p []byte, _ int64) (int, error) {
	r.calls++
	if r.calls == 1 {
		r.cancel()
	}
	clear(p)
	return len(p), nil
}

func TestLogicalUnusedItemZeroVerifyCancelAndMinUnpackedRefresh(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. itemOffset rejects item 0 on logical addressing while permitting offset 0 on physical addressing.
	physFile := &revisionFile{start: 10, end: 100}
	if off, err := physFile.itemOffset(ctx, 0, 0); err != nil || off != 10 {
		t.Fatalf("physical itemOffset(item=0) = (%d, %v), want (10, nil)", off, err)
	}
	logFile := &revisionFile{
		index: &l2pHeader{
			first:     0,
			pageSize:  8192,
			revisions: [][]l2pPage{{{offset: 0, size: 4, entries: 3}}},
		},
	}
	if _, err := logFile.itemOffset(ctx, 0, 0); !errors.Is(err, svn.ErrFSNoSuchRevision) {
		t.Fatalf("logical itemOffset(item=0) = %v, want ErrFSNoSuchRevision", err)
	}

	// 2. validateLogicalIndexesReader rejects item 0 allocation in both L2P and P2L.
	payload := []byte("abcd")
	err := validateLogicalIndexesReader(
		ctx,
		bytes.NewReader(payload),
		int64(len(payload)),
		map[svn.Revnum][]int64{0: {0, -1}},
		[]p2lEntry{
			{offset: 0, size: 4, kind: p2lNodeRevision, checksum: fnv1a32x4(payload), revision: 0, item: 0},
			{offset: 4, size: 4, kind: 0, checksum: 0, revision: 0, item: 0},
		},
	)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("validateLogicalIndexesReader(L2P+P2L item 0) = %v, want ErrFSCorrupt", err)
	}
	err = validateLogicalIndexesReader(
		ctx,
		bytes.NewReader(payload),
		int64(len(payload)),
		map[svn.Revnum][]int64{0: {-1, 0}},
		[]p2lEntry{
			{offset: 0, size: 4, kind: p2lNodeRevision, checksum: fnv1a32x4(payload), revision: 0, item: 0},
			{offset: 4, size: 4, kind: 0, checksum: 0, revision: 0, item: 0},
		},
	)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("validateLogicalIndexesReader(P2L item 0 with L2P[0]=-1) = %v, want ErrFSCorrupt", err)
	}

	// 3. checksumRangeCheck honors ctx cancellation between 64 KiB chunks.
	cCtx, cancel := context.WithCancel(ctx)
	reader := &cancelAfterFirstChunkReaderAt{cancel: cancel}
	var chunkBuf [fnvChecksumChunkSize]byte
	if _, cErr := checksumRangeCheck(reader, 0, 4*fnvChecksumChunkSize, chunkBuf[:], cCtx.Err); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("checksumRangeCheck(canceled) = %v, want context.Canceled", cErr)
	}
	if reader.calls != 1 {
		t.Fatalf("checksumRangeCheck read %d chunks after cancel, want 1", reader.calls)
	}

	// 4. Verify refreshes db/min-unpacked-rev upfront even when obsolete loose r0 remains on disk.
	verifyRefreshesMinUnpackedRevDespiteStaleLooseFile(t)
}

func verifyRefreshesMinUnpackedRevDespiteStaleLooseFile(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "verify-pack-refresh")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 1})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	rev0File, rev0Info, err := fsys.openRevisionData(ctx, 0)
	if err != nil || rev0Info == nil || !rev0Info.Mode().IsRegular() {
		t.Fatalf("openRevisionData(0) = (%v, %v)", rev0Info, err)
	}
	_ = rev0File.close()

	// fsys opened with minUnpackedRev == 0; simulate external pack publishing
	// min-unpacked-rev = 1 with a corrupt 0.pack/pack while loose db/revs/0/0 is not yet unlinked.
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	if err = dbRoot.MkdirAll("revs/0.pack", 0o750); err != nil {
		t.Fatalf("MkdirAll(0.pack): %v", err)
	}
	if err = dbRoot.WriteFile("revs/0.pack/pack", []byte("corrupt-packed-shard"), 0o600); err != nil {
		t.Fatalf("write corrupt pack: %v", err)
	}
	if err = dbRoot.WriteFile("min-unpacked-rev", []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write min-unpacked-rev: %v", err)
	}
	if err = fsys.Verify(ctx, 0, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Verify(0, 0) with corrupt 0.pack/pack and stale loose r0 = %v, want ErrFSCorrupt", err)
	}
}
