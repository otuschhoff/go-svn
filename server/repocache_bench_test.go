package server_test

import (
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
)

func BenchmarkLocatorLocateAndClose(b *testing.B) {
	ctx := b.Context()
	root := b.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(root, "repo"), repos.CreateOptions{})
	if err != nil {
		b.Fatal(err)
	}
	_ = repo.Close()

	loc := server.Locator{Root: root}
	b.ReportAllocs()
	for b.Loop() {
		found, err := loc.Locate(ctx, "svn://localhost/repo/trunk")
		if err != nil {
			b.Fatal(err)
		}
		if err := found.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
