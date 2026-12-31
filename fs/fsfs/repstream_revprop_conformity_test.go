package fsfs

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRepStreamPooledDigestsBlockCrossDeltaAndRevpropNoopConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Pooled MD5/SHA1 verification: case-insensitive uppercase hex succeeds,
	// mismatch on MD5 or SHA1 returns ErrChecksumMismatch, MD5-only skips SHA1,
	// and repeated early close() calls are idempotent without double-putting pools.
	payload := []byte("pooled-digest-payload\n")
	mdSum := md5.Sum(payload)
	shaSum := sha1.Sum(payload)
	upperMD5 := strings.ToUpper(hex.EncodeToString(mdSum[:]))
	upperSHA1 := strings.ToUpper(hex.EncodeToString(shaSum[:]))

	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	var out bytes.Buffer
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: upperSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, &out)
	if err != nil || !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("expand(uppercase MD5+SHA1) = (%q, %v)", out.Bytes(), err)
	}

	// MD5 mismatch and SHA1 mismatch are both detected cleanly.
	badMD5 := "f" + upperMD5[1:]
	if strings.EqualFold(badMD5, upperMD5) {
		badMD5 = "0" + upperMD5[1:]
	}
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: badMD5, SHA1: upperSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, io.Discard)
	if !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("expand(bad MD5) = %v, want ErrChecksumMismatch", err)
	}

	badSHA1 := "f" + upperSHA1[1:]
	if strings.EqualFold(badSHA1, upperSHA1) {
		badSHA1 = "0" + upperSHA1[1:]
	}
	err = f.expand(ctx, &Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: badSHA1}, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}, io.Discard)
	if !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("expand(bad SHA1) = %v, want ErrChecksumMismatch", err)
	}

	// Early close before reading EOF releases hashes idempotently.
	stream, err := f.openStream(ctx, nil, representationHeader{
		plain:  true,
		data:   bytes.NewReader(payload),
		close:  func() error { return nil },
		finish: func() error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	stream.verify(&Representation{ExpandedSize: int64(len(payload)), MD5: upperMD5, SHA1: upperSHA1})
	stream.close()
	stream.close()

	// 2. ChangeRevisionProp no-op skip (fs_fs.c:change_rev_prop_body):
	// setting an identical value or deleting an absent property does not rewrite
	// the revprop file on disk, while oldValue mismatch is still enforced first!
	if err = f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), nil, false); err != nil {
		t.Fatal(err)
	}
	r0RevpropPath := f.unpackedRevpropPath(0)
	beforeInfo, err := os.Stat(r0RevpropPath)
	if err != nil {
		t.Fatal(err)
	}

	// Basevalue mismatch is still checked BEFORE the no-op shortcut.
	if bErr := f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), []byte("wrong-old"), false); !errors.Is(bErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(wrong oldValue with same new value) = %v, want ErrFSPropBasevalueMismatch", bErr)
	}
	if bErr := f.ChangeRevisionProp(ctx, 0, "absent:prop", nil, []byte("expected-present"), false); !errors.Is(bErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(delete absent with non-nil oldValue) = %v, want ErrFSPropBasevalueMismatch", bErr)
	}

	// Valid no-op set (identical value) and no-op delete (absent prop) leave the inode untouched!
	if err = f.ChangeRevisionProp(ctx, 0, "svn:log", []byte("seed"), []byte("seed"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(no-op set) = %v", err)
	}
	if err = f.ChangeRevisionProp(ctx, 0, "absent:prop", nil, nil, false); err != nil {
		t.Fatalf("ChangeRevisionProp(no-op delete) = %v", err)
	}
	afterInfo, err := os.Stat(r0RevpropPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("expected no-op ChangeRevisionProp to leave loose revprop file untouched without atomic replacement")
	}

	// 3. BlockRead + TxDeltas: a delta representation straddling a 1 KiB block
	// boundary populates cache.deltas while in-block deltas stay in cache.blocks.
	blockDir := filepath.Join(t.TempDir(), "block-repo")
	blockFS, err := Create(ctx, blockDir, CreateOptions{Format: 8, Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, blockFS)
	if err = os.WriteFile(filepath.Join(blockDir, "db", "fsfs.conf"), []byte("[io]\nblock-size = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultCacheConfig()
	cfg.BlockRead = true
	cfg.TxDeltas = true
	cache := NewCache(cfg)
	reopened, err := OpenWithCache(ctx, blockDir, cache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })

	tx, err := reopened.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// ~1.5 KiB incompressible svndiff0 delta spans across a 1 KiB [io] block-size boundary.
	largeText := make([]byte, 1536)
	rng := rand.NewChaCha8([32]byte{9})
	if _, err = rng.Read(largeText); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/cross-block.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(ctx, "/cross-block.txt", bytes.NewReader(largeText)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	r1, err := reopened.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var gotBuf bytes.Buffer
	if err = r1.FileContents(ctx, "/cross-block.txt", &gotBuf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBuf.Bytes(), largeText) {
		t.Fatal("cross-block FileContents mismatch")
	}
	if cache.deltas.entryCount() == 0 {
		t.Fatal("expected cross-block delta representation (< 32 KiB) to populate cache.deltas when BlockRead=true")
	}
}
