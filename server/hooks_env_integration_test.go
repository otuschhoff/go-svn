//go:build integration && unix

package server_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/svnproto"
)

func TestConfiguredHooksEnv(t *testing.T) {
	dir := configRepo(t).ReposRoot
	writeConfig(t, filepath.Join(dir, "conf", "svnserve.conf"), "[general]\nanon-access = write\nhooks-env = custom\n")
	writeConfig(t, filepath.Join(dir, "conf", "custom"), "[default]\nALLOW = yes\n")
	if err := os.WriteFile(filepath.Join(dir, "hooks", "start-commit"), []byte("#!/bin/sh\ntest \"$ALLOW\" = yes\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &svnproto.Server{Locator: server.Locator{Root: dir}}
	go func() { _ = s.Serve(l) }()
	defer func() { _ = s.Shutdown(t.Context()) }()
	if out, err := exec.CommandContext(t.Context(), "svn", "mkdir", "--non-interactive", "--config-dir", t.TempDir(), "-m", "test", "svn://"+l.Addr().String()+"/new").CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svn
		t.Fatalf("%v: %s", err, out)
	}
}
