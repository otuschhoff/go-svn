package fsfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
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
	// whereas incompressible payloads fall back to uncompressed framing so
	// len(payload) == origLen is never violated.
	compressible := [][]byte{bytes.Repeat([]byte("K 7\nsvn:log\nV 40\nrepeated-log-text-for-zlib\nEND\n"), 20)}
	packedComp, err := encodeRevpropPack(1, compressible, true)
	if err != nil {
		t.Fatal(err)
	}
	packedRaw, err := encodeRevpropPack(1, compressible, false)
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

	incompressible := make([]byte, 64)
	if _, err = rand.Read(incompressible); err != nil {
		t.Fatal(err)
	}
	packedRand, err := encodeRevpropPack(1, [][]byte{incompressible}, true)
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
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 2})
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

	// Commit 2 revisions so shard 0 can be packed by svnadmin when available.
	for _, pathName := range []string{"/a", "/b"} {
		tx, txErr := f.BeginTxn(ctx, svn.Revnum(len(pathName)-2))
		if txErr != nil {
			y, _ := f.YoungestRevision(ctx)
			tx, txErr = f.BeginTxn(ctx, y)
			if txErr != nil {
				t.Fatal(txErr)
			}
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

	// Enable compress-packed-revprops = true and reopen so f2 observes it, while
	// keeping an earlier handle staleHandle with MinUnpackedRevision == 0 to verify
	// external svnadmin pack fallback in RevisionProps!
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

	// Rewrite r1 and r2 revprops via go-svn with compressible text (causing both
	// zlib compression AND pack splitting under revprop-pack-size = 1 KiB), then
	// verify Apache svn and svnadmin read the compressed packs without error!
	bigLog := []byte(strings.Repeat("compressed packed revprop line for Apache interop\n", 40))
	if err = staleHandle.ChangeRevisionProp(ctx, 1, svnprops.Log, bigLog, nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(r1 compressed) = %v", err)
	}
	if err = staleHandle.ChangeRevisionProp(ctx, 2, svnprops.Log, bigLog, nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(r2 compressed split) = %v", err)
	}
	gotProps, err := staleHandle.RevisionProps(ctx, 1)
	if err != nil || !bytes.Equal(gotProps[svnprops.Log], bigLog) {
		t.Fatalf("RevisionProps(r1) mismatch after compressed rewrite: err=%v", err)
	}

	repoURL := "file://" + filepath.ToSlash(repoDir)
	out, err := exec.CommandContext(ctx, svnBin, "propget", "--revprop", "-r", "1", "--strict", "svn:log", repoURL).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
	if err != nil || !bytes.Equal(out, bigLog) {
		t.Fatalf("Apache svn propget on go-svn compressed revprop pack = (%v, len=%d), want len=%d (%s)", err, len(out), len(bigLog), out)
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
