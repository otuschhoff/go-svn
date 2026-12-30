package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestWriteLockFileCollisionRetryAndUUIDFallback(t *testing.T) {
	shardDir := filepath.Join(t.TempDir(), "locks", "abc")
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		t.Fatal(err)
	}
	digest := "abcdef0123456789abcdef0123456789"
	target := filepath.Join(shardDir, digest)
	props := svn.Props{
		"path":           []byte("/trunk/a.txt"),
		"token":          []byte("opaquelocktoken:collision"),
		"owner":          []byte("alice"),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte("2026-01-01T00:00:00.000000Z"),
	}

	// 1. Occupy the next sequence slot: writeLockFile retries to the next slot,
	// preserves the stale file untouched, and leaves no new staging file behind.
	firstStale := filepath.Join(shardDir, ".tmp-"+strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase))
	if err := os.WriteFile(firstStale, []byte("stale-one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeLockFile(target, props, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(firstStale); err != nil || string(got) != "stale-one" { //nolint:gosec // test temp dir
		t.Fatalf("first stale file = (%q, %v), want preserved \"stale-one\"", got, err)
	}
	if lock, _, err := readLockFile(target); err != nil || lock == nil || lock.Token != "opaquelocktoken:collision" {
		t.Fatalf("readLockFile(after single collision) = (%+v, %v)", lock, err)
	}

	// 2. Exhaust all maxTxnTempRetries sequence slots: writeLockFile falls back
	// to randomUUID(), preserves all stale files, and leaves no extra temp file.
	nextSeq := txnHashTmpSeq.Load() + 1
	staleFiles := make([]string, 0, maxTxnTempRetries+1)
	staleFiles = append(staleFiles, firstStale)
	for i := range maxTxnTempRetries {
		stale := filepath.Join(shardDir, ".tmp-"+strconv.FormatUint(nextSeq+uint64(i), txnSequenceBase))
		if err := os.WriteFile(stale, []byte("stale-many"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleFiles = append(staleFiles, stale)
	}
	props["token"] = []byte("opaquelocktoken:fallback")
	if err := writeLockFile(target, props, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stale := range staleFiles[1:] {
		if got, err := os.ReadFile(stale); err != nil || string(got) != "stale-many" { //nolint:gosec // test temp dir
			t.Fatalf("stale file %s = (%q, %v), want preserved \"stale-many\"", stale, got, err)
		}
	}
	if lock, _, err := readLockFile(target); err != nil || lock == nil || lock.Token != "opaquelocktoken:fallback" {
		t.Fatalf("readLockFile(after UUID fallback) = (%+v, %v)", lock, err)
	}
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1+len(staleFiles) {
		t.Fatalf("shard entries = %d, want %d (no leaked temp file)", len(entries), 1+len(staleFiles))
	}
}

func TestLocksOnDiskValidationAndUnchangedIndexSkipConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	if _, err = fsys.Lock(ctx, "/trunk/a.txt", "opaquelocktoken:a", "alice", "ok", time.Time{}, false); err != nil {
		t.Fatal(err)
	}

	// 1. parseLock rejects non-canonical/root paths, control-char tokens, and NUL owner/comment.
	created := []byte("2026-01-01T00:00:00.000000Z")
	for _, badProps := range []svn.Props{
		{
			"path":           []byte("/"),
			"token":          []byte("opaquelocktoken:root"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("trunk/a.txt"),
			"token":          []byte("opaquelocktoken:rel"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt/"),
			"token":          []byte("opaquelocktoken:slash"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:bad\ntoken"),
			"owner":          []byte("alice"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:ok"),
			"owner":          []byte("ali\x00ce"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
		{
			"path":           []byte("/trunk/a.txt"),
			"token":          []byte("opaquelocktoken:ok"),
			"owner":          []byte("alice"),
			"comment":        []byte("hi\x00there"),
			"is_dav_comment": []byte("0"),
			"creation_date":  created,
		},
	} {
		if _, pErr := parseLock(badProps); !errors.Is(pErr, svn.ErrFSCorrupt) {
			t.Fatalf("parseLock(%v) = %v, want ErrFSCorrupt", badProps["path"], pErr)
		}
	}

	// Corrupting an on-disk lock leaf surfaces ErrFSCorrupt on GetLock / GetLocks.
	bDigest := lockDigest("/trunk/b.txt")
	if err = writeLockFile(fsys.lockPath(bDigest), svn.Props{
		"path":           []byte("/trunk/b.txt"),
		"token":          []byte("opaquelocktoken:bad\rtoken"),
		"owner":          []byte("alice"),
		"is_dav_comment": []byte("0"),
		"creation_date":  created,
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, gErr := fsys.GetLock(ctx, "/trunk/b.txt"); !errors.Is(gErr, svn.ErrFSCorrupt) {
		t.Fatalf("GetLock(corrupt token) = %v, want ErrFSCorrupt", gErr)
	}
	_ = os.Remove(fsys.lockPath(bDigest))

	// 2. updateLockIndexBatch(!add) is a no-op when the digest is absent from an
	// existing parent index (does not rewrite the parent file) AND when the
	// parent index file does not exist on disk.
	trunkIndexPath := fsys.lockPath(lockDigest("/trunk"))
	past := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC)
	if err = os.Chtimes(trunkIndexPath, past, past); err != nil {
		t.Fatal(err)
	}
	if err = updateLockIndexBatch(trunkIndexPath, []string{bDigest}, false, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(trunkIndexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("unchanged parent index rewritten: mtime=%v, want %v", info.ModTime(), past)
	}
	if err = updateLockIndexBatch(fsys.lockPath(lockDigest("/absent-dir")), []string{bDigest}, false, 0o600); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkLockGetUnlockCycle(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		b.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		b.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/trunk"); err != nil {
		b.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/trunk/readme.txt"); err != nil {
		b.Fatal(err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, lErr := fsys.Lock(ctx, "/trunk/readme.txt", "opaquelocktoken:bench", "alice", "bench", time.Time{}, true); lErr != nil {
			b.Fatal(lErr)
		}
		if _, gErr := fsys.GetLock(ctx, "/trunk/readme.txt"); gErr != nil {
			b.Fatal(gErr)
		}
		if uErr := fsys.Unlock(ctx, "/trunk/readme.txt", "opaquelocktoken:bench", false); uErr != nil {
			b.Fatal(uErr)
		}
	}
}
