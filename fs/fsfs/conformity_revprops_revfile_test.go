package fsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// --- revfile_metadata_confinement_conformity_test.go ---

func TestLogicalFooterSpaceGrammarAndHexCanonicalization(t *testing.T) {
	t.Parallel()

	const (
		validMD5A = "4EE826C7290508829F5ACB14D0E26D72"
		validMD5B = "B1754AC6E481D792BE0BCD2649B33B01"
	)

	makeFooterBlob := func(body string) []byte {
		n := len(body)
		if n < 0 || n > 255 {
			t.Fatalf("footer test body too long: %d", n)
		}
		out := make([]byte, 0, n+1)
		out = append(out, body...)
		out = append(out, uint8(n&0xff))
		return out
	}

	// Subversion 1.15.0 footer.c:svn_fs_fs__parse_footer splits strictly on ' '
	// via svn_cstring_split(footer, " ", FALSE, pool), accepting single/multiple
	// ASCII spaces and uppercase hex while rejecting tabs, CR/LF, and NUL bytes.
	for _, validBody := range []string{
		"107 " + validMD5A + " 131 " + validMD5B,
		" 107  " + validMD5A + "  131  " + validMD5B + " ",
	} {
		blob := makeFooterBlob(validBody)
		footer, err := parseLogicalFooterAt(blob, 200)
		if err != nil {
			t.Fatalf("parseLogicalFooterAt(%q): %v", validBody, err)
		}
		if footer.l2pOffset != 107 || footer.p2lOffset != 131 ||
			footer.l2pDigest != strings.ToLower(validMD5A) ||
			footer.p2lDigest != strings.ToLower(validMD5B) {
			t.Fatalf("parseLogicalFooterAt(%q) = %+v", validBody, footer)
		}
	}

	for _, badBody := range []string{
		"107\t" + validMD5A + " 131 " + validMD5B,
		"107 " + validMD5A + "\t131 " + validMD5B,
		"107 " + validMD5A + " 131 " + validMD5B + "\n",
		"107 " + validMD5A + " 131 " + validMD5B + "\r",
		"107 " + validMD5A + "\x00 131 " + validMD5B,
	} {
		blob := makeFooterBlob(badBody)
		if _, err := parseLogicalFooterAt(blob, 200); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("parseLogicalFooterAt(%q) = %v, want ErrFSCorrupt", badBody, err)
		}
	}
}

