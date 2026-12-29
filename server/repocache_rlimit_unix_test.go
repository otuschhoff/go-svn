//go:build unix

package server

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

func createSingleRevRepo(t *testing.T, dir string) {
	t.Helper()
	ctx := t.Context()
	created, err := repos.Create(ctx, dir, repos.CreateOptions{})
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
	if err = r1.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("body\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = created.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = created.Close(); err != nil {
		t.Fatal(err)
	}
}

func readSingleRevRepo(t *testing.T, r *repos.Repository) {
	t.Helper()
	ctx := t.Context()
	revRoot, _, err := r.Root(ctx, 1)
	if err != nil {
		t.Fatalf("Root(1): %v", err)
	}
	var out bytes.Buffer
	if err = revRoot.FileContents(ctx, "/hello.txt", &out); err != nil || out.String() != "body\n" {
		t.Fatalf("FileContents = (%q, %v), want %q", out.String(), err, "body\n")
	}
}

func countIdlePooledRepos() int {
	idle := 0
	for i := range sharedRepos {
		sh := &sharedRepos[i]
		sh.mu.Lock()
		for _, e := range sh.entries {
			if e.leases == 0 {
				idle++
			}
		}
		sh.mu.Unlock()
	}
	return idle
}

func TestRepoPoolProcessWideBudgetAndEMFILEReclamation(t *testing.T) {
	evictAllIdleAcrossShards()
	t.Cleanup(func() { evictAllIdleAcrossShards() })

	ctx := t.Context()
	root := t.TempDir()
	cache := fsfs.NewCache(fsfs.DefaultCacheConfig())

	const total = maxTotalPooledRepos + 6
	dirs := make([]string, total)
	for i := range total {
		d := filepath.Join(root, fmt.Sprintf("budget-repo-%02d", i))
		createSingleRevRepo(t, d)
		dirs[i] = d
	}

	for _, d := range dirs {
		r, rel, err := OpenPooledRepository(ctx, d, cache, "")
		if err != nil {
			t.Fatal(err)
		}
		readSingleRevRepo(t, r)
		if err = rel(); err != nil {
			t.Fatal(err)
		}
		if got := countIdlePooledRepos(); got > maxTotalPooledRepos {
			t.Fatalf("idle pooled repos = %d, exceeds maxTotalPooledRepos (%d)", got, maxTotalPooledRepos)
		}
	}

	// Overlapping burst: acquire maxTotalPooledRepos + 4 repositories across
	// distinct shards BEFORE releasing any, then verify release trims idle
	// handles back down to maxTotalPooledRepos.
	const overlapWant = maxTotalPooledRepos + 4
	overlapRoot := t.TempDir()
	usedShards := make(map[int]bool, overlapWant)
	overlapReleases := make([]func() error, 0, overlapWant)
	for i := 0; len(overlapReleases) < overlapWant; i++ {
		cand := filepath.Join(overlapRoot, fmt.Sprintf("overlap-%04d", i))
		absCand, err := filepath.Abs(cand)
		if err != nil {
			t.Fatal(err)
		}
		idx := shardIndexForPath(absCand)
		if usedShards[idx] {
			continue
		}
		usedShards[idx] = true
		createSingleRevRepo(t, absCand)
		r, rel, err := OpenPooledRepository(ctx, absCand, cache, "")
		if err != nil {
			t.Fatal(err)
		}
		readSingleRevRepo(t, r)
		overlapReleases = append(overlapReleases, rel)
	}
	for _, rel := range overlapReleases {
		if err := rel(); err != nil {
			t.Fatal(err)
		}
	}
	if got := countIdlePooledRepos(); got > maxTotalPooledRepos {
		t.Fatalf("idle pooled repos after overlapping burst release = %d, want <= %d", got, maxTotalPooledRepos)
	}

	if countIdlePooledRepos() == 0 {
		t.Fatal("expected idle repositories in pool before EMFILE injection")
	}

	target := filepath.Join(root, "emfile-target")
	createSingleRevRepo(t, target)

	var attempts int
	r, rel, err := openPooledRepositoryWith(
		ctx,
		target,
		cache,
		"",
		func(callCtx context.Context, absDir string, opts repos.OpenOptions) (*repos.Repository, error) {
			attempts++
			if attempts == 1 {
				return nil, fmt.Errorf("open root: %w", syscall.EMFILE)
			}
			if got := countIdlePooledRepos(); got != 0 {
				t.Errorf("idle pooled repos before retry = %d, want 0 after EMFILE reclamation", got)
			}
			return repos.OpenWithOptions(callCtx, absDir, opts)
		},
	)
	if err != nil {
		t.Fatalf("openPooledRepositoryWith(EMFILE retry): %v", err)
	}
	if attempts != 2 {
		t.Fatalf("openFn attempts = %d, want 2", attempts)
	}
	readSingleRevRepo(t, r)
	// Active lease must survive CloseIdleRepositories while idle entries are evicted.
	CloseIdleRepositories()
	readSingleRevRepo(t, r)
	if err = rel(); err != nil {
		t.Fatal(err)
	}
	CloseIdleRepositories()
	if got := countIdlePooledRepos(); got != 0 {
		t.Fatalf("idle pooled repos after CloseIdleRepositories = %d, want 0", got)
	}
}

