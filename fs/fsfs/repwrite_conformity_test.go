package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type shortDiscardWriter struct{}

func (shortDiscardWriter) Write(p []byte) (int, error) {
	if len(p) <= 1 {
		return len(p), nil
	}
	return len(p) - 1, nil
}

type cancelAfterChunkReader struct {
	cancel context.CancelFunc
	first  bool
}

func (r *cancelAfterChunkReader) Read(p []byte) (int, error) {
	if !r.first {
		r.first = true
		n := copy(p, "partial-payload-before-cancel\n")
		r.cancel()
		return n, nil
	}
	return 0, io.EOF
}

// TestCheckDeltaChainMaxLinearDeltificationOverflowConformity verifies that
// checkDeltaChain does not suffer signed int64 wraparound on 2*MaxLinearDeltification+2
// when MaxLinearDeltification is configured near math.MaxInt64, preserving
// delta base selection rather than silently falling back to self-deltas.
func TestCheckDeltaChainMaxLinearDeltificationOverflowConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with a file exceeding minDeltaBaseExpandedSize (64 bytes).
	baseText := strings.Repeat("line-of-deltifiable-source-content\n", 8)
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/big.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/big.txt", strings.NewReader(baseText)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	for _, hugeLimit := range []int64{math.MaxInt64 / 2, math.MaxInt64} {
		fsys.config.MaxLinearDeltification = hugeLimit
		fsys.config.MaxDeltificationWalk = math.MaxInt64

		tx2Iface, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		tx2 := tx2Iface.(*Transaction)
		r2Iface, rErr := tx2.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		r2 := r2Iface.(*TxnRoot)
		node, _, reqErr := r2.require(ctx, "/big.txt")
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		baseRep, dErr := tx2.deltaBase(ctx, node, false)
		if dErr != nil || baseRep == nil || baseRep.Revision != 1 {
			t.Fatalf("deltaBase(MaxLinearDeltification=%d) = (%+v, %v), want r1 base rep",
				hugeLimit, baseRep, dErr)
		}
		if aErr := tx2.Abort(ctx); aErr != nil {
			t.Fatal(aErr)
		}
	}

	// Negative MaxLinearDeltification (accepted by fsfs.conf down to math.MinInt32)
	// must continue rejecting delta bases cleanly rather than bypassing the limit.
	for _, negLimit := range []int64{-1, math.MinInt32} {
		fsys.config.MaxLinearDeltification = negLimit
		txNegIface, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		txNeg := txNegIface.(*Transaction)
		rNegIface, rErr := txNeg.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		node, _, reqErr := rNegIface.(*TxnRoot).require(ctx, "/big.txt")
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if baseRep, dErr := txNeg.deltaBase(ctx, node, false); dErr != nil || baseRep != nil {
			t.Fatalf("deltaBase(MaxLinearDeltification=%d) = (%+v, %v), want (nil, nil)", negLimit, baseRep, dErr)
		}
		if aErr := txNeg.Abort(ctx); aErr != nil {
			t.Fatal(aErr)
		}
	}
	fsys.config.MaxLinearDeltification = math.MaxInt64

	// Commit r2 under MaxLinearDeltification = math.MaxInt64 and verify roundtrip + svnadmin verify.
	txCommit, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := txCommit.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	updatedText := baseText + "appended-delta-tail\n"
	if err = rc.ApplyText(ctx, "/big.txt", strings.NewReader(updatedText)); err != nil {
		t.Fatal(err)
	}
	if _, err = txCommit.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = fsys.Verify(ctx, 0, 2); err != nil {
		t.Fatalf("Verify(0..2) = %v", err)
	}
	rev2Root, err := fsys.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err = rev2Root.FileContents(ctx, "/big.txt", &got); err != nil || got.String() != updatedText {
		t.Fatalf("FileContents(/big.txt@r2) = (%q, %v)", got.String(), err)
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, cmdErr := exec.CommandContext(ctx, svnadmin, "verify", repoDir).CombinedOutput(); cmdErr != nil { //nolint:gosec // test temp dir
			t.Fatalf("svnadmin verify: %v\n%s", cmdErr, out)
		}
	}
}

// TestEncodeRepDigestsPoolingAndErrorSafetyConformity verifies:
//   - Directory representations and pre-format-4 representations omit SHA-1 and
//     uniquifier without advancing nextNode (transaction.c:digests_final).
//   - Format >= 4 file and property representations compute exact MD5 and SHA-1
//     across PLAIN and DELTA (none/zlib/lz4) modes.
//   - Mid-stream context cancellation, short writes, and nextNode sequence
//     overflow leave pooled hashers clean for subsequent calls.
func TestEncodeRepDigestsPoolingAndErrorSafetyConformity(t *testing.T) {
	t.Parallel()
	verifyDirAndLegacyFormatDigests(t)
	verifyCompressionModesAndPoolHygiene(t)
}

