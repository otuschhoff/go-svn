//go:build !race

package server_test

import (
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
)

func TestLoadInRepoAuthzZeroAllocsOnWarmHit(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	rev := commitRepoFile(t, repo, "/authz", "[/]\nalice = rw\n", true)
	if _, err = server.LoadAuthzFile(ctx, repo, rev, "^/authz"); err != nil {
		t.Fatal(err)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := server.LoadAuthzFile(ctx, repo, rev, "^/authz"); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("warm LoadAuthzFile(^/authz) allocated %.1f objects/op, want 0", allocs)
	}
}
