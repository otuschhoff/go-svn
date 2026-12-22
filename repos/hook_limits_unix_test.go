//go:build unix

package repos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestHookOutput(t *testing.T) {
	repo, err := Create(t.Context(), filepath.Join(t.TempDir(), "r"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeHook(t, repo.path, "pre-lock", "#!/bin/sh\n/bin/dd if=/dev/zero bs=1048576 count=17 2>/dev/null\n")
	if _, err = repo.RunHook(t.Context(), "pre-lock", nil, nil); !errors.Is(err, svn.ErrReposHookFailure) {
		t.Errorf("oversized token: %v", err)
	}
	writeHook(t, repo.path, "pre-commit", "#!/bin/sh\necho reason >&2\n/bin/dd if=/dev/zero bs=1048576 count=17 1>&2 2>/dev/null\nexit 1\n")
	if _, err = repo.RunHook(t.Context(), "pre-commit", nil, nil); err == nil || !strings.Contains(err.Error(), "reason") || len(err.Error()) > 17<<20 {
		t.Fatal("missing or unbounded stderr")
	}
}

func TestPostCommitInheritedStderr(t *testing.T) {
	repo, err := Create(t.Context(), filepath.Join(t.TempDir(), "r"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeHook(t, repo.path, "post-commit", `#!/bin/sh
/bin/sleep 30 >&2 &
echo $! > "$1"
echo reason >&2
exit "$2"
`)
	for _, code := range []string{"0", "1"} {
		t.Run("exit"+code, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			start := time.Now()
			_, err := repo.RunHook(t.Context(), "post-commit", []string{pidFile, code}, nil)
			elapsed := time.Since(start)
			if data, readErr := os.ReadFile(pidFile); readErr == nil { //nolint:gosec // PID file written by the test hook in t.TempDir()
				if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 0 {
					proc, _ := os.FindProcess(pid)
					_ = proc.Kill()
				}
			}
			if elapsed > 5*time.Second {
				t.Errorf("waited %v for inherited stderr", elapsed)
			}
			if code == "0" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, svn.ErrReposHookFailure) || !strings.Contains(err.Error(), "post-commit hook failed (exit code 1) with output:\nreason") {
				t.Fatalf("unexpected failure: %v", err)
			}
		})
	}
}

func TestHookCancellation(t *testing.T) {
	repo, err := Create(t.Context(), filepath.Join(t.TempDir(), "r"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeHook(t, repo.path, "pre-commit", "#!/bin/sh\n/bin/sleep 4 &\necho ready > \"$1\"\nwait\n")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := filepath.Join(repo.path, "ready")
	done := make(chan error, 1)
	go func() { _, err := repo.RunHook(ctx, "pre-commit", []string{ready}, nil); done <- err }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("hook not ready")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	var hookErr error
	select {
	case hookErr = <-done:
	case <-time.After(2 * time.Second):
		t.Error("descendant held pipes open")
		hookErr = <-done
	}
	if hookErr == nil {
		t.Fatal("cancel succeeded")
	}
}
