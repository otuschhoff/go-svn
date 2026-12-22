package repos

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestLockManyCallbackError(t *testing.T) {
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = commitHookFile(repo, nil); err != nil {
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
