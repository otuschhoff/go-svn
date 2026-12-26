package repos

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCreateReferenceCompatibility(t *testing.T) {
	svnadmin, adminErr := exec.LookPath("svnadmin")
	svn, svnErr := exec.LookPath("svn")
	if adminErr != nil || svnErr != nil {
		t.Skip("Subversion command-line tools are not installed")
	}
	for _, format := range []int{6, 7, 8} {
		t.Run(fmt.Sprintf("format%d", format), func(t *testing.T) {
			repositoryPath := filepath.Join(t.TempDir(), "repository")
			repository, err := Create(t.Context(), repositoryPath, CreateOptions{Format: format, ShardSize: 1000})
			if err != nil {
				t.Fatal(err)
			}
			if youngest, err := repository.Youngest(t.Context()); err != nil || youngest != 0 {
				t.Fatalf("youngest = %d, error = %v", youngest, err)
			}
			verify, verifyErr := testutil.SVNCommand(t.Context(), svnadmin, "verify", repositoryPath)
			if verifyErr != nil {
				t.Fatal(verifyErr)
			}
			if output, err := verify.CombinedOutput(); err != nil {
				t.Fatalf("svnadmin verify: %v\n%s", err, output)
			}
			checkoutPath := filepath.Join(t.TempDir(), "checkout")
			checkout, checkoutErr := testutil.SVNCommand(t.Context(), svn, "checkout", "--non-interactive", repository.URL(), checkoutPath)
			if checkoutErr != nil {
				t.Fatal(checkoutErr)
			}
			if output, err := checkout.CombinedOutput(); err != nil {
				t.Fatalf("svn checkout: %v\n%s", err, output)
			}
		})
	}
}

func TestOpenWithCacheAndCopyFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(ctx, repoDir, CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := created.Close(); closeErr != nil {
			t.Errorf("close created repo: %v", closeErr)
		}
	})

	txn, err := created.fs.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.ApplyText(ctx, "/hello.txt", bytes.NewReader([]byte("hello repos\n"))); err != nil {
		t.Fatal(err)
	}
	if rev, commitErr := txn.Commit(ctx, nil, false); commitErr != nil || rev != 1 {
		t.Fatalf("Commit = (%d, %v), want (1, nil)", rev, commitErr)
	}

	cache := fsfs.NewCache(fsfs.CacheConfig{Size: 1})
	opened, err := OpenWithCache(ctx, repoDir, cache)
	if err != nil {
		t.Fatalf("OpenWithCache: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := opened.Close(); closeErr != nil {
			t.Errorf("close cached repo: %v", closeErr)
		}
	})

	revRoot, err := opened.fs.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = CopyFile(ctx, revRoot, "/hello.txt", &out); err != nil {
		t.Fatalf("CopyFile: %v", err)
	}
	if out.String() != "hello repos\n" {
		t.Fatalf("CopyFile wrote %q, want %q", out.String(), "hello repos\n")
	}
	if err = CopyFile(ctx, nil, "/hello.txt", &out); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("CopyFile(nil root) = %v, want ErrIncorrectParams", err)
	}
	if err = CopyFile(ctx, revRoot, "/hello.txt", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("CopyFile(nil writer) = %v, want ErrIncorrectParams", err)
	}
}
