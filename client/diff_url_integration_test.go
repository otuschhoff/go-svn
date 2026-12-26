//go:build integration

package client_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	_ "github.com/otuschhoff/go-svn/radav"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func diffServer(t *testing.T, repo *repos.Repository, transport, authz string) (string, *client.Client, []string) {
	var auth []string
	login := func(user, password string) *client.Client {
		auth = []string{"--non-interactive", "--no-auth-cache", "--username", user, "--password", password}
		return client.New(protocolClientCallbacks(user, password))
	}
	root := repo.URL()
	instance := client.New(nil)
	switch {
	case strings.HasPrefix(transport, "dav") && os.Getenv("GOSVN_DOCKER") == "1":
		server := servers.StartDockerServers(t, filepath.Dir(repo.Path()), servers.DockerOptions{AuthzFile: authz, DisableV2: transport == "dav"})
		t.Cleanup(server.Close)
		root = strings.TrimSuffix(server.HTTPURL, "/") + "/" + filepath.Base(repo.Path())
		instance = login(server.Username, server.Password)
	case strings.HasPrefix(transport, "dav"):
		bulk := servers.BulkUpdatesOff
		if transport == "dav-bulk" {
			bulk = servers.BulkUpdatesOn
		}
		server := servers.StartHTTPD(t, filepath.Dir(repo.Path()), servers.HTTPDOptions{AuthzFile: authz, DisableV2: transport == "dav", Auth: servers.HTTPAuthBasic, BulkUpdates: bulk})
		t.Cleanup(server.Close)
		root = strings.TrimSuffix(server.URL, "/") + "/" + filepath.Base(repo.Path())
		instance = login(server.Username, server.Password)
	case transport != "file":
		access := servers.AccessRead
		if transport == "authenticated" {
			access = servers.AccessNone
		}
		server := servers.StartSvnserve(t, repo.Path(), servers.SvnserveOptions{AnonymousAccess: access, AuthenticatedAccess: servers.AccessRead})
		t.Cleanup(server.Close)
		root = strings.TrimSuffix(server.URL, "/")
		if authz != "" {
			conf := filepath.Join(repo.Path(), "conf", "svnserve.conf")
			data, err := os.ReadFile(conf) //nolint:gosec // test repository path under t.TempDir()
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(conf, append(data, []byte("authz-db = "+authz+"\n")...), 0o600); err != nil { //nolint:gosec // test repository path under t.TempDir()
				t.Fatal(err)
			}
		}
		if access == servers.AccessNone {
			instance = login(server.Username, server.Password)
		}
	}

	return root, instance, auth
}

