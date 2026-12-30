package fsfs

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type recreateTempAfterRenameIO struct {
	recreatedPath string
}

func (h *recreateTempAfterRenameIO) SyncFile(f *os.File) error {
	return syncFile(f)
}

func (h *recreateTempAfterRenameIO) Rename(oldpath, newpath string) error {
	if err := svnio.Rename(oldpath, newpath); err != nil {
		return err
	}
	h.recreatedPath = oldpath
	return os.WriteFile(oldpath, []byte("other-writer-staging"), 0o600)
}

func TestAtomicTempStagingCollisionFallbackAndPostRenamePreservation(t *testing.T) {
	var sample [16]byte
	if allocs := testing.AllocsPerRun(100, func() { _ = formatUUIDv4(sample) }); allocs > 1 {
		t.Fatalf("formatUUIDv4() allocs = %v, want <= 1", allocs)
	}
	// On Linux under -race, Go's tsan instrumentation of unix.GetRandom adds 1
	// heap escape for the [16]byte entropy buffer (2 allocs vs 1 in pure Go).
	if allocs := testing.AllocsPerRun(100, func() { _ = randomUUID() }); allocs > 2 {
		t.Fatalf("randomUUID() allocs = %v, want <= 2", allocs)
	}

	// 1. Single occupied .tmp-<seq> slot retries cleanly without touching stale file.
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "current")
	firstStale := filepath.Join(tmpDir, ".tmp-"+strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase))
	if err := os.WriteFile(firstStale, []byte("stale-single"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceFileAtomicWith(target, []byte("1\n"), 0o600, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(firstStale); err != nil || string(got) != "stale-single" { //nolint:gosec // test temp dir
		t.Fatalf("single stale file = (%q, %v), want preserved \"stale-single\"", got, err)
	}

	// 2. Exhausting maxTxnTempRetries falls back to randomUUID() without leaving staging files.
	nextSeq := txnHashTmpSeq.Load() + 1
	staleFiles := make([]string, 0, maxTxnTempRetries+1)
	staleFiles = append(staleFiles, firstStale)
	for i := range maxTxnTempRetries {
		stale := filepath.Join(tmpDir, ".tmp-"+strconv.FormatUint(nextSeq+uint64(i), txnSequenceBase))
		if err := os.WriteFile(stale, []byte("stale-batch"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleFiles = append(staleFiles, stale)
	}
	if err := replaceFileAtomicWith(target, []byte("2\n"), 0o600, nil); err != nil {
		t.Fatal(err)
	}
	for _, stale := range staleFiles[1:] {
		if got, err := os.ReadFile(stale); err != nil || string(got) != "stale-batch" { //nolint:gosec // test temp dir
			t.Fatalf("stale file %s = (%q, %v), want preserved \"stale-batch\"", stale, got, err)
		}
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1+len(staleFiles) {
		t.Fatalf("entries count = %d, want %d (no leaked staging file)", len(entries), 1+len(staleFiles))
	}

	// 3. Another process recreating the same .tmp-<seq> pathname immediately after
	// rename must NOT have its staging file unlinked by deferred cleanup.
	raceDir := t.TempDir()
	hook := &recreateTempAfterRenameIO{}
	if err = replaceFileAtomicWith(filepath.Join(raceDir, "txn-current"), []byte("a\n"), 0o600, hook); err != nil {
		t.Fatal(err)
	}
	if got, rErr := os.ReadFile(hook.recreatedPath); rErr != nil || string(got) != "other-writer-staging" {
		t.Fatalf("recreated staging file %s = (%q, %v), want preserved \"other-writer-staging\"", hook.recreatedPath, got, rErr)
	}
}

func TestTxnTier1UnwrappedCtxErrTxnCurrentBoundsAndUUIDv4Format(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. randomUUID produces RFC 4122 v4 lowercase UUIDs (xxxxxxxx-xxxx-4xxx-[89ab]xxx-xxxxxxxxxxxx).
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := make(map[string]struct{}, 32)
	for range 32 {
		u := randomUUID()
		if !uuidV4.MatchString(u) {
			t.Fatalf("randomUUID() = %q, invalid RFC 4122 v4 format", u)
		}
		if _, dup := seen[u]; dup {
			t.Fatalf("duplicate randomUUID() %q", u)
		}
		seen[u] = struct{}{}
	}

	// 2. BeginTxn, Transaction.Root, Transaction.Properties, and legacy createDirectory
	// pass context.Canceled / context.DeadlineExceeded through unwrapped (Tier 1).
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
	t.Cleanup(func() { _ = tx.Abort(ctx) })

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, bErr := fsys.BeginTxn(canceledCtx, 0); bErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("BeginTxn(canceled) = %v, want exact context.Canceled", bErr)
	}
	if _, rErr := tx.Root(canceledCtx); rErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Txn.Root(canceled) = %v, want exact context.Canceled", rErr)
	}
	if _, pErr := tx.Properties(canceledCtx); pErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("Txn.Properties(canceled) = %v, want exact context.Canceled", pErr)
	}

	// Legacy format-1 createDirectory also returns exact context.Canceled.
	f1Dir := filepath.Join(t.TempDir(), "repo-f1")
	f1, err := Create(ctx, f1Dir, CreateOptions{Format: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f1) })
	rawLegacy := &Transaction{filesystem: f1, base: 0}
	if cErr := rawLegacy.createDirectory(canceledCtx); cErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("createDirectory(canceled) = %v, want exact context.Canceled", cErr)
	}

	// 3. db/txn-current rejects +-prefixed, uppercase, NUL, multi-token, and MaxInt64 values.
	txnCurrentPath := filepath.Join(dir, "db", "txn-current")
	maxB36 := strconv.FormatInt(math.MaxInt64, txnSequenceBase)
	for _, badSeq := range []string{
		"",
		"+1\n",
		"1A\n",
		"1\x00\n",
		"1 2\n",
		maxB36 + "\n",
	} {
		if wErr := os.WriteFile(txnCurrentPath, []byte(badSeq), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, seqErr := fsys.BeginTxn(ctx, 0); !errors.Is(seqErr, svn.ErrFSCorrupt) {
			t.Fatalf("BeginTxn(txn-current=%q) = %v, want ErrFSCorrupt", badSeq, seqErr)
		}
	}
}
