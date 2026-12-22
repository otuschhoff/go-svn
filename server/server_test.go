package server_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func repositories(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a/b"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"proj", "a/b/nested"} {
		if _, err := repos.Create(t.Context(), filepath.Join(root, name), repos.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "a/b/nested/inner"), 0o750); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLocate(t *testing.T) {
	root := repositories(t)
	for _, tc := range []struct {
		name, url, base           string
		vhost                     bool
		repo, fs, reposURL, authz string
	}{
		{"root", "svn://host/proj", "", false, "proj", "/", "svn://host/proj", "proj"},
		// basic_tests.py:special_paths_in_repos; repos.c:1338-1362 walks past invalid local names.
		{"special_names", "svn://host/proj/c:hi/C%3C", "", false, "proj", "/c:hi/C<", "svn://host/proj", "proj"},
		{"literal_backslash", "svn://host/proj/x/C%5Cri/file", "", false, "proj", `/x/C\ri/file`, "svn://host/proj", "proj"},
		{"deep", "svn://host/a/b/nested/inner/x/y", "", false, "a/b/nested", "/inner/x/y", "svn://host/a/b/nested", "a/b/nested"},
		// serve.c:4290-4292 canonicalizes the greeting URL before find_repos
		// removes one component per nonempty FS segment (path.c:282-330,355-372).
		{"deep_trailing", "svn://host/proj/x/", "", false, "proj", "/x", "svn://host/proj", "proj"},
		{"deep_double_slash", "svn://host/proj/x//y", "", false, "proj", "/x/y", "svn://host/proj", "proj"},
		{"trailing", "svn://host/proj/", "", false, "proj", "/", "svn://host/proj", "proj"},
		{"escaped", "svn://Host/%70roj/a%20b/%23/%C3%A9", "", false, "proj", "/a b/#/é", "svn://host/proj", "proj"},
		{"double_slash", "svn://host//proj//x", "", false, "proj", "/x", "svn://host/proj", "proj"},
		{"tunnel", "svn+ssh://user@host/proj/x", "", false, "proj", "/x", "svn+ssh://user@host/proj", "proj"},
		{"port", "svn://a:1234/proj/x", "", false, "proj", "/x", "svn://a:1234/proj", "proj"},
		{"vhost", "SVN://A:3690/b/nested/x", "", true, "a/b/nested", "/x", "svn://a/b/nested", "a/b/nested"},
		{"no_path", "svn://host", "proj", false, "proj", "/", "svn://host", ""},
		{"root_is_repo", "svn://host/x", "proj", false, "proj", "/x", "svn://host", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := server.Locator{Root: filepath.Join(root, tc.base), VirtualHost: tc.vhost}
			got, err := l.Locate(t.Context(), tc.url)
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(root, tc.repo)
			if got.Repository == nil || got.Repository.Path() != want || got.ReposRoot != want || got.FSPath != tc.fs || got.ReposURL != tc.reposURL || got.AuthzReposName != tc.authz {
				t.Fatalf("got %+v, want root %q, fs %q, URL %q, authz %q", got, want, tc.fs, tc.reposURL, tc.authz)
			}
		})
	}
}

func TestLocateErrors(t *testing.T) {
	root := repositories(t)
	for _, tc := range []struct {
		name, url string
		vhost     bool
		code      svn.Code
		message   string
	}{
		{"parent", "svn://host/proj/../proj", false, svn.ErrBadFilename, "Couldn't determine repository path"},
		{"encoded_parent", "svn://host/%2E%2E/proj", false, svn.ErrBadFilename, "Couldn't determine repository path"},
		{"encoded_separator", "svn://host/proj/x%2F..", false, svn.ErrBadFilename, "Couldn't determine repository path"},
		{"control", "svn://host/proj/%00", false, svn.ErrBadFilename, "Couldn't determine repository path"},
		{"invalid_utf8", "svn://host/proj/%FF", false, svn.ErrBadFilename, "Couldn't determine repository path"},
		{"invalid_scheme", "svn+bad scheme://host/proj", false, svn.ErrBadURL, "Non-svn URL passed to svn server"},
		{"scheme", "http://Host/proj/", false, svn.ErrBadURL, "Non-svn URL passed to svn server"},
		{"missing", "svn://Host//missing/", false, svn.ErrRASvnReposNotFound, "No repository found in"},
		{"no_path", "svn://host", false, svn.ErrRASvnReposNotFound, "No repository found in"},
		{"vhost_off", "svn://a/b/nested", false, svn.ErrRASvnReposNotFound, "No repository found in"},
		{"vhost_port", "svn://a:1234/b/nested", true, svn.ErrRASvnReposNotFound, "No repository found in"},
		{"vhost_port_parent", "svn://a:1234/../proj", true, svn.ErrBadFilename, "Couldn't determine repository path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := server.Locator{Root: root, VirtualHost: tc.vhost}
			_, err := l.Locate(t.Context(), tc.url)
			wantURL := svnpath.URICanonicalize(tc.url)
			if !errors.Is(err, tc.code) || !strings.Contains(err.Error(), tc.message) || !strings.Contains(err.Error(), "'"+wantURL+"'") {
				t.Fatalf("got %v, want %v with %q and %q", err, tc.code, tc.message, wantURL)
			}
		})
	}
}

func TestLocateOracle(t *testing.T) {
	cli := testutil.RequireTool(t, "svn", "")
	daemon := testutil.RequireTool(t, "svnserve", "")
	root := repositories(t)
	run := func(t *testing.T, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), cli, args...) //nolint:gosec // RequireTool resolves svn for the local repository oracle
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("svn %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	local, err := svnpath.DirentToFileURL(root)
	if err != nil {
		t.Fatal(err)
	}
	run(t, "mkdir", "--parents", "-m", "fixture", local+"/a/b/nested/space%20here/sub")
	s := servers.StartSvnserve(t, root, servers.SvnserveOptions{Path: daemon})
	defer s.Close()
	for _, path := range []string{"proj", "a/b/nested", "a/b/nested/space%20here", "a/b/nested/space%20here/sub", "a//b/%6Eested/space%20here/sub/"} {
		t.Run(path, func(t *testing.T) {
			url := s.URL + path
			got, err := (server.Locator{Root: root}).Locate(t.Context(), url)
			if err != nil {
				t.Fatal(err)
			}
			wantURL := run(t, "info", "--show-item", "repos-root-url", url)
			rel := run(t, "info", "--show-item", "relative-url", url)
			wantFS, err := svnpath.URIDecode(strings.TrimPrefix(rel, "^"))
			if err != nil {
				t.Fatal(err)
			}
			if got.ReposURL != wantURL || got.FSPath != wantFS {
				t.Fatalf("got %q %q, svn info: %q %q", got.ReposURL, got.FSPath, wantURL, wantFS)
			}
		})
	}
}

func TestLocateDoesNotEscapeRoot(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent-repo")
	repo, err := repos.Create(t.Context(), parent, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = repo.Close()
	sub := filepath.Join(parent, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := (server.Locator{Root: sub}).Locate(t.Context(), "svn://host/missing"); !errors.Is(err, svn.ErrRASvnReposNotFound) {
		t.Fatalf("Locate escaped Locator.Root: got %v, want %v", err, svn.ErrRASvnReposNotFound)
	}
}
