package fsfs_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
)

func ExampleCreate() {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "gosvn-fsfs-create-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	repoPath := filepath.Join(tmpDir, "repo")
	filesystem, err := fsfs.Create(ctx, repoPath, fsfs.CreateOptions{Format: 8})
	if err != nil {
		return
	}
	defer func() { _ = filesystem.Close() }()

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		return
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		_ = txn.Abort(ctx)
		return
	}
	if err = txnRoot.MakeDir(ctx, "/trunk"); err != nil {
		_ = txn.Abort(ctx)
		return
	}
	if err = txnRoot.MakeFile(ctx, "/trunk/hello.txt"); err != nil {
		_ = txn.Abort(ctx)
		return
	}
	if err = txnRoot.ApplyText(ctx, "/trunk/hello.txt", strings.NewReader("hello from fsfs\n")); err != nil {
		_ = txn.Abort(ctx)
		return
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		return
	}

	root, err := filesystem.RevisionRoot(ctx, rev)
	if err != nil {
		return
	}
	var body bytes.Buffer
	if err = root.FileContents(ctx, "/trunk/hello.txt", &body); err != nil {
		return
	}
	fmt.Printf("r%d: %s", rev, body.String())
	// Output: r1: hello from fsfs
}

func ExampleOpenWithOptions() {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "gosvn-fsfs-cache-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	repoPath := filepath.Join(tmpDir, "repo")
	seed, err := fsfs.Create(ctx, repoPath, fsfs.CreateOptions{Format: 8})
	if err != nil {
		return
	}
	_ = seed.Close()

	sharedCache := fsfs.NewCache(fsfs.DefaultCacheConfig())
	filesystem, err := fsfs.OpenWithOptions(ctx, repoPath, fsfs.OpenOptions{
		Cache:            sharedCache,
		KeepRepCacheOpen: true,
	})
	if err != nil {
		return
	}
	defer func() { _ = filesystem.Close() }()

	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return
	}
	fmt.Printf("format=%d addressing=%s youngest=%d\n",
		filesystem.Format().Number,
		filesystem.Format().Addressing,
		youngest,
	)
	// Output: format=8 addressing=logical youngest=0
}

func ExampleFS_Verify() {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "gosvn-fsfs-verify-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	filesystem, err := fsfs.Create(ctx, filepath.Join(tmpDir, "repo"), fsfs.CreateOptions{Format: 8})
	if err != nil {
		return
	}
	defer func() { _ = filesystem.Close() }()

	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return
	}
	if err = filesystem.Verify(ctx, 0, youngest); err != nil {
		fmt.Println("verify error:", err)
		return
	}
	fmt.Println("verified ok")
	// Output: verified ok
}

func ExampleFS_LockBatch() {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "gosvn-fsfs-lockbatch-")
	if err != nil {
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	filesystem, err := fsfs.Create(ctx, filepath.Join(tmpDir, "repo"), fsfs.CreateOptions{Format: 8})
	if err != nil {
		return
	}
	defer func() { _ = filesystem.Close() }()

	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		return
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		_ = txn.Abort(ctx)
		return
	}
	for _, p := range []string{"/a.txt", "/b.txt"} {
		if err = txnRoot.MakeFile(ctx, p); err != nil {
			_ = txn.Abort(ctx)
			return
		}
	}
	youngest, err := txn.Commit(ctx, nil, false)
	if err != nil {
		return
	}

	results, err := filesystem.LockBatch(ctx, []fs.BatchLockTarget{
		{Path: "/a.txt", Revision: youngest, CheckRevision: true},
		{Path: "/b.txt", Revision: youngest, CheckRevision: true},
	}, "alice", "batch lock", time.Time{}, false)
	if err != nil || len(results) == 0 || results[0].Err != nil || results[0].Lock == nil {
		return
	}

	fmt.Printf("locked=%d firstPath=%s err=%v\n", len(results), results[0].Lock.Path, results[0].Err)
	// Output: locked=2 firstPath=/a.txt err=<nil>
}