func TestRevfileConfinementShardBoundsAndContextCancellation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "rev-confinement")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. Pre-canceled contexts propagate directly without being masked as ErrFSCorrupt.
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = OpenWithOptions(cCtx, repoDir, OpenOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenWithOptions(canceled) = %v, want context.Canceled", err)
	}
	if _, err = fsys.YoungestRevision(cCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("YoungestRevision(canceled) = %v, want context.Canceled", err)
	}
	if err = fsys.Verify(cCtx, 0, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify(canceled) = %v, want context.Canceled", err)
	}
	if _, err = readMinUnpackedRevWithCtx(cCtx.Done(), cCtx.Err, repoDir, fsys.Format()); !errors.Is(err, context.Canceled) {
		t.Fatalf("readMinUnpackedRevWithCtx(canceled) = %v, want context.Canceled", err)
	}
	if _, err = readConfigWithCtx(cCtx.Done(), cCtx.Err, filepath.Join(repoDir, "db", "fsfs.conf"), 8); !errors.Is(err, context.Canceled) {
		t.Fatalf("readConfigWithCtx(canceled) = %v, want context.Canceled", err)
	}

	// 2. Zero/negative ShardSize on sharded Format never panics with divide-by-zero.
	if _, err = readMinUnpackedRev(repoDir, Format{Number: 8, Layout: LayoutSharded, ShardSize: 0}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("readMinUnpackedRev(ShardSize=0) = %v, want ErrFSCorrupt", err)
	}

	// 3. Symlinked <repo> and symlinked <repo>/db remain valid, while symlinks
	// inside db/revs/ (both before and after revFileCache warmup) are rejected.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("RevisionRoot(0 warmup): %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	aliasParent := t.TempDir()
	repoAlias := filepath.Join(aliasParent, "repo-link")
	if err = os.Symlink(repoDir, repoAlias); err != nil {
		t.Fatalf("Symlink(repoAlias): %v", err)
	}
	aliasFS, err := Open(ctx, repoAlias)
	if err != nil {
		t.Fatalf("Open(repoAlias): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, aliasFS) })
	if _, err = aliasFS.RevisionRoot(ctx, 0); err != nil {
		t.Fatalf("aliasFS.RevisionRoot(0): %v", err)
	}

	// Replace r0 on disk (already warm in fsys.revFiles!) with an escaping symlink
	// and an in-root symlink: both revFileCache revalidation and uncached open must
	// reject the symlink with ErrFSCorrupt.
	r0Path := filepath.Join(repoDir, "db", "revs", "0", "0")
	r0Orig := testutil.ReadFile(t, r0Path)
	outsideRev := filepath.Join(t.TempDir(), "stolen-r0")
	if err = os.WriteFile(outsideRev, r0Orig, 0o444); err != nil {
		t.Fatalf("WriteFile(outsideRev): %v", err)
	}
	_ = os.Chmod(r0Path, 0o600)
	if err = os.Remove(r0Path); err != nil {
		t.Fatalf("Remove(r0): %v", err)
	}
	if err = os.Symlink(outsideRev, r0Path); err != nil {
		t.Fatalf("Symlink(r0 -> outside): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(escaping symlink after cache warmup) = %v, want ErrFSCorrupt", err)
	}
	if err = fsys.Verify(ctx, 0, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Verify(escaping symlink) = %v, want ErrFSCorrupt", err)
	}

	// In-root symlink to regular file inside db/ must also fail with ErrFSCorrupt.
	_ = os.Remove(r0Path)
	if err = os.Symlink("../../current", r0Path); err != nil {
		t.Fatalf("Symlink(r0 -> ../../current): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(in-root symlink -> ../../current) = %v, want ErrFSCorrupt", err)
	}

	// Symlinked intermediate shard directory db/revs/0 -> decoy-shard must also fail with ErrFSCorrupt.
	decoyShard := filepath.Join(repoDir, "db", "revs", "decoy-0")
	if err = os.MkdirAll(decoyShard, 0o755); err != nil {
		t.Fatalf("MkdirAll(decoyShard): %v", err)
	}
	if err = os.WriteFile(filepath.Join(decoyShard, "0"), r0Orig, 0o444); err != nil {
		t.Fatalf("WriteFile(decoyShard/0): %v", err)
	}
	shard0 := filepath.Join(repoDir, "db", "revs", "0")
	if err = os.RemoveAll(shard0); err != nil {
		t.Fatalf("RemoveAll(shard0): %v", err)
	}
	if err = os.Symlink("decoy-0", shard0); err != nil {
		t.Fatalf("Symlink(shard0 -> decoy-0): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(symlinked shard dir) = %v, want ErrFSCorrupt", err)
	}
}

func TestCurrentSymlinkToDoubleDotBasename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	t.Parallel()
	ctx := t.Context()

	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo..main")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	extCurrent := filepath.Join(repoDir, "shared..current")
	if err = os.WriteFile(extCurrent, []byte("0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(shared..current): %v", err)
	}
	curPath := filepath.Join(repoDir, "db", "current")
	if err = os.Remove(curPath); err != nil {
		t.Fatalf("Remove(db/current): %v", err)
	}
	if err = os.Symlink(filepath.Join("..", "shared..current"), curPath); err != nil {
		t.Fatalf("Symlink(db/current -> ../shared..current): %v", err)
	}
	rev, err := fsys.YoungestRevision(ctx)
	if err != nil || rev != 0 {
		t.Fatalf("YoungestRevision(db/current -> ../shared..current) = (%d, %v), want (0, nil)", rev, err)
	}
}

