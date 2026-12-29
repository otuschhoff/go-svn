package server

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

// TestRepoPoolSingleShardCapacityEvictionAndActiveLeases deterministically
// overflows one shard (> maxPooledReposPerSlot repositories hashing to the same
// shard) with revision reads that populate open revision file descriptors, and
// verifies:
//  1. Shard occupancy stays bounded at maxPooledReposPerSlot.
//  2. Idle evicted repositories are closed and reopened as fresh handles.
//  3. Active leases evicted from the shard continue serving revision reads
//     cleanly until released, then close cleanly on release.
func TestRepoPoolSingleShardCapacityEvictionAndActiveLeases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows closes repository handles on release instead of pooling")
	}
	ctx := t.Context()
	root := t.TempDir()
	cache := fsfs.NewCache(fsfs.DefaultCacheConfig())

	// Pick maxPooledReposPerSlot + 2 paths that deterministically hash to the
	// exact same shard so capacity eviction is guaranteed.
	need := maxPooledReposPerSlot + 2
	var targetShard *repoPoolShard
	dirs := make([]string, 0, need)
	for i := 0; len(dirs) < need; i++ {
		cand := filepath.Join(root, fmt.Sprintf("shard-repo-%04d", i))
		absCand, err := filepath.Abs(cand)
		if err != nil {
			t.Fatal(err)
		}
		sh := shardForPath(absCand)
		if targetShard == nil {
			targetShard = sh
		}
		if sh != targetShard {
			continue
		}
		created, err := repos.Create(ctx, absCand, repos.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		txn, err := created.BeginTxnForCommit(ctx, repos.CommitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r1, err := txn.Root(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = r1.MakeFile(ctx, "/hello.txt"); err != nil {
			t.Fatal(err)
		}
		if err = r1.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("rev1-body\n"))); err != nil {
			t.Fatal(err)
		}
		if _, err = created.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
			t.Fatal(err)
		}
		_ = created.Close()
		dirs = append(dirs, absCand)
	}

	readRev1 := func(r *repos.Repository) {
		t.Helper()
		revRoot, _, err := r.Root(ctx, 1)
		if err != nil {
			t.Fatalf("Root(1): %v", err)
		}
		var body bytes.Buffer
		if err = revRoot.FileContents(ctx, "/hello.txt", &body); err != nil || body.String() != "rev1-body\n" {
			t.Fatalf("FileContents(/hello.txt) = (%q, %v), want %q", body.String(), err, "rev1-body\n")
		}
		if props, err := r.RevisionProps(ctx, 1); err != nil || len(props) == 0 {
			t.Fatalf("RevisionProps(1) = (%v, %v)", props, err)
		}
	}

	// Hold an active lease on dirs[0] and populate its open revision descriptor.
	r0, rel0, err := OpenPooledRepository(ctx, dirs[0], cache, "")
	if err != nil {
		t.Fatal(err)
	}
	readRev1(r0)

	// Open, read r1, and release dirs[1] so it becomes an idle pooled entry.
	r1Orig, rel1, err := OpenPooledRepository(ctx, dirs[1], cache, "")
	if err != nil {
		t.Fatal(err)
	}
	readRev1(r1Orig)
	if err = rel1(); err != nil {
		t.Fatalf("rel1: %v", err)
	}

	// Open and release dirs[2..need-1] (8 more entries) in the SAME shard,
	// deterministically evicting both dirs[0] (leased) and dirs[1] (idle).
	for _, d := range dirs[2:] {
		r, rel, oErr := OpenPooledRepository(ctx, d, cache, "")
		if oErr != nil {
			t.Fatal(oErr)
		}
		readRev1(r)
		if cErr := rel(); cErr != nil {
			t.Fatalf("release %s: %v", d, cErr)
		}
	}

	targetShard.mu.Lock()
	occupancy := len(targetShard.entries)
	targetShard.mu.Unlock()
	if occupancy > maxPooledReposPerSlot {
		t.Fatalf("shard occupancy = %d, exceeds maxPooledReposPerSlot (%d)", occupancy, maxPooledReposPerSlot)
	}

	// Evicted idle dirs[1] must reopen as a fresh *repos.Repository and still read r1.
	r1Reopened, rel1Again, err := OpenPooledRepository(ctx, dirs[1], cache, "")
	if err != nil {
		t.Fatal(err)
	}
	if r1Reopened == r1Orig {
		t.Fatal("expected idle dirs[1] to be evicted from full shard and reopened as a new handle")
	}
	readRev1(r1Reopened)
	if err = rel1Again(); err != nil {
		t.Fatalf("rel1Again: %v", err)
	}

	// Evicted active lease r0 must remain usable for revision reads until rel0() closes it.
	readRev1(r0)
	if err = rel0(); err != nil {
		t.Fatalf("rel0 after eviction: %v", err)
	}
}
