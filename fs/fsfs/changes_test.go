package fsfs

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestParseChangesSpaces(t *testing.T) {
	t.Parallel()
	for prefix, kind := range map[string]svn.NodeKind{
		"add true false":           svn.NodeUnknown,
		"add-dir false true":       svn.NodeDir,
		"add-file true true false": svn.NodeFile,
		"add-dir false true true":  svn.NodeDir,
	} {
		const name, source = "/ leading /two  spaces ", "/source file  "
		changes, err := parseChanges([]byte("0.0.r3/2 " + prefix + " " + name + "\n2 " + source + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		c := changes[name]
		if c.Path != name || c.NodeKind != kind || c.CopyFromRev != 2 || c.CopyFromPath != source {
			t.Errorf("%s: %+v", prefix, changes)
		}
	}
}

func TestFSFSSlice2HardeningAndConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// NUL bytes in canonicalAbsolutePath are rejected across noderev and changes.
	if canonicalAbsolutePath("/a\x00b") {
		t.Fatal("canonicalAbsolutePath accepted NUL byte")
	}
	if _, err := parseChanges([]byte("0.0.r1/1 add-file true false /a\x00b\n\n")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("parseChanges NUL path = %v, want ErrFSCorrupt", err)
	}

	// Oversized node-revision line wraps ErrFSCorrupt and preserves bufio.ErrTooLong.
	oversized := bytes.Repeat([]byte("a"), maxNodeRevisionLineBytes)
	var fields nodeRevFields
	if err := fields.parse(oversized); !errors.Is(err, svn.ErrFSCorrupt) || !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("oversized nodeRevFields.parse = %v, want ErrFSCorrupt wrapping bufio.ErrTooLong", err)
	}

	// inflatePackedRevprops rejects trailing bytes after a valid zlib stream and
	// recovers cleanly after a corrupt zlib header without poisoning the pool.
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write([]byte("payload"))
	_ = zw.Close()
	validZlib := zbuf.Bytes()
	if got, err := inflatePackedRevprops(validZlib, len("payload")); err != nil || string(got) != "payload" {
		t.Fatalf("inflatePackedRevprops(valid) = (%q, %v)", got, err)
	}
	if _, err := inflatePackedRevprops(append(bytes.Clone(validZlib), 0x00), len("payload")); !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) {
		t.Fatalf("inflatePackedRevprops(trailing) = %v, want ErrFSPackedRevpropReadFailure", err)
	}
	if _, err := inflatePackedRevprops([]byte{0xff, 0xff, 0xff}, 4); !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) {
		t.Fatalf("inflatePackedRevprops(corrupt) = %v, want ErrFSPackedRevpropReadFailure", err)
	}
	if got, err := inflatePackedRevprops(validZlib, len("payload")); err != nil || string(got) != "payload" {
		t.Fatalf("inflatePackedRevprops(after corrupt) = (%q, %v)", got, err)
	}

	// Nil *FS and nil ctx guards on RevisionProps and ChangeRevisionProp.
	var nilFS *FS
	var nilCtx context.Context
	if _, err := nilFS.RevisionProps(nilCtx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil RevisionProps = %v, want ErrIncorrectParams", err)
	}
	if err := nilFS.ChangeRevisionProp(nilCtx, 0, "k", []byte("v"), nil, true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil ChangeRevisionProp = %v, want ErrIncorrectParams", err)
	}

	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, f)
	if _, err = f.RevisionProps(nilCtx, 0); err != nil {
		t.Fatalf("RevisionProps(nil ctx) = %v", err)
	}
	if err = f.ChangeRevisionProp(nilCtx, 0, "custom:k", []byte("v"), nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(nil ctx) = %v", err)
	}

	// openStream honors a canceled ctx before opening a chained base representation.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	h := representationHeader{
		plain:  true,
		base:   &Representation{Revision: 0, Item: 0, Length: 0},
		data:   bytes.NewReader(nil),
		close:  func() error { return nil },
		finish: func() error { return nil },
	}
	if _, err = f.openStream(canceled, nil, h); !errors.Is(err, context.Canceled) {
		t.Fatalf("openStream(canceled) = %v, want context.Canceled", err)
	}
}

