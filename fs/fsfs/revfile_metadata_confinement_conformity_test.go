package fsfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
