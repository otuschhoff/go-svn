package server_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

func commitRepoFile(t *testing.T, repo *repos.Repository, filePath, content string, makeNew bool) svn.Revnum {
	t.Helper()
	ctx := t.Context()
	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if makeNew {
		if err = root.MakeFile(ctx, filePath); err != nil {
			t.Fatal(err)
		}
	}
	if err = root.ApplyText(ctx, filePath, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	info, err := repo.CommitTxn(ctx, txn, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return info.Revision
}

func TestLoadInRepoAuthzTwoLevelCacheInvalidationAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	baseDir := t.TempDir()

	repoA, err := repos.Create(ctx, filepath.Join(baseDir, "repo-a"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoA.Close() })

	repoB, err := repos.Create(ctx, filepath.Join(baseDir, "repo-b"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoB.Close() })

	// r1 in repoA: alice = rw, bob = r.
	r1 := commitRepoFile(t, repoA, "/authz", "[/]\nalice = rw\nbob = r\n", true)
	az1, err := server.LoadAuthzFile(ctx, repoA, r1, "^/authz")
	if err != nil {
		t.Fatal(err)
	}
	az1Hit, err := server.LoadAuthzFile(ctx, repoA, r1, "^/authz")
	if err != nil || az1Hit != az1 {
		t.Fatalf("expected pointer-identical cache hit on (repoA, r1, ^/authz), got (%p vs %p, %v)", az1Hit, az1, err)
	}
	if !az1.Check("", "/trunk", "bob", authz.Read) || az1.Check("", "/trunk", "bob", authz.Write) {
		t.Fatal("unexpected r1 authz evaluation")
	}

	// r2 in repoA: unrelated commit not touching /authz -> level-1 misses (r2),
	// level-2 SHA-256 rulesets cache returns the SAME *authz.Authz without re-parsing!
	r2 := commitRepoFile(t, repoA, "/other.txt", "hello\n", true)
	az2, err := server.LoadAuthzFile(ctx, repoA, r2, "^/authz")
	if err != nil || az2 != az1 {
		t.Fatalf("expected unchanged /authz at r2 to reuse SHA-256 parsed *authz.Authz (%p vs %p, %v)", az2, az1, err)
	}

	// r3 in repoA: revoke bob's access -> InvalidRevnum (HEAD) and explicit r3
	// immediately observe the updated rules while historical r1 retains old rules!
	r3 := commitRepoFile(t, repoA, "/authz", "[/]\nalice = rw\nbob =\n", false)
	azHead, err := server.LoadAuthzFile(ctx, repoA, svn.InvalidRevnum, "^/authz")
	if err != nil {
		t.Fatal(err)
	}
	if azHead.Check("", "/trunk", "bob", authz.Read) {
		t.Fatal("HEAD ^/authz failed to observe r3 revocation for bob")
	}
	az3, err := server.LoadAuthzFile(ctx, repoA, r3, "^/authz")
	if err != nil || az3 != azHead {
		t.Fatalf("explicit r3 should hit cached HEAD entry (%p vs %p, %v)", az3, azHead, err)
	}
	az1Historical, err := server.LoadAuthzFile(ctx, repoA, r1, "^/authz")
	if err != nil || !az1Historical.Check("", "/trunk", "bob", authz.Read) {
		t.Fatalf("historical r1 ^/authz mutated: err=%v", err)
	}

	// Cross-repository isolation: repoB at r1 with different /authz never collides with repoA r1.
	bR1 := commitRepoFile(t, repoB, "/authz", "[/]\n* =\ncarol = rw\n", true)
	azB1, err := server.LoadAuthzFile(ctx, repoB, bR1, "^/authz")
	if err != nil {
		t.Fatal(err)
	}
	if azB1.Check("", "/trunk", "alice", authz.Read) || !azB1.Check("", "/trunk", "carol", authz.Write) {
		t.Fatal("cross-repository ^/authz cache collision")
	}

	// r4 in repoA: malformed /authz fails closed and is NOT cached as a nil success;
	// r5 fixing /authz recovers cleanly.
	r4 := commitRepoFile(t, repoA, "/authz", "broken-line-without-section\n", false)
	for range 2 {
		if bad, badErr := server.LoadAuthzFile(ctx, repoA, r4, "^/authz"); badErr == nil || bad != nil {
			t.Fatalf("malformed r4 ^/authz = (%v, %v), want fail-closed error", bad, badErr)
		}
	}
	// Missing path at valid revision fails cleanly; future revision fails cleanly.
	if _, missErr := server.LoadAuthzFile(ctx, repoA, r3, "^/nonexistent"); !errors.Is(missErr, svn.ErrFSNotFound) {
		t.Fatalf("missing ^/nonexistent = %v, want ErrFSNotFound", missErr)
	}
	if _, futErr := server.LoadAuthzFile(ctx, repoA, 999, "^/authz"); !errors.Is(futErr, svn.ErrFSNoSuchRevision) {
		t.Fatalf("future rev ^/authz = %v, want ErrFSNoSuchRevision", futErr)
	}

	r5 := commitRepoFile(t, repoA, "/authz", "[/]\nbob = rw\n", false)
	// Concurrent stampede on cold r5 coalesces onto one parsed *authz.Authz pointer.
	const workers = 12
	gotPtrs := make([]*authz.Authz, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			az, cErr := server.LoadAuthzFile(ctx, repoA, r5, "^/authz")
			if cErr != nil {
				t.Errorf("worker %d: %v", i, cErr)
				return
			}
			gotPtrs[i] = az
		})
	}
	wg.Wait()
	for i := range workers {
		if gotPtrs[i] == nil || gotPtrs[i] != gotPtrs[0] || !gotPtrs[i].Check("", "/trunk", "bob", authz.Write) {
			t.Fatalf("worker %d coalesced ptr = %p, want %p with bob=rw", i, gotPtrs[i], gotPtrs[0])
		}
	}
}

