package fsfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilRevpropCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilRevpropCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilRevpropCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilRevpropCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilRevpropCtx) Value(key any) any           { return c.parent.Value(key) }

func TestCompressPackedRevPropsConformityAndUnpackedFallback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Unit check on encodeRevpropPack: compressible payloads shrink with zlib,
	// whereas incompressible payloads and payloads whose compressed ratio exceeds
	// maxExpansion fall back to uncompressed framing so len(payload) == origLen
	// and decodePackedString's expansion guard are never violated.
	compressible := [][]byte{bytes.Repeat([]byte("K 7\nsvn:log\nV 40\nrepeated-log-text-for-zlib\nEND\n"), 20)}
	packedComp, err := encodeRevpropPack(1, compressible, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	packedRaw, err := encodeRevpropPack(1, compressible, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	if len(packedComp) >= len(packedRaw) {
		t.Fatalf("expected compressed revprop pack (%d bytes) < uncompressed (%d bytes)", len(packedComp), len(packedRaw))
	}
	decoded, err := decodePackedString(packedComp)
	if err != nil {
		t.Fatalf("decodePackedString(compressed) = %v", err)
	}
	start, vals, err := parseRevpropPack(decoded, 1)
	if err != nil || start != 1 || len(vals) != 1 || !bytes.Equal(vals[0], compressible[0]) {
		t.Fatalf("parseRevpropPack(compressed) = (%d, %d, %v)", start, len(vals), err)
	}

	// When compression exceeds maxExpansion, encodeRevpropPack must fall back to
	// raw framing (identical to compress=false) so decodePackedString succeeds.
	packedCapped, err := encodeRevpropPack(1, compressible, true, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(packedCapped, packedRaw) {
		t.Fatalf("expected raw fallback when ratio exceeds maxExpansion: got %d bytes, want %d", len(packedCapped), len(packedRaw))
	}
	if decodedCapped, decErr := decodePackedString(packedCapped); decErr != nil {
		t.Fatalf("decodePackedString(expansion-capped fallback) = %v", decErr)
	} else if _, cappedVals, parseErr := parseRevpropPack(decodedCapped, 1); parseErr != nil || !bytes.Equal(cappedVals[0], compressible[0]) {
		t.Fatalf("roundtrip expansion-capped revprop pack failed: %v", parseErr)
	}

	incompressible := make([]byte, 64)
	if _, err = rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}
	packedRand, err := encodeRevpropPack(1, [][]byte{incompressible}, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	decodedRand, err := decodePackedString(packedRand)
	if err != nil {
		t.Fatalf("decodePackedString(incompressible) = %v", err)
	}
	if _, randVals, parseErr := parseRevpropPack(decodedRand, 1); parseErr != nil || !bytes.Equal(randVals[0], incompressible) {
		t.Fatalf("roundtrip incompressible revprop pack failed: %v", parseErr)
	}

	// 2. Negative revision and invalid property names fail upfront before locking.
	// ShardSize: 3 places r0, r1, r2 in shard 0 so packing shard 0 puts multiple
	// nonzero revisions (r1 and r2) into one pack that splits on oversized edits.
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	var typedNil *typedNilRevpropCtx
	var typedNilCtx context.Context = typedNil
	if err = f.ChangeRevisionProp(typedNilCtx, -1, svnprops.Log, []byte("x"), nil, true); !errors.Is(err, svn.ErrFSNoSuchRevision) {
		t.Fatalf("ChangeRevisionProp(-1) = %v, want ErrFSNoSuchRevision", err)
	}
	for _, badName := range []string{"", "bad\x00name", "bad\nname", "bad\rname"} {
		if err = f.ChangeRevisionProp(ctx, 0, badName, []byte("x"), nil, true); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeRevisionProp(%q) = %v, want ErrIncorrectParams", badName, err)
		}
	}

	// Commit 3 revisions so shard 0 (r0..r2, with packed revprops r1..r2) is complete.
	for _, pathName := range []string{"/a", "/b", "/c"} {
		y, yErr := f.YoungestRevision(ctx)
		if yErr != nil {
			t.Fatal(yErr)
		}
		tx, txErr := f.BeginTxn(ctx, y)
		if txErr != nil {
			t.Fatal(txErr)
		}
		tr, rootErr := tx.Root(ctx)
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		if err = tr.MakeDir(ctx, pathName); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	// Enable compress-packed-revprops = true and reopen so staleHandle observes it,
	// while starting with MinUnpackedRevision == 0 to verify external svnadmin pack
	// fallback in RevisionProps!
	confData := "[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = 1\n"
	if err = os.WriteFile(filepath.Join(repoDir, "db", "fsfs.conf"), []byte(confData), 0o600); err != nil {
		t.Fatal(err)
	}
	staleHandle, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, staleHandle) })

	svnadminBin, err := exec.LookPath("svnadmin")
	if err != nil {
		return
	}
	svnBin, err := exec.LookPath("svn")
	if err != nil {
		return
	}
	if out, packErr := exec.CommandContext(ctx, svnadminBin, "pack", repoDir).CombinedOutput(); packErr != nil { //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
		t.Fatalf("svnadmin pack: %v (%s)", packErr, out)
	}

	// staleHandle still had MinUnpackedRevision == 0 before svnadmin pack;
	// RevisionProps(1) must seamlessly fall back to the packed revprops and advance minUnpackedRev!
	if _, err = staleHandle.RevisionProps(typedNilCtx, 1); err != nil {
		t.Fatalf("staleHandle.RevisionProps(1) after external svnadmin pack = %v", err)
	}

	// Rewrite r1 and r2 revprops via go-svn with compressible text exceeding
	// revprop-pack-size = 1 KiB, forcing shard 0's multi-revision pack to split
	// into distinct compressed pack files.
	bigLogR1 := []byte(strings.Repeat("compressed packed revprop r1 line for Apache interop\n", 40))
	bigLogR2 := []byte(strings.Repeat("compressed packed revprop r2 line for Apache interop\n", 40))
	if err = staleHandle.ChangeRevisionProp(ctx, 1, svnprops.Log, bigLogR1, nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(r1 compressed split) = %v", err)
	}
	if err = staleHandle.ChangeRevisionProp(ctx, 2, svnprops.Log, bigLogR2, nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(r2 compressed) = %v", err)
	}
	packDir := filepath.Join(repoDir, "db", "revprops", "0.pack")
	manifestBytes, err := os.ReadFile(filepath.Join(packDir, "manifest")) //nolint:gosec // reading test repository manifest in t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	manifestFiles := strings.Fields(string(manifestBytes))
	if len(manifestFiles) != 2 || manifestFiles[0] == manifestFiles[1] {
		t.Fatalf("expected shard 0 manifest to split r1 and r2 into distinct packs, got %v", manifestFiles)
	}
	packRoot, err := os.OpenRoot(packDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, packRoot) })
	for i, packFile := range manifestFiles {
		info, statErr := packRoot.Stat(packFile)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Size() >= int64(len(bigLogR1)) {
			t.Fatalf("split pack %s (r%d) was not compressed: size=%d >= raw log len=%d", packFile, i+1, info.Size(), len(bigLogR1))
		}
	}
	gotR1, err := staleHandle.RevisionProps(ctx, 1)
	if err != nil || !bytes.Equal(gotR1[svnprops.Log], bigLogR1) {
		t.Fatalf("RevisionProps(r1) mismatch after compressed split: err=%v", err)
	}
	gotR2, err := staleHandle.RevisionProps(ctx, 2)
	if err != nil || !bytes.Equal(gotR2[svnprops.Log], bigLogR2) {
		t.Fatalf("RevisionProps(r2) mismatch after compressed split: err=%v", err)
	}

	repoURL := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(repoDir), "/")}).String()
	for revStr, wantLog := range map[string][]byte{"1": bigLogR1, "2": bigLogR2} {
		out, propErr := exec.CommandContext(ctx, svnBin, "propget", "--revprop", "-r", revStr, "--strict", "svn:log", repoURL).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
		if propErr != nil || !bytes.Equal(out, wantLog) {
			t.Fatalf("Apache svn propget -r %s on go-svn compressed split revprop pack = (%v, len=%d), want len=%d (%s)", revStr, propErr, len(out), len(wantLog), out)
		}
	}
	if verifyOut, verifyErr := exec.CommandContext(ctx, svnadminBin, "verify", "-q", repoDir).CombinedOutput(); verifyErr != nil { //nolint:gosec // local svnadmin CLI conformity check in t.TempDir()
		t.Fatalf("Apache svnadmin verify on go-svn compressed revprop pack failed: %v (%s)", verifyErr, verifyOut)
	}
}

