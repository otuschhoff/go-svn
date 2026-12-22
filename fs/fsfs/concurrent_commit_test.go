package fsfs

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func concurrentRepo(t *testing.T) *FS {
	t.Helper()
	filesystem, err := Create(t.Context(), filepath.Join(t.TempDir(), "repository"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return filesystem
}

func runConcurrent(n int, worker func(int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { <-start; worker(i) })
	}
	close(start)
	wg.Wait()
}

func TestConcurrentInProcessCommits(t *testing.T) {
	t.Run("shared-handle", func(t *testing.T) { concurrentCommits(t, false) })
	t.Run("separate-handles", func(t *testing.T) { concurrentCommits(t, true) })
}

func concurrentCommits(t *testing.T, separate bool) {
	const workers, iterations = 8, 10
	ctx := t.Context()
	shared := concurrentRepo(t)
	var revisions [workers * iterations]svn.Revnum
	runConcurrent(workers, func(g int) {
		filesystem := shared
		var err error
		if separate {
			filesystem, err = Open(ctx, shared.Path())
			if err != nil {
				t.Error(err)
				return
			}
		}
		var base svn.Revnum
		for i := range iterations {
			index := g*iterations + i
			path := fmt.Sprintf("/file%d", index)
			txn, err := filesystem.BeginTxn(ctx, base)
			if err != nil {
				t.Error(err)
				return
			}
			root, err := txn.Root(ctx)
			if err == nil {
				err = root.MakeFile(ctx, path)
			}
			if err == nil {
				err = root.ApplyText(ctx, path, strings.NewReader(path))
			}
			if err == nil {
				base, err = txn.Commit(ctx, nil, false)
				revisions[index] = base
			}
			if err != nil {
				t.Errorf("%s: %v", path, err)
				return
			}
		}
	})
	if binary, err := exec.LookPath("svnadmin"); err == nil {
		out, err := testutil.SVNCommand(ctx, binary, "verify", "-q", shared.Path()).CombinedOutput()
		if err != nil {
			t.Errorf("svnadmin verify: %v\n%s", err, out)
		}
	}
	youngest, err := shared.YoungestRevision(ctx)
	if err != nil || youngest != workers*iterations {
		t.Errorf("youngest = %d, %v; want %d", youngest, err, len(revisions))
	}
	head, err := shared.RevisionRoot(ctx, youngest)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(revisions[:])
	for i, rev := range revisions {
		if rev != svn.Revnum(i+1) {
			t.Errorf("sorted revisions: got r%d, want r%d", rev, i+1)
		}
		path := fmt.Sprintf("/file%d", i)
		var got strings.Builder
		if err := head.FileContents(ctx, path, &got); err != nil || got.String() != path {
			t.Errorf("%s at HEAD: got %q, %v", path, got.String(), err)
		}
	}
	for rev := svn.Revnum(0); rev <= youngest; rev++ {
		root, err := shared.RevisionRoot(ctx, rev)
		if err == nil {
			_, err = root.PathsChanged(ctx)
		}
		if err != nil {
			t.Errorf("r%d: %v", rev, err)
		}
	}
}

func TestConcurrentBeginTxnNamesAreUnique(t *testing.T) {
	filesystem := concurrentRepo(t)
	var names sync.Map
	runConcurrent(32, func(int) {
		txn, err := filesystem.BeginTxn(t.Context(), 0)
		if err != nil {
			t.Error(err)
		} else if _, duplicate := names.LoadOrStore(txn.Name(), true); duplicate {
			t.Errorf("duplicate transaction %s", txn.Name())
		}
	})
}

func TestWriteLockWaitHonoursContext(t *testing.T) {
	filesystem := concurrentRepo(t)
	err := filesystem.withDBLock(t.Context(), "write-lock", func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- filesystem.withDBLock(ctx, "write-lock", func() error { return nil }) }()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Second):
			return fmt.Errorf("waiting writer ignored deadline")
		}
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting writer returned %v, want deadline exceeded", err)
	}
}
