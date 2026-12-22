package repos_test

import (
	"context"
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestDirentTimePreservesHistoryAuthzError(t *testing.T) {
	ctx := t.Context()
	failure := errors.New("history authorization failed")
	repo := historyRepo(t).WithHistoryAuthz(func(context.Context, string) (bool, error) {
		return false, failure
	})
	defer func() { mustHistory(t, repo.Close()) }()
	root, _, err := repo.Root(ctx, 3)
	mustHistory(t, err)
	_, err = repo.Dirent(ctx, root, "/old/f", svn.DirentTime)
	if err != failure { //nolint:errorlint // A wrapped error would break callback sentinel identity.
		t.Fatalf("Dirent error = %v, want original authorization error", err)
	}
}
