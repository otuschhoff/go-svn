package server

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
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
		{"port_and_query_with_at", "http://example.com:8080?x=a@b", "http://example.com:8080?x=a@b"},
		{"fragment_without_slash_with_pass", "https://alice:s3cr3t@example.com#sec@1", "https://alice:xxxxx@example.com#sec@1"},
		{"empty_password", "svn://alice:@example.com/repo", "svn://alice:xxxxx@example.com/repo"},
		{"svn_password_with_question_mark", "svn://alice:s3cr?et@host/missing", "svn://alice:xxxxx@host/missing"},
		{"svn_password_with_hash", "svn://alice:s3cr#et@host/missing", "svn://alice:xxxxx@host/missing"},
		{"svn_password_with_at_and_question_mark", "svn://alice:p@ss?word@host/missing", "svn://alice:xxxxx@host/missing"},
		{"svn_password_with_at_and_hash", "svn://alice:p@ss#word@host/missing", "svn://alice:xxxxx@host/missing"},
		{"svn_numeric_password_with_question_mark", "svn://alice:1234?56@host/missing", "svn://alice:xxxxx@host/missing"},
		{"svn_password_with_question_mark_no_path", "svn://alice:s3cr?et@host", "svn://alice:xxxxx@host"},
		{"http_password_with_question_mark", "http://alice:s3cr?et@host/repo", "http://alice:xxxxx@host/repo"},
		{"ipv6_query_with_at_unchanged", "http://[::1]?x=a@b", "http://[::1]?x=a@b"},
		{"ipv6_port_query_with_at_unchanged", "http://[2001:db8::1]:8080?x=a@b", "http://[2001:db8::1]:8080?x=a@b"},
		{"svn_ipv6_query_with_at_unchanged", "svn://[::1]?x=a@b", "svn://[::1]?x=a@b"},
		{"svn_ipv6_user_only_query_with_at_unchanged", "svn://alice@[::1]?x=a@b", "svn://alice@[::1]?x=a@b"},
		{"ipv6_with_password_and_query", "http://alice:s3cr3t@[::1]:8080?x=y@z", "http://alice:xxxxx@[::1]:8080?x=y@z"},
		{"svn_ipv6_with_ambiguous_password", "svn://alice:p@ss?word@[::1]:3690/repo", "svn://alice:xxxxx@[::1]:3690/repo"},
		{"svn_bracket_prefixed_username", "svn://[alice]:s3cr3t@host/missing", "svn://[alice]:xxxxx@host/missing"},
		{"http_bracket_prefixed_username", "http://[alice]:s3cr3t@host/missing", "http://[alice]:xxxxx@host/missing"},
		{"svn_username_with_question_mark", "svn://al?ice:s3cr3t@host/missing", "svn://al?ice:xxxxx@host/missing"},
		{"svn_username_with_hash", "svn://al#ice:s3cr3t@host/missing", "svn://al#ice:xxxxx@host/missing"},
		{"svn_bracket_and_question_username", "svn://[al?ice]:s3cr3t@host/missing", "svn://[al?ice]:xxxxx@host/missing"},
		{"svn_bracket_port_question_password", "svn://[alice]:123?s3cr3t@host/missing", "svn://[alice]:xxxxx@host/missing"},
		{"svn_bracket_port_hash_password", "svn://[alice]:123#s3cr3t@host/missing", "svn://[alice]:xxxxx@host/missing"},
		{"svn_bracket_wrapped_credentials", "svn://[alice:s3cr3t@host]/missing", "svn://[alice:xxxxx@host]/missing"},
		{"svn_ipv6_port_question_password", "svn://[::1]:123?s3cr3t@host/missing", "svn://[:xxxxx@host/missing"},
		{"uppercase_svn_username_question", "SVN://al?ice:s3cr3t@host/missing", "SVN://al?ice:xxxxx@host/missing"},
		{"uppercase_svn_tunnel_username_hash", "SVN+SSH://al#ice:s3cr3t@host/missing", "SVN+SSH://al#ice:xxxxx@host/missing"},
		{"http_combined_at_and_question_password", "http://alice:p@ss?word@host/repo", "http://alice:xxxxx@host/repo"},
		{"http_combined_at_and_hash_password", "http://alice:p@ss#word@host/repo", "http://alice:xxxxx@host/repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RedactURLPassword(tc.in); got != tc.want {
				t.Fatalf("RedactURLPassword(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Diagnostics from Locate must never leak passwords containing '@', '?', '#', or bracket-prefixed usernames.
	rootDir := t.TempDir()
	for _, bad := range []string{
		"svn://alice:s3cr?et@host/missing",
		"svn://alice:s3cr#et@host/missing",
		"svn://alice:p@ss?word@host/missing",
		"svn://alice:p@ss#word@host/missing",
		"svn://[alice]:s3cr3t@host/missing",
		"svn://[alice]:123?s3cr3t@host/missing",
		"svn://[alice]:123#s3cr3t@host/missing",
		"svn://[alice:s3cr3t@host]/missing",
		"svn://al?ice:s3cr3t@host/missing",
		"svn://al#ice:s3cr3t@host/missing",
		"SVN://al?ice:s3cr3t@host/missing",
		"http://alice:p@ss?word@host/repo",
		"http://alice:p@ss#word@host/repo",
	} {
		_, err := (Locator{Root: rootDir}).Locate(t.Context(), bad)
		if err == nil || strings.Contains(err.Error(), "s3cr") || strings.Contains(err.Error(), "word") {
			t.Fatalf("Locate(%q) error leaked password: %v", bad, err)
		}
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
	for _, bad := range []string{"^/", "^/../escape", "^/a/../b", "^//abs", "^/a\x00b"} {
		if _, err = LoadAuthzFile(nilCtx, repo, 0, bad); !errors.Is(err, svn.ErrBadFilename) {
			t.Errorf("LoadAuthzFile(%q) = %v, want ErrBadFilename", bad, err)
		}
	}

	// Valid FSFS filenames with drive prefixes or literal backslashes must load on all OSes.
	f, err := fs.Open(t.Context(), repoDir)
	if err != nil {
		t.Fatal(err)
	}
	txn, err := f.BeginTxn(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err := txn.Root(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const rulesBody = "[/]\nalice = rw\n"
	for _, p := range []string{"/C:policy", `/policy\..\rules`} {
		if err = txnRoot.MakeFile(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if err = txnRoot.ApplyText(t.Context(), p, strings.NewReader(rulesBody)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = txn.Commit(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"^/C:policy", `^/policy\..\rules`} {
		az, loadErr := LoadAuthzFile(t.Context(), repo, 1, name)
		if loadErr != nil || az == nil {
			t.Fatalf("LoadAuthzFile(%q) = (%v, %v), want valid authz", name, az, loadErr)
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