// --- revfile_repcache_conformity_test.go ---

func TestOpenRevisionCancelNonRegularRevFileAndRepCacheDirConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Warm r0 into revFileCache on POSIX, then verify openRevision honors
	// context cancellation upfront before returning a cached descriptor.
	if _, err = fsys.RevisionRoot(ctx, 0); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, cErr := fsys.openRevision(canceledCtx, 0); cErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("openRevision(canceled) = %v, want exact context.Canceled", cErr)
	}

	// Replace db/revs/0/0 with a directory on a separate repository and verify
	// openRevisionData rejects non-regular revision files with ErrFSCorrupt.
	badDir := filepath.Join(t.TempDir(), "bad-rev")
	badFS, err := Create(ctx, badDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, badFS)

	rev0Path := filepath.Join(badDir, "db", "revs", "0", "0")
	if err = os.Chmod(rev0Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(rev0Path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(rev0Path, 0o750); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, badDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	if _, rErr := reopened.RevisionRoot(ctx, 0); !errors.Is(rErr, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(directory rev file) = %v, want ErrFSCorrupt", rErr)
	}

	// ensureRepCacheFile rejects a non-regular db/rep-cache.db with ErrFSCorrupt.
	rcDir := filepath.Join(dir, "db", "rep-cache.db")
	if err = os.Mkdir(rcDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if rcErr := ensureRepCacheFile(filepath.Join(dir, "db"), rcDir); !errors.Is(rcErr, svn.ErrFSCorrupt) {
		t.Fatalf("ensureRepCacheFile(directory) = %v, want ErrFSCorrupt", rcErr)
	}
}

// --- revfile_verify_conformity_test.go ---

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

// --- revprop_manifest_conformity_test.go ---

func TestRevpropManifestCacheCoherenceSplitAndValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	// RevPropPackSize = 1 KiB via fsfs.conf so an oversized ChangeRevisionProp
	// splits the revprop pack and rewrites db/revprops/0.pack/manifest.
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		tx, txErr := fsys.BeginTxn(ctx, svn.Revnum(i-1))
		if txErr != nil {
			t.Fatal(txErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:log", []byte("initial-"+strconv.Itoa(i))); pErr != nil {
			t.Fatal(pErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mkErr := tr.MakeDir(ctx, "/d"+strconv.Itoa(i)); mkErr != nil {
			t.Fatal(mkErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}
	testutil.Close(t, fsys)

	// Configure 1 KiB revprop-pack-size and pack r1..r3 into 0.pack/1.0.
	if err = os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[packed-revprops]\ncompress-packed-revprops = false\nrevprop-pack-size = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var values [][]byte
	for rev := 1; rev <= 3; rev++ {
		var raw bytes.Buffer
		if err = hashfile.Write(&raw, svn.Props{
			"svn:log": []byte("initial-" + strconv.Itoa(rev)),
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, raw.Bytes())
	}
	packBytes, err := encodeRevpropPack(1, values, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), packBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sharedCache := NewCache(CacheConfig{Size: 16, RevProps: true})
	reader, err := OpenWithCache(ctx, dir, sharedCache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reader) })

	// Populate revpropManifests cache on r1..r3.
	for rev := svn.Revnum(1); rev <= 3; rev++ {
		props, pErr := reader.RevisionProps(ctx, rev)
		if pErr != nil || string(props["svn:log"]) != "initial-"+strconv.Itoa(int(rev)) {
			t.Fatalf("RevisionProps(%d) = (%v, %v)", rev, props, pErr)
		}
	}

	// Trigger a pack split on r2 via a second handle; reader must observe the
	// updated manifest and new property without stale cached manifest slices.
	writer, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, writer) })
	bigLog := []byte(strings.Repeat("split-pack-payload-", 128))
	if err = writer.ChangeRevisionProp(ctx, 2, "svn:log", bigLog, []byte("initial-2"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(split) = %v", err)
	}

	gotR2, err := reader.RevisionProps(ctx, 2)
	if err != nil || !bytes.Equal(gotR2["svn:log"], bigLog) {
		t.Fatalf("reader.RevisionProps(2) after split = (%q, %v)", gotR2["svn:log"], err)
	}
	for _, r := range []svn.Revnum{1, 3} {
		got, pErr := reader.RevisionProps(ctx, r)
		if pErr != nil || string(got["svn:log"]) != "initial-"+strconv.Itoa(int(r)) {
			t.Fatalf("reader.RevisionProps(%d) after split = (%v, %v)", r, got, pErr)
		}
	}

	// Malformed manifest entries (+-prefixed, multi-dot, missing dot) fail with ErrFSCorruptRevpropManifest.
	for _, badManifest := range []string{"+1.0\n", "1.+0\n", "1.0.2\n", "1\n", "../1.0\n"} {
		badFile := filepath.Join(t.TempDir(), "manifest")
		if wErr := os.WriteFile(badFile, []byte(badManifest), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, _, _, mErr := readRevpropManifestFromDisk(badFile); !errors.Is(mErr, svn.ErrFSCorruptRevpropManifest) {
			t.Fatalf("readRevpropManifestFromDisk(%q) = %v, want ErrFSCorruptRevpropManifest", badManifest, mErr)
		}
	}
}

func TestParseRevpropPackCapBoundAndLargePackGrowth(t *testing.T) {
	// Measure heap allocation before calling t.Parallel() so background parallel
	// tests cannot skew ReadMemStats.TotalAlloc.
	// With len(forged) == 2 MiB and count == 500,000, 4096 < count <= len(data)/2
	// passes the count guard and exercises maxRevpropPackInitialCap (4096 * 8 = 32 KiB
	// vs 4 MiB if make([]int, count) were used).
	forged := make([]byte, 2<<20)
	copy(forged, "1\n500000\ntruncated\n")
	// Warm the bufio.Reader pool once so pool initialization is not charged.
	_, _, _ = parseRevpropPack([]byte("1\n1\n0\n\n"), 1)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := parseRevpropPack(forged, 1)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) {
		t.Fatalf("parseRevpropPack(truncated 500k count) = %v, want ErrFSPackedRevpropReadFailure", err)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	const maxExpectedAllocBytes = 256 << 10
	if allocated > maxExpectedAllocBytes {
		t.Fatalf("parseRevpropPack allocated %d bytes (> %d), expected capped initial slice", allocated, maxExpectedAllocBytes)
	}

	t.Parallel()

	// Valid pack above maxRevpropPackInitialCap (4100 entries > 4096) exercises
	// append growth and round-trips every entry accurately.
	const entryCount = maxRevpropPackInitialCap + 4
	largeValues := make([][]byte, entryCount)
	for i := range largeValues {
		largeValues[i] = []byte("END\n")
	}
	largeValues[0] = []byte("K 1\na\nV 5\nfirst\nEND\n")
	largeValues[entryCount-1] = []byte("K 1\nz\nV 4\nlast\nEND\n")

	encoded, err := encodeRevpropPack(1, largeValues, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatalf("encodeRevpropPack(%d entries) = %v", entryCount, err)
	}
	decoded, err := decodePackedString(encoded)
	if err != nil {
		t.Fatalf("decodePackedString(%d entries) = %v", entryCount, err)
	}
	start, parsed, err := parseRevpropPack(decoded, entryCount)
	if err != nil || start != 1 || len(parsed) != entryCount {
		t.Fatalf("parseRevpropPack(%d entries) = (start=%d, len=%d, err=%v)", entryCount, start, len(parsed), err)
	}
	if !bytes.Equal(parsed[0], largeValues[0]) || !bytes.Equal(parsed[entryCount-1], largeValues[entryCount-1]) {
		t.Fatalf("unexpected boundary values in %d-entry pack: [0]=%q [last]=%q", entryCount, parsed[0], parsed[entryCount-1])
	}
}

// --- revprops_bounds_split_conformity_test.go ---

// TestChangeRevisionPropBoundsAndSplitPackCleanupConformity verifies:
//   - changeRevisionPropWithLimits rejects loose and packed revprop edits that
//     would exceed read limits, keeping existing on-disk revprops readable.
//   - writeRevpropPack cleans up newly written earlier split pack files (1.1)
//     when a later split pack fails, leaving 0.pack/ free of orphan pack files.
func TestChangeRevisionPropBoundsAndSplitPackCleanupConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for r := 1; r <= 4; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:author", []byte("alice")); pErr != nil {
			t.Fatal(pErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)+".txt"); mErr != nil {
			t.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}

	verifyLooseRevpropLimitBoundary(t, fsys)
	verifyPackedSplitCleanupAndPackBounds(t, fsys, dir)
}

func verifyLooseRevpropLimitBoundary(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	beforeProps, err := fsys.RevisionProps(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	beforeProps["svn:log"] = bytes.Repeat([]byte("x"), 64)
	exactLimit := serializedPropsBytes(beforeProps)

	// 1 byte over exactLimit must fail with ErrIncorrectParams and leave r4 untouched.
	oversize := bytes.Repeat([]byte("x"), 65)
	err = fsys.changeRevisionPropWithLimits(ctx, 4, "svn:log", oversize, nil, true, exactLimit, maxPackedRevpropBytes)
	if !errors.Is(err, svn.ErrIncorrectParams) || !strings.Contains(err.Error(), "revision properties exceed maximum size") {
		t.Fatalf("changeRevisionPropWithLimits(oversize loose) = %v, want ErrIncorrectParams", err)
	}
	curProps, err := fsys.RevisionProps(ctx, 4)
	if err != nil || curProps["svn:log"] != nil {
		t.Fatalf("RevisionProps(4) after rejected oversize edit = (%v, %v)", curProps, err)
	}

	// Exact boundary succeeds and remains readable.
	exactVal := bytes.Repeat([]byte("x"), 64)
	if err = fsys.changeRevisionPropWithLimits(ctx, 4, "svn:log", exactVal, nil, true, exactLimit, maxPackedRevpropBytes); err != nil {
		t.Fatalf("changeRevisionPropWithLimits(exact boundary) = %v", err)
	}
	curProps, err = fsys.RevisionProps(ctx, 4)
	if err != nil || !bytes.Equal(curProps["svn:log"], exactVal) {
		t.Fatalf("RevisionProps(4) after exact-limit write = (%v, %v)", curProps, err)
	}
}

func verifyPackedSplitCleanupAndPackBounds(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	ctx := t.Context()

	var rawValues [][]byte
	for r := 1; r <= 3; r++ {
		data, err := fsys.revisionPropData(ctx, svn.Revnum(r))
		if err != nil {
			t.Fatal(err)
		}
		rawValues = append(rawValues, data)
	}
	fsys.config.CompressPackedRevProps = false
	fsys.config.RevPropPackSize = 64 // force packEnds to split on edit

	packDir := filepath.Join(repoDir, "db", "revprops", "0.pack")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packRoot, err := os.OpenRoot(packDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = packRoot.Close() }()

	encoded, err := encodeRevpropPack(1, rawValues, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	// Verify shard-1 pack encoding (start=4) round-trips through decodePackedString + parseRevpropPack.
	shard1Pack, err := encodeRevpropPack(4, rawValues[:1], true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	shard1Raw, err := decodePackedString(shard1Pack)
	if err != nil {
		t.Fatal(err)
	}
	if start, vals, pErr := parseRevpropPack(shard1Raw, 4); pErr != nil || start != 4 || len(vals) != 1 {
		t.Fatalf("parseRevpropPack(start=4) = (%d, %d, %v)", start, len(vals), pErr)
	}

	// Verify exactRevpropPackBytes has zero header overestimation across thousands
	// of entries (where a 12-byte-per-entry heuristic would exceed +256 KiB):
	// an exact-limit pack of 30,000 entries (>256 KiB header) must succeed, while
	// exactLimit-1 fails with ErrIncorrectParams.
	manyEntries := make([][]byte, 30000)
	sampleEntry := []byte("END\n")
	for i := range manyEntries {
		manyEntries[i] = sampleEntry
	}
	exactManyBytes := exactRevpropPackBytes(1, manyEntries)
	if _, manyErr := encodeRevpropPackWithLimit(1, manyEntries, false, maxPackedRevpropExpansionFactor, exactManyBytes); manyErr != nil {
		t.Fatalf("encodeRevpropPackWithLimit(30k entries at exact %d bytes) = %v", exactManyBytes, manyErr)
	}
	if _, manyErr := encodeRevpropPackWithLimit(1, manyEntries, false, maxPackedRevpropExpansionFactor, exactManyBytes-1); !errors.Is(manyErr, svn.ErrIncorrectParams) {
		t.Fatalf("encodeRevpropPackWithLimit(30k entries at exact-1) = %v, want ErrIncorrectParams", manyErr)
	}
	if err = packRoot.WriteFile("1.0", encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = packRoot.WriteFile("manifest", []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(repoDir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(4)

	// Make r3's property edit large enough that split chunk 0 (r1..r2, ~180 B)
	// succeeds under maxPackBytes=260 while split chunk 1 (r3, ~340 B) exceeds
	// maxPackBytes=260 AFTER 1.1 has already been written to disk!
	bigR3Log := bytes.Repeat([]byte("z"), 240)
	err = fsys.changeRevisionPropWithLimits(ctx, 3, "svn:log", bigR3Log, nil, true, maxLooseRevpropBytes, 260)
	if !errors.Is(err, svn.ErrIncorrectParams) || !strings.Contains(err.Error(), "packed revision properties exceed maximum size") {
		t.Fatalf("changeRevisionPropWithLimits(oversize second split chunk) = %v, want ErrIncorrectParams", err)
	}

	// Verify 1.1 was cleaned up and 1.0 + manifest remain intact.
	if _, statErr := packRoot.Stat("1.1"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected partial split pack 1.1 to be cleaned up, statErr=%v", statErr)
	}
	for r := svn.Revnum(1); r <= 3; r++ {
		props, rErr := fsys.RevisionProps(ctx, r)
		if rErr != nil || string(props["svn:author"]) != "alice" || props["svn:log"] != nil {
			t.Fatalf("RevisionProps(%d) after rolled-back split = (%v, %v)", r, props, rErr)
		}
	}
}

func TestRevpropNonRegularPermissionAndManifestDedupConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Manifest parser deduplicates consecutive identical pack filenames and
	// rejects malformed entries without pinning the raw manifest buffer.
	manifestDir := t.TempDir()
	goodManifest := filepath.Join(manifestDir, "good")
	if err := os.WriteFile(goodManifest, []byte("1.0\n1.0\n1.0\n4.2\n4.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, _, byteCost, err := readRevpropManifestFromDisk(goodManifest)
	if err != nil || len(files) != 5 || byteCost != len("1.0")+len("4.2") {
		t.Fatalf("readRevpropManifestFromDisk(good) = (%v, cost=%d, err=%v)", files, byteCost, err)
	}
	for i, badContent := range []string{".0\n", "1.\n", "1..0\n", "-1.0\n", "1.-2\n", "1.0.2\n"} {
		badPath := filepath.Join(manifestDir, "bad-"+strconv.Itoa(i))
		if wErr := os.WriteFile(badPath, []byte(badContent), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, _, _, bErr := readRevpropManifestFromDisk(badPath); !errors.Is(bErr, svn.ErrFSCorruptRevpropManifest) {
			t.Fatalf("readRevpropManifestFromDisk(%q) = %v, want ErrFSCorruptRevpropManifest", badContent, bErr)
		}
	}

	// 2. Non-regular directory at loose/packed revprop paths and OS permission error preservation.
	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for r := 1; r <= 2; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)); mErr != nil {
			t.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}

	// Permission error on loose revprop file must preserve os.ErrPermission rather than ErrFSNoSuchRevision.
	r2PropPath := fsys.unpackedRevpropPath(2)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(r2PropPath, 0o000); err != nil {
			t.Fatal(err)
		}
		_, permErr := fsys.RevisionProps(ctx, 2)
		_ = os.Chmod(r2PropPath, 0o600)
		if !errors.Is(permErr, os.ErrPermission) || errors.Is(permErr, svn.ErrFSNoSuchRevision) {
			t.Fatalf("RevisionProps(chmod 0000) = %v, want os.ErrPermission (not ErrFSNoSuchRevision)", permErr)
		}
	}

	// Directory at loose revprop path -> ErrFSCorrupt.
	if err = os.Remove(r2PropPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(r2PropPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, dirErr := fsys.RevisionProps(ctx, 2); !errors.Is(dirErr, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionProps(directory at loose revprop) = %v, want ErrFSCorrupt", dirErr)
	}
	if dirErr := fsys.ChangeRevisionProp(ctx, 2, "svn:log", []byte("x"), nil, true); !errors.Is(dirErr, svn.ErrFSCorrupt) {
		t.Fatalf("ChangeRevisionProp(directory at loose revprop) = %v, want ErrFSCorrupt", dirErr)
	}

	// Directory at packed revprop path -> ErrFSPackedRevpropReadFailure ("not a regular file").
	packDir := filepath.Join(repoDir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(filepath.Join(packDir, "1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(repoDir, "db", "min-unpacked-rev"), []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(2)
	_, packDirErr := fsys.RevisionProps(ctx, 1)
	if !errors.Is(packDirErr, svn.ErrFSPackedRevpropReadFailure) || !strings.Contains(packDirErr.Error(), "not a regular file") {
		t.Fatalf("RevisionProps(directory at pack path) = %v, want ErrFSPackedRevpropReadFailure not a regular file", packDirErr)
	}
}

// --- revprops_confinement_conformity_test.go ---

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

// --- revprops_index_verify_conformity_test.go ---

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

// --- revprops_locks_bounds_conformity_test.go ---

func TestRevpropManifestOffset64BitBoundsPackedCASAndLockBatchRootConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. revpropManifestOffset guards ShardSize <= 0 (divide-by-zero), negative
	// start/count, and 64-bit offsets exceeding int32 range without wraparound.
	linearFS := &FS{format: Format{Number: 2, Layout: LayoutLinear, ShardSize: 0}}
	if _, err := linearFS.revpropManifestOffset([]string{"1.0"}, "1.0", 1, 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("revpropManifestOffset(ShardSize=0) = %v, want ErrFSCorruptRevpropManifest", err)
	}
	hugeShardFS := &FS{format: Format{Number: 8, Layout: LayoutSharded, ShardSize: 1 << 33}}
	if _, err := hugeShardFS.revpropManifestOffset([]string{"1.0"}, "1.0", 1+(1<<32), 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("revpropManifestOffset(1<<32 offset) = %v, want ErrFSCorruptRevpropManifest", err)
	}

	// 2. Single-pass packed ChangeRevisionProp enforces CAS (oldValue mismatch
	// vs match), updates compressed packed revprops, and LockBatch(CheckRevision)
	// validates against HEAD cleanly via revisionRootChecked.
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	var rawValues [][]byte
	for r := 1; r <= 4; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:author", []byte("alice")); pErr != nil {
			t.Fatal(pErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)+".txt"); mErr != nil {
			t.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
		if r < 4 {
			data, dErr := fsys.revisionPropData(ctx, svn.Revnum(r))
			if dErr != nil {
				t.Fatal(dErr)
			}
			rawValues = append(rawValues, data)
		}
	}

	// LockBatch with CheckRevision=true uses revisionRootChecked(head) and GetLocks
	// validates hex child digests without allocation.
	var target fsapi.BatchLockTarget
	target.Path = "/f4.txt"
	target.Token = "urn:uuid:00000000-0000-4000-8000-000000000099"
	target.Revision = 4
	target.CheckRevision = true
	lockRes, err := fsys.LockBatch(ctx, []fsapi.BatchLockTarget{target}, "alice", "check", time.Time{}, false)
	if err != nil || lockRes[0].Err != nil {
		t.Fatalf("LockBatch(CheckRevision) = (%+v, %v)", lockRes, err)
	}
	locks, err := fsys.GetLocks(ctx, "/", svn.DepthInfinity)
	if err != nil || locks["/f4.txt"] == nil {
		t.Fatalf("GetLocks(/) = (%v, %v)", locks, err)
	}

	fsys.config.CompressPackedRevProps = true
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	encodedPack, err := encodeRevpropPack(1, rawValues, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), encodedPack, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(4)

	if casErr := fsys.ChangeRevisionProp(ctx, 2, "svn:author", []byte("bob"), []byte("wrong"), false); !errors.Is(casErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(CAS mismatch) = %v, want ErrFSPropBasevalueMismatch", casErr)
	}
	if err = fsys.ChangeRevisionProp(ctx, 2, "svn:author", []byte("bob"), []byte("alice"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(CAS match): %v", err)
	}
	props2, err := fsys.RevisionProps(ctx, 2)
	if err != nil || string(props2["svn:author"]) != "bob" {
		t.Fatalf("RevisionProps(2) = (%v, %v), want bob", props2, err)
	}
}

func BenchmarkChangePackedRevisionProp(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	// Create 8 revisions and pack revprop shard 0 (compressed).
	var rawValues [][]byte
	for r := 1; r <= 8; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			b.Fatal(bErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:log", bytes.Repeat([]byte("log-entry-"), 32)); pErr != nil {
			b.Fatal(pErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			b.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)); mErr != nil {
			b.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			b.Fatal(cErr)
		}
		if r < 8 {
			data, dErr := fsys.revisionPropData(ctx, svn.Revnum(r))
			if dErr != nil {
				b.Fatal(dErr)
			}
			rawValues = append(rawValues, data)
		}
	}
	fsys.config.CompressPackedRevProps = true
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o750); err != nil {
		b.Fatal(err)
	}
	encodedPack, err := encodeRevpropPack(1, rawValues, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), encodedPack, 0o600); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n1.0\n1.0\n1.0\n1.0\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("8\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	fsys.minUnpackedRev.Store(8)

	valA := []byte("updated-a")
	valB := []byte("updated-b")
	toggle := false
	b.ReportAllocs()
	for b.Loop() {
		v := valA
		if toggle {
			v = valB
		}
		toggle = !toggle
		if cErr := fsys.ChangeRevisionProp(ctx, 4, "svn:author", v, nil, true); cErr != nil {
			b.Fatal(cErr)
		}
	}
}

// --- revprops_locks_confinement_conformity_test.go ---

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

func TestRevFileCacheConcurrentGetAndEvictionRaceSafety(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsys.Close() })

	// Commit > maxCachedRevFiles revisions so concurrent readers continually
	// trigger LRU evictions in revFileCache.put while revFileCache.get runs
	// revFileCheckPlatform outside c.mu.
	const totalRevs = maxCachedRevFiles + 8
	for i := 1; i <= totalRevs; i++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(i-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		name := "/f" + strconv.Itoa(i) + ".txt"
		if mErr := root.MakeFile(ctx, name); mErr != nil {
			t.Fatal(mErr)
		}
		if aErr := root.ApplyText(ctx, name, strings.NewReader("x\n")); aErr != nil {
			t.Fatal(aErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for iter := range 128 {
				rev := svn.Revnum((worker*13+iter)%totalRevs + 1)
				rf, oErr := fsys.openRevision(ctx, rev)
				if oErr != nil {
					t.Errorf("openRevision(%d): %v", rev, oErr)
					return
				}
				if cErr := rf.close(); cErr != nil {
					t.Errorf("close(%d): %v", rev, cErr)
					return
				}
			}
		})
	}
	wg.Wait()
}