func TestFSFSSlice3HardeningAndConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var nilCtx context.Context

	// Nil *FS, *Root, and *Transaction receivers never panic.
	var nilFS *FS
	if err := nilFS.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	if _, err := nilFS.BeginTxn(nilCtx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil BeginTxn = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFS.RevisionRoot(nilCtx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil RevisionRoot = %v, want ErrIncorrectParams", err)
	}
	if err := nilFS.Verify(nilCtx, 0, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Verify = %v, want ErrIncorrectParams", err)
	}

	var nilRoot *Root
	if nilRoot.Revision() != svn.InvalidRevnum {
		t.Fatalf("nil Root.Revision() = %d, want InvalidRevnum", nilRoot.Revision())
	}

	var nilTxn *Transaction
	if nilTxn.Name() != "" || nilTxn.BaseRevision() != svn.InvalidRevnum {
		t.Fatal("nil Transaction Name/BaseRevision returned non-zero values")
	}
	if _, err := nilTxn.Root(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Txn.Root = %v", err)
	}
	if _, err := nilTxn.Properties(nilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Txn.Properties = %v", err)
	}
	if err := nilTxn.ChangeProperty(nilCtx, "k", []byte("v")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Txn.ChangeProperty = %v", err)
	}
	if err := nilTxn.Abort(nilCtx); err != nil {
		t.Fatalf("nil Txn.Abort = %v", err)
	}

	// Valid repo: nil ctx, nil writer, FNV-1a-32 checksum, and MaxInt64 txn-current overflow.
	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, f)

	if err = f.Verify(nilCtx, 0, 0); err != nil {
		t.Fatalf("Verify(nil ctx) = %v", err)
	}
	txnIface, err := f.BeginTxn(nilCtx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(nil ctx) = %v", err)
	}
	txnRoot, err := txnIface.Root(nilCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	payload := []byte("fnv1a32 parity payload\n")
	if err = txnRoot.ApplyText(ctx, "/f.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.FileContents(ctx, "/f.txt", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("TxnRoot.FileContents(nil writer) = %v, want ErrIncorrectParams", err)
	}
	rev, err := txnIface.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	root, err := f.RevisionRoot(nilCtx, rev)
	if err != nil {
		t.Fatalf("RevisionRoot(nil ctx) = %v", err)
	}
	if err = root.FileContents(ctx, "/f.txt", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Root.FileContents(nil writer) = %v, want ErrIncorrectParams", err)
	}
	gotFNV, err := root.FileChecksum(ctx, "/f.txt", svn.ChecksumFNV1a32)
	if err != nil {
		t.Fatal(err)
	}
	if wantFNV := svn.Sum(svn.ChecksumFNV1a32, payload); !gotFNV.Equal(wantFNV) {
		t.Fatalf("FNV-1a-32 = %s, want %s", gotFNV.Hex(), wantFNV.Hex())
	}

	// Abort(nil ctx) cleans up cleanly without panicking.
	abortTxn, err := f.BeginTxn(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	if err = abortTxn.Abort(nilCtx); err != nil {
		t.Fatalf("Abort(nil ctx) = %v", err)
	}

	// db/txn-current at math.MaxInt64 must return ErrFSCorrupt, not overflow sequence+1.
	maxSeq := strconv.FormatInt(math.MaxInt64, txnSequenceBase) + "\n"
	if err = os.WriteFile(filepath.Join(dir, "db", "txn-current"), []byte(maxSeq), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = f.BeginTxn(ctx, rev); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(MaxInt64 seq) = %v, want ErrFSCorrupt", err)
	}
}

func TestFSFSSlice4HardeningAndConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var nilCtx context.Context

	// Nil *Transaction Commit and nil *FS OpenTxn never panic.
	var nilTxn *Transaction
	if _, err := nilTxn.Commit(nilCtx, nil, false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Commit = %v, want ErrIncorrectParams", err)
	}
	var nilFS *FS
	if _, err := nilFS.OpenTxn(nilCtx, "0-0"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil OpenTxn = %v, want ErrIncorrectParams", err)
	}

	// Create validates Compression upfront before creating the directory.
	badDir := filepath.Join(t.TempDir(), "bad-comp")
	if _, err := Create(ctx, badDir, CreateOptions{Format: 3, Compression: CompressionLZ4}); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("Create(format 3, lz4) = %v, want ErrFSUnsupportedFormat", err)
	}
	if _, err := os.Stat(badDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s not to be created on invalid compression, stat err = %v", badDir, err)
	}
	if _, err := Create(ctx, badDir, CreateOptions{Format: 8, Compression: Compression("bogus")}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Create(bogus compression) = %v, want ErrIncorrectParams", err)
	}

	// Create, OpenTxn, and Commit tolerate nil ctx cleanly.
	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(nilCtx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(nil ctx) = %v", err)
	}
	defer testutil.Close(t, f)

	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	resumed, err := f.OpenTxn(nilCtx, txn.Name())
	if err != nil {
		t.Fatalf("OpenTxn(nil ctx) = %v", err)
	}
	rev, err := resumed.Commit(nilCtx, nil, false)
	if err != nil || rev != 1 {
		t.Fatalf("Commit(nil ctx) = (%d, %v), want (1, nil)", rev, err)
	}

	// validateCommitLocks reports missing lock tokens in deterministic sorted path order.
	locked := map[string]*svn.Lock{
		"/z.txt": {Path: "/z.txt", Token: "tok-z", Owner: "alice"},
		"/a.txt": {Path: "/a.txt", Token: "tok-a", Owner: "alice"},
		"/m.txt": {Path: "/m.txt", Token: "tok-m", Owner: "alice"},
	}
	for range 10 {
		err = validateCommitLocks(ctx, locked, nil)
		if !errors.Is(err, svn.ErrFSBadLockToken) || !strings.Contains(err.Error(), "'/a.txt'") {
			t.Fatalf("validateCommitLocks = %v, want ErrFSBadLockToken for /a.txt first", err)
		}
	}
}