func TestURLDiff(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	special := repo.URL() + "/dir/é@%23%25"
	for i, actions := range [][]client.Action{
		{
			{Kind: client.ActionMkdir, Path: "dir"},
			{Kind: client.ActionPut, Path: special, Content: []byte("before\n")},
			{Kind: client.ActionPut, Path: "empty"},
			{Kind: client.ActionPut, Path: "binary", Content: []byte{0, 1}},
			{Kind: client.ActionSetProperty, Path: "binary", PropertyName: "svn:mime-type", PropertyValue: []byte("application/octet-stream")},
		},
		{
			{Kind: client.ActionPut, Path: special, Content: []byte("after\n")},
			{Kind: client.ActionSetProperty, Path: special, PropertyName: "custom:p", PropertyValue: []byte("value")},
		},
		{{Kind: client.ActionDelete, Path: "dir", Revision: 2}},
	} {
		if _, err := c.Mucc(ctx, repo.URL(), actions, client.MuccOptions{BaseRevision: svn.Revnum(i), RevisionProperties: svn.Props{"svn:log": []byte("change")}}); err != nil {
			t.Fatal(err)
		}
	}
	tool := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	opts := client.DiffOptions{Depth: svn.DepthInfinity}
	for _, transport := range []string{"file", "svn", "authenticated", "dav", "dav-bulk"} {
		t.Run(transport, func(t *testing.T) {
			root, instance, _ := diffServer(t, repo, transport, "")
			target := func(path string, r svn.Revnum) client.DiffTarget {
				return client.DiffTarget{Target: fmt.Sprintf("%s%s@%d", root, path, r), Revision: numericClientRevision(r)}
			}
			left, right := target("", 0), target("", 1)
			t.Run("summary", func(t *testing.T) {
				var paths []string
				err := instance.DiffSummarize(t.Context(), left, right, opts, func(s client.DiffSummary) error { paths = append(paths, s.Path); return nil })
				if err != nil || !equalStrings(paths, []string{"binary", "dir/é@#%", "dir", "empty"}) {
					t.Fatalf("paths=%q err=%v", paths, err)
				}
			})
			t.Run("patch", func(t *testing.T) {
				for _, pair := range [][2]client.DiffTarget{{left, right}, {right, left}, {target("/dir", 1), target("/dir", 2)}} {
					var got bytes.Buffer
					if err := instance.Diff(t.Context(), pair[0], pair[1], &got, opts); err != nil {
						t.Fatal(err)
					}
					old, newURL := pair[0].Target[len(root):], pair[1].Target[len(root):]
					cmd := exec.Command(tool, "diff", "--old", repo.URL()+old, "--new", repo.URL()+newURL) //nolint:gosec // integration test invokes local svn
					cmd.Env = append(cmd.Environ(), "LC_ALL=en_US.UTF-8")
					want, err := cmd.CombinedOutput()
					if err != nil || !bytes.Equal(got.Bytes(), want) {
						t.Errorf("%s to %s: got:\n%s\nsvn diff (%v):\n%s", old, newURL, got.Bytes(), err, want)
					}
				}
			})
			for _, tc := range []struct {
				name, path string
				from, to   svn.Revnum
				depth      svn.Depth
				git        bool
			}{
				{"git", "", 0, 1, svn.DepthInfinity, true},
				{"files", "", 0, 1, svn.DepthFiles, false},
				{"immediates", "", 0, 1, svn.DepthImmediates, false},
				{"empty", "", 0, 1, svn.DepthEmpty, false},
				{"gone", "/dir", 2, 3, svn.DepthInfinity, false},
				{"restore", "/dir", 3, 2, svn.DepthInfinity, false},
				{"historical", "/dir/é@%23%25", 1, 2, svn.DepthInfinity, true},
				{"rename", "/empty", 1, 2, svn.DepthInfinity, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					a, b := target(tc.path, tc.from), target(tc.path, tc.to)
					if tc.name == "rename" {
						b = target("/dir/é@%23%25", 2)
					}
					var got bytes.Buffer
					if err := instance.Diff(t.Context(), a, b, &got, client.DiffOptions{Depth: tc.depth, Git: tc.git}); err != nil {
						t.Fatal(err)
					}
					args := []string{"diff", "--depth", tc.depth.String(), "--old", repo.URL() + a.Target[len(root):], "--new", repo.URL() + b.Target[len(root):]}
					if tc.git {
						args = append(args, "--git")
					}
					cmd := exec.Command(tool, args...) //nolint:gosec // integration test invokes local svn
					cmd.Env = append(cmd.Environ(), "LC_ALL=en_US.UTF-8")
					want, err := cmd.CombinedOutput()
					if err != nil || !bytes.Equal(got.Bytes(), want) {
						t.Errorf("got:\n%s\nsvn diff (%v):\n%s", got.Bytes(), err, want)
					}
				})
			}
			t.Run("mid-report", func(t *testing.T) {
				mid, stop := context.WithCancel(t.Context())
				defer stop()
				count := 0
				err := instance.DiffSummarize(mid, left, right, opts, func(client.DiffSummary) error { count++; stop(); return nil })
				if !errors.Is(err, context.Canceled) || count != 1 {
					t.Fatalf("%d callbacks, err=%v", count, err)
				}
			})
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			var out bytes.Buffer
			if err := instance.Diff(canceled, left, right, &out, opts); !errors.Is(err, context.Canceled) {
				t.Errorf("cancel: %v", err)
			}
			unexpected := func(client.DiffSummary) error { t.Error("unexpected summary"); return nil }
			if err := instance.DiffSummarize(canceled, left, right, opts, unexpected); !errors.Is(err, context.Canceled) {
				t.Errorf("summary cancel: %v", err)
			}
			if transport == "authenticated" {
				if err := c.DiffSummarize(t.Context(), left, right, opts, unexpected); !errors.Is(err, svn.ErrAuthnNoProvider) {
					t.Errorf("anonymous summary: %v", err)
				}
				if err := c.Diff(t.Context(), left, right, &out, opts); !errors.Is(err, svn.ErrAuthnNoProvider) || out.Len() != 0 {
					t.Errorf("anonymous diff: %v, %d bytes", err, out.Len())
				}
			}
		})
	}
}
