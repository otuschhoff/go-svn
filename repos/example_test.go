package repos_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func ExampleRepository_Pack() {
	tmp, err := os.MkdirTemp("", "gosvn-repos-pack-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ctx := context.Background()
	repoPath := filepath.Join(tmp, "repo")
	repo, err := repos.Create(ctx, repoPath, repos.CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		panic(err)
	}
	defer func() { _ = repo.Close() }()

	// Commit one revision so shard 0 (r0..r1) is complete and eligible for packing.
	editor, err := repo.GetCommitEditor(ctx, repos.CommitOptions{
		Properties: svn.Props{"svn:log": []byte("add readme")},
	})
	if err != nil {
		panic(err)
	}
	rootDir, err := editor.OpenRoot(ctx, 0)
	if err != nil {
		panic(err)
	}
	fileEd, err := rootDir.AddFile(ctx, "README", nil)
	if err != nil {
		panic(err)
	}
	if err = fileEd.Close(ctx, nil); err != nil {
		panic(err)
	}
	if err = rootDir.Close(ctx); err != nil {
		panic(err)
	}
	if err = editor.CloseEdit(ctx); err != nil {
		panic(err)
	}

	if err = repo.Pack(ctx, func(shard int64, action fs.PackAction) error {
		if action == fs.PackActionEnd {
			fmt.Printf("packed shard %d\n", shard)
		}
		return nil
	}); err != nil {
		panic(err)
	}

	info, err := repo.Info(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Printf("shards packed: %d/%d\n", info.ShardsPacked, info.ShardsTotal)
	// Output:
	// packed shard 0
	// shards packed: 1/1
}

func ExampleHotcopy() {
	tmp, err := os.MkdirTemp("", "gosvn-repos-hotcopy-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ctx := context.Background()
	srcPath := filepath.Join(tmp, "src")
	dstPath := filepath.Join(tmp, "backup")

	src, err := repos.Create(ctx, srcPath, repos.CreateOptions{})
	if err != nil {
		panic(err)
	}
	_ = src.Close()

	if err = repos.Hotcopy(ctx, srcPath, dstPath, repos.HotcopyOptions{}); err != nil {
		panic(err)
	}

	dst, err := repos.Open(ctx, dstPath)
	if err != nil {
		panic(err)
	}
	defer func() { _ = dst.Close() }()

	if err = dst.Verify(ctx, svn.InvalidRevnum, svn.InvalidRevnum, repos.VerifyOptions{}); err != nil {
		panic(err)
	}
	youngest, err := dst.Youngest(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Printf("verified hotcopy at r%d\n", youngest)
	// Output:
	// verified hotcopy at r0
}
