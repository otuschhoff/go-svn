package client_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
)

var lockTargetTestSchemeSeq atomic.Uint64

func TestPrepareLockTargetsWithoutAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	root := repo.URL()
	local := strings.Replace(root, "file://", "file:", 1)
	scheme := fmt.Sprintf("locktest%d", lockTargetTestSchemeSeq.Add(1))
	ra.Register(scheme, func(ctx context.Context, u *url.URL, cb *ra.Callbacks) (ra.Session, string, error) {
		return ra.Open(ctx, root+"/"+u.Opaque, cb)
	})
	for _, targets := range [][]string{
		{local + "/a", local + "/b", root + "/a"},
		{scheme + ":a", scheme + ":b", scheme + ":a"},
	} {
		got, err := client.New(nil).PrepareLockTargets(ctx, targets, false)
		if err != nil || !slices.Equal(got, targets[:2]) {
			t.Fatalf("prepare %v: %v, %v", targets, got, err)
		}
	}
}

func TestPrepareLockTargetsForbiddenParent(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodOptions || r.URL.Path != "/repo/public/a" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("SVN-Repository-Root", "/repo")
		w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
		w.Header().Set("SVN-Youngest-Rev", "1")
	}))
	defer server.Close()
	targets := []string{server.URL + "/repo/public/a", server.URL + "/repo/other/b"}
	got, err := client.New(nil).PrepareLockTargets(t.Context(), targets, false)
	if err != nil || !slices.Equal(got, targets) {
		t.Fatalf("prepare: %v, %v", got, err)
	}
}
