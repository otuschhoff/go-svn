//go:build !windows

package svnsync

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/svnproto"
	"github.com/otuschhoff/go-svn/svn"
)

type cancelReplay struct {
	ra.Session
	cancel context.CancelFunc
}

func (s cancelReplay) ReplayRange(ctx context.Context, start, _, _ svn.Revnum, _ bool, begin func(svn.Revnum, svn.Props) (delta.Editor, error), _ func(svn.Revnum, svn.Props, delta.Editor) error) error {
	ed, err := begin(start, svn.Props{"svn:log": []byte("cancel")})
	if err != nil {
		return err
	}
	s.cancel()
	return ed.AbortEdit(ctx)
}

func TestCancelUnlockSVN(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "repo")
	repo, err := repos.Create(t.Context(), path, repos.CreateOptions{})
	check(t, err)
	check(t, os.WriteFile(filepath.Join(path, "conf", "svnserve.conf"), []byte("[general]\nanon-access = write\n"), 0o600))
	check(t, os.WriteFile(filepath.Join(path, "hooks", "pre-revprop-change"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	s := svnproto.Server{Locator: server.Locator{Root: dir}}
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		check(t, s.Shutdown(context.WithoutCancel(t.Context())))
		if serveErr := <-served; serveErr != nil && !errors.Is(serveErr, svnproto.ErrServerClosed) {
			t.Errorf("serve: %v", serveErr)
		}
	})
	// Only the injected function can reach mirror.invalid.
	var dials atomic.Int32
	dst, _, err := ra.Open(t.Context(), "svn://mirror.invalid/repo", &ra.Callbacks{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, l.Addr().String())
	}})
	check(t, err)
	defer testutil.Close(t, dst)
	m := mirror(t)
	m.Destination = dst
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	check(t, m.Init(ctx, false))
	m.Source = cancelReplay{m.Source, cancel}
	err = m.Sync(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	props, readErr := repo.RevisionProps(t.Context(), 0)
	check(t, readErr)
	if _, ok := props[lock]; ok {
		t.Fatalf("sync lock left after cancellation: %v", err)
	}
	if n := dials.Load(); n != 2 {
		t.Fatalf("%d connections, want the session and the one that releases the lock", n)
	}
}
