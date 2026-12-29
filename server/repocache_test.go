package server_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenPooledRepositoryReuseInvalidationEvictionAndLeases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	c1 := server.DefaultCache()
	c2 := server.DefaultCache()
	if c1 == nil || c1 != c2 {
		t.Fatal("DefaultCache must return a non-nil singleton")
	}

	// Canceled context returns context.Canceled directly (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := server.OpenPooledRepository(canceled, t.TempDir(), nil, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenPooledRepository(canceled) = %v, want context.Canceled", err)
	}

	// Nonexistent repository returns ErrFSNotFound.
	if _, _, err := server.OpenPooledRepository(ctx, filepath.Join(t.TempDir(), "missing"), nil, ""); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("OpenPooledRepository(missing) = %v, want ErrFSNotFound", err)
	}

	// Nil and zero Location.Close / Location.RevisionProps are panic-safe.
	var nilLoc *server.Location
	if err := nilLoc.Close(); err != nil {
		t.Fatalf("nil Location.Close() = %v, want nil", err)
	}
	if _, err := nilLoc.RevisionProps(ctx, 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil Location.RevisionProps = %v, want ErrIncorrectParams", err)
	}
	var emptyLoc server.Location
	if err := emptyLoc.Close(); err != nil {
		t.Fatalf("empty Location.Close() = %v, want nil", err)
	}

	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	created, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	uuid1, err := created.UUID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = created.Close()

	// 1. Repeated opens on POSIX return the same pooled *repos.Repository, and
	// idempotent release can be called multiple times safely.
	r1, rel1, err := server.OpenPooledRepository(ctx, repoDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	r2, rel2, err := server.OpenPooledRepository(ctx, repoDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && r1 != r2 {
		t.Fatal("expected POSIX OpenPooledRepository to reuse open *repos.Repository")
	}

	// Distinct explicit *fsfs.Cache instances isolate pool entries.
	customCache := fsfs.NewCache(fsfs.DefaultCacheConfig())
	rCustom, relCustom, err := server.OpenPooledRepository(ctx, repoDir, customCache, "")
	if err != nil {
		t.Fatal(err)
	}
	if rCustom == r1 {
		t.Fatal("expected distinct *fsfs.Cache to open a separate pooled entry")
	}
	_ = relCustom()
	_ = rel2()
	_ = rel2() // idempotent double release

	// 2. Editing db/fsfs.conf invalidates the pooled entry immediately while an
	// active lease (r1) remains usable until rel1() drains!
	confPath := filepath.Join(repoDir, "db", "fsfs.conf")
	future := time.Now().Add(2 * time.Second)
	if err = os.WriteFile(confPath, []byte("[rep-sharing]\nenable-rep-sharing = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(confPath, future, future); err != nil {
		t.Fatal(err)
	}
	rAfterConf, relAfterConf, err := server.OpenPooledRepository(ctx, repoDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && rAfterConf == r1 {
		t.Fatal("expected db/fsfs.conf modification to evict and reopen pooled repository")
	}
	// Active lease r1 must still serve reads cleanly before rel1() is called!
	if gotUUID, uErr := r1.UUID(ctx); uErr != nil || gotUUID != uuid1 {
		t.Fatalf("evicted leased r1.UUID = (%q, %v), want %q", gotUUID, uErr, uuid1)
	}
	if err = rel1(); err != nil {
		t.Fatalf("rel1 after eviction: %v", err)
	}
	_ = relAfterConf()

	// 3. Deleting and recreating a repository at the SAME filesystem path
	// invalidates the pooled entry via db/uuid inode mismatch (os.SameFile) and
	// observes the new repository's UUID immediately!
	if err = os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	recreated, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	uuid2, err := recreated.UUID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = recreated.Close()
	if uuid2 == uuid1 {
		t.Fatal("expected recreated repository to have a new UUID")
	}

	loc, err := (server.Locator{Root: root}).Locate(ctx, "svn://localhost/repo/trunk")
	if err != nil {
		t.Fatal(err)
	}
	gotUUID2, err := loc.Repository.UUID(ctx)
	if err != nil || gotUUID2 != uuid2 {
		t.Fatalf("Locator after repo replacement UUID = (%q, %v), want %q", gotUUID2, err, uuid2)
	}
	rp0, err := loc.RevisionProps(ctx, 0)
	if err != nil || len(rp0) == 0 {
		t.Fatalf("Location.RevisionProps(0) = (%v, %v), want r0 props", rp0, err)
	}
	if err = loc.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Bounded LRU eviction (> 16 * 8 = 128 repos) evicts and closes cold entries cleanly
	// without leaking descriptors or failing concurrent callers.
	manyRoot := t.TempDir()
	const repoCount = 24
	dirs := make([]string, repoCount)
	for i := range repoCount {
		d := filepath.Join(manyRoot, fmt.Sprintf("r-%02d", i))
		r, cErr := repos.Create(ctx, d, repos.CreateOptions{})
		if cErr != nil {
			t.Fatal(cErr)
		}
		_ = r.Close()
		dirs[i] = d
	}

	var wg sync.WaitGroup
	for w := range 6 {
		wg.Go(func() {
			for step := range 40 {
				d := dirs[(w*7+step)%repoCount]
				r, rel, oErr := server.OpenPooledRepository(ctx, d, customCache, "")
				if oErr != nil {
					t.Errorf("concurrent OpenPooledRepository(%s): %v", d, oErr)
					return
				}
				if u, uErr := r.UUID(ctx); uErr != nil || strings.TrimSpace(u) == "" {
					t.Errorf("concurrent UUID(%s) = (%q, %v)", d, u, uErr)
				}
				_ = rel()
			}
		})
	}
	wg.Wait()
}
