package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

	// hooks-env rejects NUL bytes, ignores column-0 empty keys ("= val"), returns defensive copies,
	// and invalidates immediately when file content changes.
	envFile := filepath.Join(dir, "hooks-env")
	if err := os.WriteFile(envFile, []byte("[default]\nBAD=val\x00ue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WithHooksEnv(envFile).hookEnvironment(t.Context(), hookNamePreCommit); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("hooks-env NUL = %v, want ErrMalformedFile", err)
	}

	origContent := "[default]\n= ignored\nSHARED = v1\n[pre-lock]\nLOCK_ONLY = yes\n"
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
	if _, err = readHooksEnvBytes(canceled, strings.NewReader("KEY=1\n"), 6); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readHooksEnvBytes(pre-canceled) = %v (%T), want exact context.Canceled", err, err)
	}
	midCtx, midCancel := context.WithCancel(t.Context())
	defer midCancel()
	midData := strings.Repeat("K=V\n", 16384)
	if _, err = readHooksEnvBytes(midCtx, &cancelHooksReader{data: midData, cancel: midCancel}, int64(len(midData))); err != context.Canceled { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 unwrapped pass-through
		t.Fatalf("readHooksEnvBytes(mid-canceled) = %v (%T), want exact context.Canceled", err, err)
	}

	// Indented continuation lines join with a single space — including indented #/;
	// lines and \v/\f ASCII whitespace (matching Apache config_file.c svn_ctype_isspace) —
	// while blank lines terminate continuations and malformed headers, orphan options,
	// and separatorless lines fail with ErrMalformedFile (E200002).
	contDoc, err := parseHooksEnvDocument([]byte(hooksEnvUTF8BOM + "[default]\n= ignored\n  = also ignored\n  plain continuation\nMULTI = first\n  #second\n\t;third\n\vfourth\n\ffifth\n\n# real comment\n"))
	if err != nil || !slices.Equal(contDoc.sections["default"], []string{"MULTI=first #second ;third fourth fifth"}) {
		t.Fatalf("parseHooksEnvDocument(BOM + continuation) = (%+v, %v)", contDoc, err)
	}
	// Many continuation lines scale linearly rather than quadratically.
	const contLines = 20000
	var largeCont bytes.Buffer
	largeCont.WriteString("[default]\nBIG=start\n")
	for range contLines {
		largeCont.WriteString("  x\n")
	}
	largeDoc, err := parseHooksEnvDocument(largeCont.Bytes())
	if err != nil || len(largeDoc.sections["default"]) != 1 || len(largeDoc.sections["default"][0]) != len("BIG=start")+contLines*2 {
		t.Fatalf("parseHooksEnvDocument(large continuations) = (%v, err=%v)", len(largeDoc.sections["default"]), err)
	}
	for _, malformed := range []string{
		"ORPHAN = 1\n[default]\nA = 2\n",
		"  indented_before_section\n[default]\nA = 2\n",
		"  [default]\nA = 1\n",
		"[default]\n  B = 2\n",
		"[default]\nA = 1\n\n  B = 2\n",
		"[default]\nA = 1\n\n  # indented comment\n",
		"[default]\nA = 1\n\n  indented_after_blank\n",
		"[default]\n= ignored\n\n  orphaned_after_empty_key\n",
		"[unclosed\nA = 1\n",
		"[]\nA = 1\n",
		"[default]\nNO_SEPARATOR_HERE\n",
	} {
		if _, err = parseHooksEnvDocument([]byte(malformed)); !errors.Is(err, svn.ErrMalformedFile) {
			t.Fatalf("parseHooksEnvDocument(%q) = %v, want ErrMalformedFile", malformed, err)
		}
	}

	// Lines up to bufio.MaxScanTokenSize - 1 bytes (65535B) and > 16 variables in
	// one section parse cleanly without Scanner buffer/per-line string allocations.
	longComment := "# " + strings.Repeat("c", 32_000) + "\r\n"
	longVal := strings.Repeat("x", 32_000)
	var bigEnv strings.Builder
	bigEnv.WriteString(hooksEnvUTF8BOM)
	bigEnv.WriteString(longComment)
	bigEnv.WriteString("[default]\r\nBIG = ")
	bigEnv.WriteString(longVal)
	bigEnv.WriteString("\r\n")
	for i := range 20 {
		bigEnv.WriteString("VAR_")
		bigEnv.WriteByte(byte('A' + i))
		bigEnv.WriteString(" = ok\r\n")
	}
	parsedBig, err := parseHooksEnvDocument([]byte(bigEnv.String()))
	if err != nil {
		t.Fatalf("parseHooksEnvDocument(32KiB CRLF lines + >16 vars): %v", err)
	}
	if !slices.Contains(parsedBig.sections["default"], "BIG="+longVal) || len(parsedBig.sections["default"]) != 21 {
		t.Fatalf("unexpected parsed hooks-env entries (count=%d)", len(parsedBig.sections["default"]))
	}

	// Exact bufio.Scanner boundary parity: raw line lengths (bytes before '\n',
	// including any '\r') of MaxScanTokenSize-1 are accepted and MaxScanTokenSize
	// are rejected with both ErrMalformedFile and bufio.ErrTooLong across LF,
	// CRLF, and unterminated final lines.
	const keyPrefix = "K="
	for _, tc := range []struct {
		name     string
		suffix   string
		crLen    int
		wantPass bool
	}{
		{"lf_max_minus_1", "\n", 0, true},
		{"lf_max", "\n", 0, false},
		{"crlf_max_minus_1", "\r\n", 1, true},
		{"crlf_max", "\r\n", 1, false},
		{"eof_max_minus_1", "", 0, true},
		{"eof_max", "", 0, false},
	} {
		rawLen := bufio.MaxScanTokenSize - 1
		if !tc.wantPass {
			rawLen = bufio.MaxScanTokenSize
		}
		valLen := rawLen - len(keyPrefix) - tc.crLen
		val := strings.Repeat("v", valLen)
		input := "[default]\n" + keyPrefix + val + tc.suffix
		doc, parseErr := parseHooksEnvDocument([]byte(input))
		if tc.wantPass {
			if parseErr != nil || !slices.Equal(doc.sections["default"], []string{keyPrefix + val}) {
				t.Fatalf("parseHooksEnvDocument(%s, rawLen=%d) = (%v, %v), want exact value", tc.name, rawLen, doc, parseErr)
			}
			continue
		}
		if !errors.Is(parseErr, svn.ErrMalformedFile) || !errors.Is(parseErr, bufio.ErrTooLong) {
			t.Fatalf("parseHooksEnvDocument(%s, rawLen=%d) = %v, want ErrMalformedFile wrapping bufio.ErrTooLong", tc.name, rawLen, parseErr)
		}
	}

	// Cross-check malformed hooks-env rejection against Apache svn CLI (E200002).
	if runtime.GOOS == "windows" {
		return
	}
	svnBin, lookErr := exec.LookPath("svn")
	if lookErr != nil {
		return
	}
	cliRepo, err := Create(t.Context(), filepath.Join(t.TempDir(), "cli-hooks"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cliRepo.Close() })
	malformedEnv := filepath.Join(cliRepo.Path(), "conf", "hooks-env")
	if err = os.WriteFile(malformedEnv, []byte("ORPHAN = 1\n[default]\nA = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hookScript := filepath.Join(cliRepo.Path(), "hooks", "start-commit")
	if err = os.WriteFile(hookScript, []byte("#!/bin/sh\nexit 0\n"), 0o750); err != nil {
		t.Fatal(err)
	}
	out, runErr := exec.CommandContext(t.Context(), svnBin, "mkdir", "-m", "t", cliRepo.URL()+"/check-env").CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
	if runErr == nil || !bytes.Contains(out, []byte("E200002")) {
		t.Fatalf("Apache svn mkdir with malformed hooks-env = (%v, %s), want E200002", runErr, out)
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
