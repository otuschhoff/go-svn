package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitTargetsCanceledLogReleasesSecondary(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const url = "memory://cancel-log"
	repo := inmem.NewRepository(url, "cancel-log-uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"f": inmem.File([]byte("base"))})})
	session, err := repo.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	primary, err := Checkout(ctx, session, filepath.Join(t.TempDir(), "primary"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, primary)
	secondary, err := Checkout(ctx, session, filepath.Join(t.TempDir(), "secondary"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, secondary)
	if err = os.WriteFile(filepath.Join(secondary.wcRoot, "f"), []byte("changed"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("log canceled")
	_, err = primary.CommitTargets(ctx, session, []string{primary.wcRoot, secondary.wcRoot, secondary.wcRoot}, CommitOptions{
		Depth: svn.DepthInfinity,
		LogMessage: func() (string, error) {
			cancel()
			return "", stop
		},
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct callback error, got %v", err)
	}
	files, err := filepath.Glob(filepath.Join(secondary.wcRoot, ".svn", "tmp", "commit-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("staged files after cancellation: %v, %v", files, err)
	}
	lock, err := secondary.AcquireLock(t.Context(), secondary.wcRoot, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCommitTargetsRejectsUnrelatedPrelockedTargetLocks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const mainURL = "memory://main-repo"
	mainRepo := inmem.NewRepository(mainURL, "main-uuid")
	mainRepo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"trunk": inmem.Directory(map[string]*inmem.Node{"a": inmem.File([]byte("a1"))}),
		"other": inmem.Directory(map[string]*inmem.Node{"b": inmem.File([]byte("b1"))}),
	})})
	trunkSession, err := mainRepo.Open(mainURL + "/trunk")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, trunkSession)
	otherBranchSession, err := mainRepo.Open(mainURL + "/other")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, otherBranchSession)

	const foreignURL = "memory://foreign-repo"
	foreignRepo := inmem.NewRepository(foreignURL, "foreign-uuid")
	foreignRepo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"x": inmem.File([]byte("x1")),
	})})
	foreignSession, err := foreignRepo.Open(foreignURL)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, foreignSession)

	primary, err := Checkout(ctx, trunkSession, filepath.Join(t.TempDir(), "primary"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, primary)
	siblingBranch, err := Checkout(ctx, otherBranchSession, filepath.Join(t.TempDir(), "sibling-branch"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, siblingBranch)
	foreignWC, err := Checkout(ctx, foreignSession, filepath.Join(t.TempDir(), "foreign"), 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, foreignWC)

	if err = os.WriteFile(filepath.Join(siblingBranch.wcRoot, "b"), []byte("b2"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(foreignWC.wcRoot, "x"), []byte("x2"), workingFileMode); err != nil {
		t.Fatal(err)
	}

	// Both a foreign-repository WC and a same-repository non-ancestor branch WC
	// supplied through TargetLocks.LockRoot must be rejected with ErrWCNotWorkingCopy.
	for _, tc := range []struct {
		name string
		root string
	}{
		{name: "foreign_repository", root: foreignWC.wcRoot},
		{name: "non_ancestor_branch", root: siblingBranch.wcRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locks, lockErr := primary.LockCommitTargets(ctx, []string{primary.wcRoot})
			if lockErr != nil {
				t.Fatal(lockErr)
			}
			defer func() { _ = locks.Close(ctx) }()
			if _, lockErr = locks.LockRoot(ctx, tc.root, nil); lockErr != nil {
				t.Fatal(lockErr)
			}
			_, commitErr := primary.CommitTargets(ctx, trunkSession, []string{primary.wcRoot, tc.root}, CommitOptions{
				Depth:       svn.DepthInfinity,
				TargetLocks: locks,
			})
			if !errors.Is(commitErr, svn.ErrWCNotWorkingCopy) {
				t.Fatalf("CommitTargets(%s via TargetLocks) = %v, want ErrWCNotWorkingCopy", tc.name, commitErr)
			}
		})
	}
}
