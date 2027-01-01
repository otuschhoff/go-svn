package fsfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilOpenCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilOpenCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilOpenCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilOpenCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilOpenCtx) Value(key any) any           { return c.parent.Value(key) }

func TestReadCacheCanceledLeaderCoalescesWaiters(t *testing.T) {
	t.Parallel()
	var cache readCache[string, string]
	cache.budget = 64 << 10

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	const waiterCount = 24
	var loads atomic.Int32

	loadFn := func(ctx context.Context) (string, int, error) {
		n := loads.Add(1)
		if n == 1 {
			close(leaderEntered)
			<-releaseLeader
			return "", 0, ctx.Err()
		}
		// Hold the replacement leader briefly so all surviving waiters join its flight.
		time.Sleep(15 * time.Millisecond)
		return "coalesced-value", 64, nil
	}

	var leaderErr error
	var leaderWG sync.WaitGroup
	leaderWG.Go(func() {
		_, leaderErr = cache.getOrLoad(leaderCtx, "k", loadFn)
	})

	<-leaderEntered

	var waitersWG sync.WaitGroup
	waiterErrs := make([]error, waiterCount)
	waiterVals := make([]string, waiterCount)
	for i := range waiterCount {
		waitersWG.Go(func() {
			waiterVals[i], waiterErrs[i] = cache.getOrLoad(t.Context(), "k", loadFn)
		})
	}
	// Give waiters a moment to park on the first leader's inflight call before canceling it.
	time.Sleep(15 * time.Millisecond)
	cancelLeader()
	close(releaseLeader)

	leaderWG.Wait()
	waitersWG.Wait()

	if leaderErr != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("canceled leader err = %v, want exact context.Canceled", leaderErr)
	}
	for i := range waiterCount {
		if waiterErrs[i] != nil || waiterVals[i] != "coalesced-value" {
			t.Fatalf("waiter %d = (%q, %v), want (\"coalesced-value\", nil)", i, waiterVals[i], waiterErrs[i])
		}
	}
	// Initial canceled leader (1) + single coalesced retry leader (1) = 2 total loads, never 25.
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads = %d, want 2 (1 canceled leader + 1 coalesced replacement leader)", got)
	}
}

func TestOpenTypedNilCtxUUIDNULFormatCRLFAndCompressionWhitespace(t *testing.T) {
	t.Parallel()
	var typedNil *typedNilOpenCtx
	var typedNilCtx context.Context = typedNil

	dir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(typedNilCtx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(typed-nil ctx) = %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	if _, err = f.UUID(typedNilCtx); err != nil {
		t.Fatalf("UUID(typed-nil ctx) = %v", err)
	}
	if _, err = f.YoungestRevision(typedNilCtx); err != nil {
		t.Fatalf("YoungestRevision(typed-nil ctx) = %v", err)
	}
	if err = f.SetUUID(typedNilCtx, "33333333-4444-5555-6666-777777777777"); err != nil {
		t.Fatalf("SetUUID(typed-nil ctx) = %v", err)
	}

	// NUL and ASCII control bytes in SetUUID or repositoryPath are rejected cleanly.
	for _, bad := range []string{"uuid\x00evil", "uuid\x01ctrl", "uuid\x7fdel"} {
		if setErr := f.SetUUID(t.Context(), bad); !errors.Is(setErr, svn.ErrIncorrectParams) {
			t.Fatalf("SetUUID(%q) = %v, want ErrIncorrectParams", bad, setErr)
		}
	}
	if _, createErr := Create(t.Context(), "bad\x00repo", CreateOptions{}); !errors.Is(createErr, svn.ErrIncorrectParams) {
		t.Fatalf("Create(NUL path) = %v, want ErrIncorrectParams", createErr)
	}
	if _, openErr := Open(t.Context(), "bad\x00repo"); !errors.Is(openErr, svn.ErrFSPathSyntax) {
		t.Fatalf("Open(NUL path) = %v, want ErrFSPathSyntax", openErr)
	}

	// Whitespace-only compression-level in fsfs.conf does not falsely conflict with compression = lz4.
	confPath := filepath.Join(dir, "db", "fsfs.conf")
	if err = os.WriteFile(confPath, []byte("[deltification]\ncompression = lz4\ncompression-level =   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(confPath, 8)
	if err != nil || cfg.Compression != CompressionLZ4 {
		t.Fatalf("readConfig(whitespace compression-level) = (%+v, %v), want CompressionLZ4", cfg, err)
	}

	// NUL byte inside db/uuid is rejected as ErrFSCorrupt on Open.
	corruptDir := filepath.Join(t.TempDir(), "corrupt-uuid")
	cf, err := Create(t.Context(), corruptDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, cf)
	if err = os.WriteFile(filepath.Join(corruptDir, "db", "uuid"), []byte("11111111-2222-3333-4444-555555555555\x00bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(t.Context(), corruptDir); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("Open(NUL db/uuid) = %v, want ErrFSCorrupt", err)
	}

	// parseFormat stops reading options at the first empty line, rejects CRLF
	// and empty input, and allocates zero heap objects (fs_fs.c:502-528).
	fmtParsed, err := parseFormat([]byte("8\nlayout sharded 1000\naddressing logical\n\n   \n"))
	if err != nil || fmtParsed.Number != 8 || fmtParsed.ShardSize != 1000 || fmtParsed.Addressing != AddressingLogical {
		t.Fatalf("parseFormat(LF + empty terminator) = (%+v, %v)", fmtParsed, err)
	}
	if _, err = parseFormat([]byte("8\r\nlayout sharded 1000\r\n")); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("parseFormat(CRLF) = %v, want ErrFSUnsupportedFormat", err)
	}
	if _, err = parseFormat(nil); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("parseFormat(nil) = %v, want ErrFSUnsupportedFormat", err)
	}

	// Legacy format 1 readCurrent handles CRLF and 0-alloc parseUintBytes.
	legacyDir := filepath.Join(t.TempDir(), "legacy-f1")
	lf, err := Create(t.Context(), legacyDir, CreateOptions{Format: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, lf) })
	if err = os.WriteFile(filepath.Join(legacyDir, "db", "current"), []byte("7 1z 2a\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rev, nodeSeq, copySeq, err := lf.readCurrent(t.Context())
	if err != nil || rev != 7 || nodeSeq != 71 || copySeq != 82 {
		t.Fatalf("readCurrent(CRLF legacy) = (%d, %d, %d, %v), want (7, 71, 82, nil)", rev, nodeSeq, copySeq, err)
	}
}