func verifyDirAndLegacyFormatDigests(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// Format 8 directory representations (PLAIN and DELTA) must omit SHA1/Uniquifier
	// and preserve tx.nextNode.
	v8Dir := filepath.Join(t.TempDir(), "v8")
	v8FS, err := Create(ctx, v8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v8FS) })

	txIface, err := v8FS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txIface.(*Transaction)
	dirPayload := "K 5\na.txt\nV 12\nfile 1.0.r1/3\nEND\n"
	wantMD5Sum := md5.Sum([]byte(dirPayload))
	wantMD5 := hex.EncodeToString(wantMD5Sum[:])

	for _, dirDelta := range []bool{false, true} {
		v8FS.config.EnableDirDeltification = dirDelta
		beforeSeq := tx.nextNode
		var out bytes.Buffer
		rep, encErr := tx.encodeRep(ctx, &txnNode{kind: svn.NodeDir, newNode: true}, p2lDirRepresentation, strings.NewReader(dirPayload), &out)
		if encErr != nil {
			t.Fatalf("encodeRep(dir, delta=%v): %v", dirDelta, encErr)
		}
		if rep.MD5 != wantMD5 || rep.SHA1 != "" || rep.Uniquifier != "" {
			t.Fatalf("dir rep (delta=%v) = %+v, want MD5=%s, empty SHA1/Uniquifier", dirDelta, rep, wantMD5)
		}
		if tx.nextNode != beforeSeq {
			t.Fatalf("dir encodeRep advanced nextNode (%d -> %d)", beforeSeq, tx.nextNode)
		}
	}

	// Format 3 (< 4) file representation omits SHA1 and Uniquifier.
	v3Dir := filepath.Join(t.TempDir(), "v3")
	v3FS, err := Create(ctx, v3Dir, CreateOptions{Format: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v3FS) })

	v3TxIface, err := v3FS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	v3Tx := v3TxIface.(*Transaction)
	var v3Out bytes.Buffer
	v3Rep, err := v3Tx.encodeRep(ctx, &txnNode{kind: svn.NodeFile, newNode: true}, p2lFileRepresentation, strings.NewReader(dirPayload), &v3Out)
	if err != nil {
		t.Fatal(err)
	}
	if v3Rep.MD5 != wantMD5 || v3Rep.SHA1 != "" || v3Rep.Uniquifier != "" {
		t.Fatalf("format 3 file rep = %+v, want MD5=%s and empty SHA1/Uniquifier", v3Rep, wantMD5)
	}
}

func verifyCompressionModesAndPoolHygiene(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "v8-modes")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	txIface, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tx := txIface.(*Transaction)

	// 1. Trigger mid-stream cancellation in both PLAIN and DELTA modes to ensure
	// pooled hashers are reset cleanly before reuse.
	for _, plainMode := range []bool{true, false} {
		fsys.config.EnablePropsDeltification = !plainMode
		cCtx, cancel := context.WithCancel(ctx)
		var out bytes.Buffer
		_, cErr := tx.encodeRep(cCtx, &txnNode{kind: svn.NodeFile, newNode: true},
			p2lFileProperties, &cancelAfterChunkReader{cancel: cancel}, &out)
		if !errors.Is(cErr, context.Canceled) {
			t.Fatalf("encodeRep(canceled, plain=%v) = %v, want context.Canceled", plainMode, cErr)
		}
	}

	// 2. Short write in writePlainRepPayload returns io.ErrShortWrite.
	if _, _, _, swErr := writePlainRepPayload(ctx, strings.NewReader("hello"), shortDiscardWriter{}, nil); !errors.Is(swErr, io.ErrShortWrite) {
		t.Fatalf("writePlainRepPayload(short write) = %v, want io.ErrShortWrite", swErr)
	}

	// 3. Subsequent PLAIN and DELTA (none, zlib, lz4) encodes produce exact MD5 & SHA1.
	payload := "clean-post-cancel-payload-verification\n"
	mdSum := md5.Sum([]byte(payload))
	shaSum := sha1.Sum([]byte(payload))
	wantMD5 := hex.EncodeToString(mdSum[:])
	wantSHA1 := hex.EncodeToString(shaSum[:])

	for _, mode := range []Compression{CompressionNone, CompressionZlib, CompressionLZ4} {
		fsys.config.Compression = mode
		for _, plain := range []bool{true, false} {
			fsys.config.EnablePropsDeltification = !plain
			var out bytes.Buffer
			rep, encErr := tx.encodeRep(ctx, &txnNode{kind: svn.NodeFile, newNode: true},
				p2lFileProperties, strings.NewReader(payload), &out)
			if encErr != nil {
				t.Fatalf("encodeRep(mode=%v, plain=%v): %v", mode, plain, encErr)
			}
			if rep.MD5 != wantMD5 || rep.SHA1 != wantSHA1 || !strings.HasPrefix(rep.Uniquifier, tx.name+"/_") {
				t.Fatalf("rep(mode=%v, plain=%v) = %+v, want MD5=%s SHA1=%s", mode, plain, rep, wantMD5, wantSHA1)
			}
		}
	}

	// 4. nextRepUniquifier rejects math.MaxInt64-1 overflow cleanly.
	tx.nextNode = math.MaxInt64 - 1
	if _, ovErr := tx.nextRepUniquifier(); !errors.Is(ovErr, svn.ErrFSCorrupt) {
		t.Fatalf("nextRepUniquifier(MaxInt64-1) = %v, want ErrFSCorrupt", ovErr)
	}
}