func TestRepoPoolLowDescriptorLimitSubprocess(t *testing.T) {
	if mode := os.Getenv("GOSVN_TEST_LOW_NOFILE_MODE"); mode != "" {
		runLowDescriptorChild(t, mode)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"emfile-exhaust", "tiny-rlimit"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRepoPoolLowDescriptorLimitSubprocess$", "-test.v")
			cmd.Env = append(os.Environ(), "GOSVN_TEST_LOW_NOFILE_MODE="+mode)
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("child (%s) failed: %v\n%s", mode, runErr, out)
			}
			if !strings.Contains(string(out), "COMPLETED_LOW_NOFILE_BURST") {
				t.Fatalf("child (%s) did not execute burst:\n%s", mode, out)
			}
		})
	}
}

func clampSoftNofile(t *testing.T, desired syscall.Rlimit) {
	t.Helper()
	var orig syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &orig); err != nil {
		t.Fatal(err)
	}
	cur := desired.Cur
	if orig.Max > 0 && cur > orig.Max {
		cur = orig.Max
	}
	// Darwin rejects Setrlimit when Max == RLIM_INFINITY; cap Max to cur as well.
	lim := syscall.Rlimit{Cur: cur, Max: cur}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatalf("Setrlimit(%d): %v", cur, err)
	}
}

func runLowDescriptorChild(t *testing.T, mode string) {
	t.Helper()
	const count = 8
	root := t.TempDir()
	for i := range count {
		createSingleRevRepo(t, filepath.Join(root, fmt.Sprintf("r-%02d", i)))
	}

	var fillers []*os.File
	defer func() {
		for _, f := range fillers {
			_ = f.Close()
		}
	}()

	switch mode {
	case "tiny-rlimit":
		// Clamp soft RLIMIT_NOFILE below fdPerPooledRepoBudget (64) so
		// effectiveMaxPooledRepos() == 0 and handles close on release.
		clampSoftNofile(t, syscall.Rlimit{Cur: 48})
	case "emfile-exhaust":
		// Cap soft RLIMIT_NOFILE at 256 (effectiveMaxPooledRepos == 4), then
		// fill all but 4 descriptors with /dev/null handles so the 4th repo
		// deterministically hits real kernel EMFILE while 3 idle repos hold
		// cached revision FDs, forcing evictAllIdleAcrossShards + retry.
		clampSoftNofile(t, syscall.Rlimit{Cur: 256})
		for {
			f, openErr := os.Open(os.DevNull)
			if openErr != nil {
				if !isDescriptorExhaustion(openErr) && !strings.Contains(openErr.Error(), "too many open files") {
					t.Fatalf("unexpected filler open error: %v", openErr)
				}
				break
			}
			fillers = append(fillers, f)
		}
		const spareFDs = 4
		if len(fillers) <= spareFDs {
			t.Fatalf("insufficient filler FDs (%d)", len(fillers))
		}
		for range spareFDs {
			last := fillers[len(fillers)-1]
			fillers = fillers[:len(fillers)-1]
			_ = last.Close()
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}

	cache := fsfs.NewCache(fsfs.DefaultCacheConfig())
	for i := range count {
		dir := filepath.Join(root, fmt.Sprintf("r-%02d", i))
		r, rel, openErr := OpenPooledRepository(t.Context(), dir, cache, "")
		if openErr != nil {
			t.Fatalf("repo %d OpenPooledRepository: %v", i, openErr)
		}
		readSingleRevRepo(t, r)
		if relErr := rel(); relErr != nil {
			t.Fatalf("repo %d release: %v", i, relErr)
		}
	}
	t.Log("COMPLETED_LOW_NOFILE_BURST")
}
