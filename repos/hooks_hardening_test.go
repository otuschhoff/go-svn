package repos

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

type typedNilHookCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilHookCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilHookCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilHookCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilHookCtx) Value(key any) any           { return c.parent.Value(key) }

func TestHooksTypedNilCtxCanceledCtxNULAndCoalescedCache(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	var typedNilCtx *typedNilHookCtx

	// withoutCancel and postHookContext tolerate both nil and typed-nil contexts.
	postCtx, cancel := postHookContext(typedNilCtx)
	cancel()
	if postCtx == nil {
		t.Fatal("postHookContext(typedNilCtx) returned nil")
	}

	dir := t.TempDir()
	r := &Repository{path: dir}
	if _, err := r.RunHook(nilCtx, hookNameStartCommit, []string{"ok"}, nil); err != nil {
		t.Fatalf("RunHook(nilCtx, missing optional hook) = %v, want nil", err)
	}
	if _, err := r.RunHook(typedNilCtx, hookNameStartCommit, []string{"ok"}, nil); err != nil {
		t.Fatalf("RunHook(typedNilCtx, missing optional hook) = %v, want nil", err)
	}

	// Canceled context short-circuits RunHook before hookRunner or disk I/O.
	canceled, cancelRun := context.WithCancel(t.Context())
	cancelRun()
	runnerCalled := false
	withRunner := r.WithHookRunner(func(context.Context, string, []string, []byte) (string, error) {
		runnerCalled = true
		return "", nil
	})
	if _, err := withRunner.RunHook(canceled, hookNameStartCommit, nil, nil); !errors.Is(err, context.Canceled) || runnerCalled {
		t.Fatalf("RunHook(canceled) = %v (called=%t), want context.Canceled and called=false", err, runnerCalled)
	}

	// hooks-env rejects NUL bytes, ignores empty keys ("  = val"), returns defensive copies,
	// and invalidates immediately when file content changes.
	envFile := filepath.Join(dir, "hooks-env")
	if err := os.WriteFile(envFile, []byte("[default]\nBAD=val\x00ue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WithHooksEnv(envFile).hookEnvironment(t.Context(), hookNamePreCommit); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("hooks-env NUL = %v, want ErrMalformedFile", err)
	}

	origContent := "[default]\n  = ignored\nSHARED = v1\n[pre-lock]\nLOCK_ONLY = yes\n"
	if err := os.WriteFile(envFile, []byte(origContent), 0o600); err != nil {
		t.Fatal(err)
	}
	origInfo, statErr := os.Stat(envFile)
	if statErr != nil {
		t.Fatal(statErr)
	}
	envRepo := r.WithHooksEnv(envFile)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			gotLock, err := envRepo.hookEnvironment(t.Context(), hookNamePreLock)
			if err != nil || !slices.Equal(gotLock, []string{"LOCK_ONLY=yes"}) {
				t.Errorf("pre-lock env = (%v, %v)", gotLock, err)
				return
			}
			// Mutate caller slice to verify cached slice isolation.
			gotLock[0] = "MUTATED=1"
			gotDefault, err := envRepo.hookEnvironment(t.Context(), hookNamePreCommit)
			if err != nil || !slices.Equal(gotDefault, []string{"SHARED=v1"}) {
				t.Errorf("pre-commit env = (%v, %v)", gotDefault, err)
			}
		})
	}
	wg.Wait()

	// Rewrite with identical byte length and restore exact nanosecond mtime so
	// only content-hash (SHA-256) invalidation can detect the update.
	updatedContent := strings.Replace(origContent, "SHARED = v1", "SHARED = v2", 1)
	if len(updatedContent) != len(origContent) {
		t.Fatalf("test fixture length mismatch: %d vs %d", len(updatedContent), len(origContent))
	}
	if err := os.WriteFile(envFile, []byte(updatedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(envFile, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	afterInfo, afterErr := os.Stat(envFile)
	if afterErr != nil {
		t.Fatal(afterErr)
	}
	if !afterInfo.ModTime().Equal(origInfo.ModTime()) || afterInfo.Size() != origInfo.Size() {
		t.Fatalf("failed to preserve mtime/size: got (%v, %d), want (%v, %d)", afterInfo.ModTime(), afterInfo.Size(), origInfo.ModTime(), origInfo.Size())
	}
	updated, err := envRepo.hookEnvironment(t.Context(), hookNamePreCommit)
	if err != nil || !slices.Equal(updated, []string{"SHARED=v2"}) {
		t.Fatalf("updated hooks-env = (%v, %v), want [SHARED=v2]", updated, err)
	}

	// readHooksEnvBytes honors both pre-read and mid-read chunk cancellation
	// directly with unwrapped context.Canceled (Tier 1).
	if _, err := readHooksEnvBytes(canceled, strings.NewReader("KEY=1\n"), 6); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readHooksEnvBytes(pre-canceled) = %v (%T), want exact context.Canceled", err, err)
	}
	midCtx, midCancel := context.WithCancel(t.Context())
	defer midCancel()
	midData := strings.Repeat("K=V\n", 16384)
	if _, err := readHooksEnvBytes(midCtx, &cancelHooksReader{data: midData, cancel: midCancel}, int64(len(midData))); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readHooksEnvBytes(mid-canceled) = %v (%T), want exact context.Canceled", err, err)
	}
}

type cancelHooksReader struct {
	data   string
	offset int
	cancel context.CancelFunc
}

func (r *cancelHooksReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	return n, nil
}