// TestLoadInRepoAuthzSamePathSameUUIDReplacement verifies that replacing a
// repository at the same path while preserving its UUID and revision numbers
// (as in svnadmin dump/load --force-uuid) never serves stale grants from the
// process-wide inRepoRulesets cache, both when /authz rules tighten and when
// /authz is removed.
func TestLoadInRepoAuthzSamePathSameUUIDReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	replaceDir := filepath.Join(t.TempDir(), "replaced")

	// 1. Original repository at replaceDir grants bob read access at r1.
	orig, err := repos.Create(ctx, replaceDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	origUUID, err := orig.UUID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r1 := commitRepoFile(t, orig, "/authz", "[/]\nalice = rw\nbob = r\n", true)
	azOrig, err := server.LoadAuthzFile(ctx, orig, r1, "^/authz")
	if err != nil || !azOrig.Check("", "/trunk", "bob", authz.Read) {
		t.Fatalf("original r1 authz = (%v, %v), want bob=r", azOrig, err)
	}
	_ = orig.Close()

	recreateWithSameUUID := func() *repos.Repository {
		t.Helper()
		if rmErr := os.RemoveAll(replaceDir); rmErr != nil {
			t.Fatal(rmErr)
		}
		tmpRepo, cErr := repos.Create(ctx, replaceDir, repos.CreateOptions{})
		if cErr != nil {
			t.Fatal(cErr)
		}
		_ = tmpRepo.Close()
		rawFS, oErr := fsfs.Open(ctx, replaceDir)
		if oErr != nil {
			t.Fatal(oErr)
		}
		if sErr := rawFS.SetUUID(ctx, origUUID); sErr != nil {
			_ = rawFS.Close()
			t.Fatal(sErr)
		}
		_ = rawFS.Close()
		reopened, oErr := repos.Open(ctx, replaceDir)
		if oErr != nil {
			t.Fatal(oErr)
		}
		gotUUID, uErr := reopened.UUID(ctx)
		if uErr != nil || gotUUID != origUUID {
			_ = reopened.Close()
			t.Fatalf("recreated repo UUID = (%q, %v), want %q", gotUUID, uErr, origUUID)
		}
		return reopened
	}

	// 2. Replace at the exact same path with the exact same UUID and tighten r1 /authz.
	replaced := recreateWithSameUUID()
	r1Replaced := commitRepoFile(t, replaced, "/authz", "[/]\nalice = rw\nbob =\n", true)
	azReplaced, err := server.LoadAuthzFile(ctx, replaced, r1Replaced, "^/authz")
	if err != nil {
		t.Fatalf("replaced repo r1 authz failed: %v", err)
	}
	if azReplaced.Check("", "/trunk", "bob", authz.Read) {
		t.Fatal("same-path, same-UUID replacement leaked stale bob=r grant from previous instance")
	}
	_ = replaced.Close()

	// 3. Replace again with the same UUID and omit /authz at r1 -> must fail closed (ErrFSNotFound).
	noAuthz := recreateWithSameUUID()
	t.Cleanup(func() { _ = noAuthz.Close() })
	r1NoAuthz := commitRepoFile(t, noAuthz, "/other.txt", "no authz\n", true)
	if az, missErr := server.LoadAuthzFile(ctx, noAuthz, r1NoAuthz, "^/authz"); !errors.Is(missErr, svn.ErrFSNotFound) || az != nil {
		t.Fatalf("replaced repo without /authz = (%v, %v), want (nil, ErrFSNotFound)", az, missErr)
	}
}
