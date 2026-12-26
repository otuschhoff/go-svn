package server

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRedactURLPasswordRFC3986Conformity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, want string
	}{
		{"plain_no_scheme", "/local/path", "/local/path"},
		{"passwordless_ssh", "svn+ssh://alice@example.com/repo", "svn+ssh://alice@example.com/repo"},
		{"basic_password", "svn://alice:s3cr3t@example.com/repo", "svn://alice:xxxxx@example.com/repo"},
		{"password_with_at", "svn://alice:p@ss@w0rd@example.com/repo", "svn://alice:xxxxx@example.com/repo"},
		{"query_without_slash_with_pass", "http://alice:s3cr3t@example.com?x=y@z", "http://alice:xxxxx@example.com?x=y@z"},
		{"query_without_slash_no_pass", "http://example.com?x=a:b@c", "http://example.com?x=a:b@c"},
		{"fragment_without_slash_with_pass", "https://alice:s3cr3t@example.com#sec@1", "https://alice:xxxxx@example.com#sec@1"},
		{"empty_password", "svn://alice:@example.com/repo", "svn://alice:xxxxx@example.com/repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RedactURLPassword(tc.in); got != tc.want {
				t.Fatalf("RedactURLPassword(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read([]byte) (int, error) { return 0, nil }

type negativeSizeRoot struct{ fs.Root }

func (negativeSizeRoot) FileLength(context.Context, string) (int64, error) { return -5, nil }

func TestServerNilContextNoProgressAndAuthzPathHardening(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	rootDir := t.TempDir()
	repoDir := filepath.Join(rootDir, "r")
	repo, err := repos.Create(t.Context(), repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Locate and LoadRepoConfig accept nil ctx without panicking.
	loc, err := (Locator{Root: rootDir}).Locate(nilCtx, "svn://example.com/r/trunk")
	if err != nil {
		t.Fatalf("Locate(nil ctx): %v", err)
	}
	t.Cleanup(func() { _ = loc.Repository.Close() })
	if _, err = LoadRepoConfig(nilCtx, loc, ""); err != nil {
		t.Fatalf("LoadRepoConfig(nil ctx): %v", err)
	}

	// LoadAuthzFile rejects empty and traversal ^/ paths before touching FSFS.
	for _, bad := range []string{"^/", "^/../escape", "^/a\x00b"} {
		if _, err = LoadAuthzFile(nilCtx, repo, 0, bad); !errors.Is(err, svn.ErrBadFilename) {
			t.Errorf("LoadAuthzFile(%q) = %v, want ErrBadFilename", bad, err)
		}
	}

	// readIntoPooledBuf bounds consecutive (0, nil) reads via io.ErrNoProgress.
	if _, err = readIntoPooledBuf(zeroProgressReader{}, 0, 1024); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("readIntoPooledBuf(zeroProgress) = %v, want io.ErrNoProgress", err)
	}

	// repoConfigData rejects negative FileLength.
	if _, err = repoConfigData(t.Context(), negativeSizeRoot{}, "/authz"); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("repoConfigData(negative size) = %v, want ErrMalformedFile", err)
	}
}
