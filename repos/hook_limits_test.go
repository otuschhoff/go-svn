package repos

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestHookNames(t *testing.T) {
	r := Repository{path: t.TempDir()}
	for _, name := range []string{"../outside", "custom", "pre-commit.exe", ""} {
		if _, err := r.RunHook(t.Context(), name, nil, nil); !errors.Is(err, svn.ErrReposBadArgs) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestHookEnvironmentValidationAndSorting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Directory passed as hooks-env is rejected as non-regular.
	r := (&Repository{path: dir}).WithHooksEnv(dir)
	if _, err := r.hookEnvironment(t.Context(), "pre-commit"); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("directory hooks-env err = %v, want ErrMalformedFile", err)
	}

	// Oversized line exceeding bufio.Scanner's token limit wraps ErrMalformedFile.
	longLine := filepath.Join(dir, "long-hooks-env")
	if err := os.WriteFile(longLine, []byte("[default]\nBIG="+strings.Repeat("a", 70<<10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Repository{path: dir}).WithHooksEnv(longLine).hookEnvironment(t.Context(), "pre-commit"); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("oversized line hooks-env err = %v, want ErrMalformedFile", err)
	}

	// Valid hooks-env entries are returned in deterministic sorted key order.
	valid := filepath.Join(dir, "valid-hooks-env")
	if err := os.WriteFile(valid, []byte("[default]\nZ_VAR = 3\nA_VAR = 1\nM_VAR = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := (&Repository{path: dir}).WithHooksEnv(valid).hookEnvironment(t.Context(), "pre-commit")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A_VAR=1", "M_VAR=2", "Z_VAR=3"}
	if !slices.Equal(env, want) {
		t.Fatalf("hookEnvironment = %v, want %v", env, want)
	}

	// withoutCancel tolerates nil context without panicking.
	var nilCtx context.Context
	if got := withoutCancel(nilCtx); got == nil {
		t.Fatal("withoutCancel(nil) returned nil")
	}
}

func TestNilRepositoryGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, repo := range []*Repository{nil, {}} {
		if err := repo.Close(); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if repo.Path() != "" || repo.URL() != "" || repo.Username() != "" {
			t.Fatalf("expected empty Path/URL/Username on %+v", repo)
		}
		if _, err := repo.UUID(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("UUID = %v", err)
		}
		if _, err := repo.Youngest(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Youngest = %v", err)
		}
		if _, err := repo.RevisionProps(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("RevisionProps = %v", err)
		}
		if err := repo.ChangeRevisionProp(ctx, 0, "k", []byte("v"), nil, true); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("ChangeRevisionProp = %v", err)
		}
		if _, err := repo.GetLock(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetLock = %v", err)
		}
		if _, err := repo.GetLocks(ctx, "/", svn.DepthInfinity); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetLocks = %v", err)
		}
		if _, _, err := repo.Root(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Root = %v", err)
		}
		if _, err := repo.ResolveRevision(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("ResolveRevision = %v", err)
		}
		if _, err := repo.MergeinfoChanges(ctx, 1, []string{"/"}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("MergeinfoChanges = %v", err)
		}
		if _, err := repo.GetDeletedRev(ctx, "/a", 0, 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetDeletedRev = %v", err)
		}
		if _, err := repo.BeginTxnForCommit(ctx, CommitOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("BeginTxnForCommit = %v", err)
		}
		if _, err := repo.OpenTxn(ctx, "0-0"); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("OpenTxn = %v", err)
		}
		if _, err := repo.GetCommitEditor(ctx, CommitOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetCommitEditor = %v", err)
		}
		if _, err := repo.CommitTxn(ctx, nil, CommitOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("CommitTxn = %v", err)
		}
		if _, err := repo.Lock(ctx, "/a", "", "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Lock = %v", err)
		}
		if err := repo.Unlock(ctx, "/a", "", true); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("Unlock = %v", err)
		}
	}
	var nilRepo *Repository
	if _, err := nilRepo.RunHook(ctx, "pre-commit", nil, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil RunHook = %v", err)
	}
}
