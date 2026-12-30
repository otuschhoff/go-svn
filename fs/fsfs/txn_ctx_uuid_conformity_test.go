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

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnTier1UnwrappedCtxErrTxnCurrentBoundsAndUUIDv4Format(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() { _ = randomUUID() }); allocs > 1 {
		t.Fatalf("randomUUID() allocs = %v, want <= 1", allocs)
	}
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

	// openAtomicTempFile skips pre-existing .tmp-<seq> collisions cleanly.
	tmpDir := t.TempDir()
	nextSeq := strconv.FormatUint(txnHashTmpSeq.Load()+1, txnSequenceBase)
	if err := os.WriteFile(filepath.Join(tmpDir, ".tmp-"+nextSeq), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	staged, stagedName, err := openAtomicTempFile(tmpDir, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = staged.Close()
	_ = os.Remove(stagedName)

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