func TestVerifyCancellationAndNilGuards(t *testing.T) {
	t.Parallel()
	var nilFS *FS
	var typedNil *typedNilRevpropCtx
	var typedNilCtx context.Context = typedNil

	if err := nilFS.Verify(typedNilCtx, 0, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFS.Verify = %v, want ErrIncorrectParams", err)
	}
	if err := verifyIndexes(typedNilCtx, nil, 0, 0, 1); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("verifyIndexes(nil reader) = %v, want ErrIncorrectParams", err)
	}

	f, err := Create(t.Context(), filepath.Join(t.TempDir(), "verify-repo"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	if err = f.Verify(typedNilCtx, 0, 0); err != nil {
		t.Fatalf("Verify(typed-nil ctx, r0) = %v", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err = f.Verify(canceled, 0, 0); err != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Verify(pre-canceled) = %v (%T), want exact context.Canceled", err, err)
	}

	// Zero-alloc parseLogicalFooter on valid footer buffer.
	const footerText = "10 0123456789abcdef0123456789abcdef 20 fedcba9876543210fedcba9876543210"
	raw := append(bytes.Repeat([]byte("x"), 32), footerText...)
	raw = append(raw, byte(len(footerText)))
	if _, err = parseLogicalFooter(raw); err != nil {
		t.Fatal(err)
	}
}
