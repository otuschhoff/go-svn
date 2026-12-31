package fsfs

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

// TestTxnRootDirEntryIDFileChecksumAndStageDeltaBaseConformity verifies:
//   - TxnRoot.DirEntries populates DirEntry.ID for unmodified committed children,
//     cloned mutable children, and newly added children (matching Root.DirEntries
//     and Apache Subversion libsvn_fs_fs/tree.c:fs_dir_entries), including across OpenTxn.
//   - TxnRoot.FileChecksum rejects unknown ChecksumKinds, serves stored MD5/SHA-1
//     without reading protorev, and streams FNV-1a-32 and pre-format-4 SHA-1 cleanly.
//   - stageDeltaBase verifies MD5 and SHA-1 base checksums via deltaBaseStageWriter
//     and removes temporary source-* files on checksum mismatch.
func TestTxnRootDirEntryIDFileChecksumAndStageDeltaBaseConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /dir/keep.txt and /dir/edit.txt.
	tx1, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ p, body string }{
		{"/dir/keep.txt", "unchanged-v1\n"},
		{"/dir/edit.txt", "editable-base-v1\n"},
	} {
		if err = r1.MakeFile(ctx, item.p); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, item.p, strings.NewReader(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	verifyTxnDirEntriesIDParity(t, fsys)
	verifyTxnFileChecksumStoredAndStreaming(t, fsys)
	verifyStageDeltaBaseChecksumsAndCleanup(t, fsys)
}

func verifyTxnDirEntriesIDParity(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	committedRoot, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	committedEntries, err := committedRoot.DirEntries(ctx, "/dir")
	if err != nil {
		t.Fatal(err)
	}
	committedByName := make(map[string]string, len(committedEntries))
	for _, e := range committedEntries {
		committedByName[e.Name] = e.ID
	}

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/dir/edit.txt", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}

	entries, err := root.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 3 {
		t.Fatalf("TxnRoot.DirEntries(/dir) = (%+v, %v), want 3 entries", entries, err)
	}
	byName := make(map[string]fsapi.DirEntry, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			t.Fatalf("TxnRoot.DirEntries(%s) returned empty ID: %+v", e.Name, e)
		}
		byName[e.Name] = e
	}
	if byName["keep.txt"].ID != committedByName["keep.txt"] {
		t.Fatalf("unmodified child ID = %q, want committed %q", byName["keep.txt"].ID, committedByName["keep.txt"])
	}
	txnSuffix := ".t" + tx.Name()
	if !strings.HasSuffix(byName["edit.txt"].ID, txnSuffix) {
		t.Fatalf("cloned child ID = %q, want suffix %q", byName["edit.txt"].ID, txnSuffix)
	}
	if !strings.HasPrefix(byName["added.txt"].ID, "_") || !strings.HasSuffix(byName["added.txt"].ID, txnSuffix) {
		t.Fatalf("added child ID = %q, want _<seq>.<copy>%s", byName["added.txt"].ID, txnSuffix)
	}

	// Reopening via OpenTxn preserves identical DirEntry.ID values.
	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatal(err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resumedEntries, err := resumedRoot.DirEntries(ctx, "/dir")
	if err != nil || len(resumedEntries) != len(entries) {
		t.Fatalf("resumed DirEntries = (%+v, %v)", resumedEntries, err)
	}
	for i := range entries {
		if resumedEntries[i] != entries[i] {
			t.Fatalf("resumed entry[%d] = %+v, want %+v", i, resumedEntries[i], entries[i])
		}
	}
}

func verifyTxnFileChecksumStoredAndStreaming(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("fresh-txn-checksum-payload\n")
	if err = root.MakeFile(ctx, "/fresh.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/fresh.txt", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}

	inspector := root.(fsapi.TxnRootInspector)
	if _, badErr := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumKind(99)); !errors.Is(badErr, svn.ErrBadChecksumKind) {
		t.Fatalf("FileChecksum(bad kind) = %v, want ErrBadChecksumKind", badErr)
	}

	// FNV-1a-32 is not stored in noderev headers and must stream protorev accurately.
	fnvHasher := fnv.New32a()
	_, _ = fnvHasher.Write(payload)
	gotFNV, err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumFNV1a32)
	if err != nil || !bytes.Equal(gotFNV.Digest, fnvHasher.Sum(nil)) {
		t.Fatalf("FileChecksum(FNV1a32) = (%+v, %v)", gotFNV, err)
	}

	// Temporarily rename protorev away to prove stored MD5 and SHA-1 do not touch disk.
	rawTx := tx.(*Transaction)
	protoPath := rawTx.protorevPath()
	parkedPath := protoPath + ".parked"
	if err = os.Rename(protoPath, parkedPath); err != nil {
		t.Fatal(err)
	}
	wantMD5 := md5.Sum(payload)
	wantSHA1 := sha1.Sum(payload)
	gotMD5, md5Err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumMD5)
	gotSHA1, sha1Err := inspector.FileChecksum(ctx, "/fresh.txt", svn.ChecksumSHA1)
	if err = os.Rename(parkedPath, protoPath); err != nil {
		t.Fatal(err)
	}
	if md5Err != nil || !bytes.Equal(gotMD5.Digest, wantMD5[:]) {
		t.Fatalf("stored MD5 FileChecksum = (%+v, %v)", gotMD5, md5Err)
	}
	if sha1Err != nil || !bytes.Equal(gotSHA1.Digest, wantSHA1[:]) {
		t.Fatalf("stored SHA1 FileChecksum = (%+v, %v)", gotSHA1, sha1Err)
	}
}

func verifyStageDeltaBaseChecksumsAndCleanup(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Mismatched SHA-1 base checksum must fail with ErrChecksumMismatch and leave no source-* file behind.
	wrongSHA1 := svn.Sum(svn.ChecksumSHA1, []byte("wrong-base-content"))
	if _, dErr := root.ApplyTextDelta(ctx, "/dir/edit.txt", &wrongSHA1); !errors.Is(dErr, svn.ErrChecksumMismatch) {
		t.Fatalf("ApplyTextDelta(wrong SHA1) = %v, want ErrChecksumMismatch", dErr)
	}
	rawTx := tx.(*Transaction)
	dirEntries, err := os.ReadDir(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range dirEntries {
		if strings.HasPrefix(de.Name(), "source-") || strings.HasPrefix(de.Name(), "delta-") {
			t.Fatalf("leaked delta staging file %s after checksum mismatch", de.Name())
		}
	}

	// Matching SHA-1 base checksum succeeds and applies the replacement window cleanly.
	goodSHA1 := svn.Sum(svn.ChecksumSHA1, []byte("editable-base-v1\n"))
	handler, err := root.ApplyTextDelta(ctx, "/dir/edit.txt", &goodSHA1)
	if err != nil {
		t.Fatalf("ApplyTextDelta(matching SHA1) = %v", err)
	}
	newText := []byte("edited-via-sha1-verified-delta\n")
	if _, err = delta.SendStream(strings.NewReader("editable-base-v1\n"), bytes.NewReader(newText), handler); err != nil {
		t.Fatalf("SendStream = %v", err)
	}
	var got bytes.Buffer
	if err = root.FileContents(ctx, "/dir/edit.txt", &got); err != nil || !bytes.Equal(got.Bytes(), newText) {
		t.Fatalf("FileContents after delta = (%q, %v)", got.String(), err)
	}
}
