package repos

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestLockManyCallbackError(t *testing.T) {
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = commitHookFile(ctx, repo, nil); err != nil {
		t.Fatal(err)
	}
	repo = repo.WithHookRunner(func(_ context.Context, name string, args []string, stdin []byte) (string, error) {
		if name == "pre-lock" && args[1] == "/denied" {
			return "", svn.ErrAuthzUnwritable
		}
		if name == "post-lock" {
			if string(stdin) != "/file\n" {
				t.Errorf("post-lock paths = %q", stdin)
			}
			return "", svn.ErrReposHookFailure
		}
		return "", nil
	})
	callbackErr := errors.New("stop reporting")
	targets := map[string]svn.Revnum{"denied": 1, "file": 1}
	err = repo.LockMany(ctx, "", targets, "alice", "", false, func(name string, _ *svn.Lock, lockErr error) error {
		if name != "denied" || !errors.Is(lockErr, svn.ErrAuthzUnwritable) {
			t.Errorf("unexpected callback: %s: %v", name, lockErr)
		}
		return callbackErr
	})
	if !errors.Is(err, callbackErr) || !errors.Is(err, svn.ErrReposPostLockHookFailed) {
		t.Fatalf("expected callback and post-lock errors, got %v", err)
	}
}

func TestLockManyRejectsInvalidBaseOnEmptyTargets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err = repo.LockMany(ctx, "../escape", nil, "alice", "", false, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("LockMany invalid base = %v, want ErrFSPathSyntax", err)
	}
	if err = repo.UnlockMany(ctx, "../escape", nil, true, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("UnlockMany invalid base = %v, want ErrFSPathSyntax", err)
	}

	// r0 mergeinfoChanges must return empty without resolving HEAD as r-1.
	root0, _, err := repo.Root(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.mergeinfoChanges(ctx, root0, nil, []string{"/"})
	if err != nil || len(got) != 0 {
		t.Fatalf("r0 mergeinfoChanges = (%v, %v), want empty nil", got, err)
	}

	// > 16 targets in LockMany/UnlockMany exercise heap-fallback key sorting and sorted post-lock stdin.
	txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var wantStdinBuilder strings.Builder
	revs := make(map[string]svn.Revnum, 18)
	for i := range 18 {
		name := string([]byte{'f', '_', byte('a' + i)})
		if err = root.MakeFile(ctx, "/"+name); err != nil {
			t.Fatal(err)
		}
		revs[name] = 1
		wantStdinBuilder.WriteByte('/')
		wantStdinBuilder.WriteString(name)
		wantStdinBuilder.WriteByte('\n')
	}
	wantStdin := wantStdinBuilder.String()
	if _, err = repo.CommitTxn(ctx, txn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	var postLockStdin, postUnlockStdin string
	hooked := repo.WithHookRunner(func(_ context.Context, name string, _ []string, stdin []byte) (string, error) {
		switch name {
		case "post-lock":
			postLockStdin = string(stdin)
		case "post-unlock":
			postUnlockStdin = string(stdin)
		}
		return "", nil
	})
	tokens := make(map[string]string, 18)
	if err = hooked.LockMany(ctx, "/", revs, "alice", "batch", false, func(name string, l *svn.Lock, lockErr error) error {
		if lockErr != nil || l == nil {
			t.Fatalf("LockMany(%s) = (%v, %v)", name, l, lockErr)
		}
		tokens[name] = l.Token
		return nil
	}); err != nil {
		t.Fatalf("LockMany(18 files): %v", err)
	}
	if len(tokens) != 18 || postLockStdin != wantStdin {
		t.Fatalf("LockMany(18 files) tokens=%d postLockStdin=%q, want %q", len(tokens), postLockStdin, wantStdin)
	}
	if err = hooked.UnlockMany(ctx, "/", tokens, false, nil); err != nil {
		t.Fatalf("UnlockMany(18 files): %v", err)
	}
	if postUnlockStdin != wantStdin {
		t.Fatalf("UnlockMany(18 files) postUnlockStdin=%q, want %q", postUnlockStdin, wantStdin)
	}
}
