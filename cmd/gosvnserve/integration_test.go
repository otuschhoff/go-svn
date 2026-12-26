//go:build integration && !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func command(ctx context.Context, dir, tool string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, tool, args...) //nolint:gosec // integration test invokes local svn/go binary
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %v: %w: %s", tool, args, err, out)
	}
	return string(out), nil
}

func mustRun(t *testing.T, dir, tool string, args ...string) string {
	t.Helper()
	out, err := command(t.Context(), dir, tool, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("LC_ALL", "C")
	t.Setenv("LANG", "C")
	mustRun(t, dir, "svnadmin", "create", "repo")
	write(t, dir+"/repo/conf/svnserve.conf", "[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\n")
	write(t, dir+"/repo/conf/passwd", "[users]\nalice = secret\n")
	return dir
}

func TestTunnel(t *testing.T) {
	dir := fixture(t)
	mustRun(t, ".", "go", "build", "-o", dir+"/gosvnserve", ".")
	t.Run("idle shutdown", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, dir+"/gosvnserve", "-t", "--tunnel-user", "alice") //nolint:gosec // integration test invokes test-built gosvnserve binary
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = in.Close() }()
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(io.Discard, out, 10); err != nil {
			t.Error(err)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	})
	t.Setenv("HOME", dir)
	write(t, dir+"/ssh", `#!/bin/sh
exec "$HOME/gosvnserve" -t --tunnel-user alice -r "$HOME"
`)
	t.Setenv("SVN_SSH", dir+"/ssh")
	mustRun(t, dir, "svn", "checkout", "svn+ssh://alice@localhost/repo", "wc")
	write(t, dir+"/wc/file", "test")
	mustRun(t, dir, "svn", "add", "wc/file")
	mustRun(t, dir, "svn", "commit", "wc", "-m", "via tunnel")
	if author := mustRun(t, dir, "svnlook", "author", "repo"); author != "alice\n" {
		t.Fatal(author)
	}
	write(t, dir+"/ssh", `#!/bin/sh
exec "$HOME/gosvnserve" -t -R --tunnel-user alice -r "$HOME"
`)
	write(t, dir+"/wc/file", "changed")
	if out, err := command(t.Context(), dir, "svn", "commit", "wc", "-m", "denied"); err == nil || !strings.Contains(out, "E170001") {
		t.Fatalf("read-only commit: %v", err)
	}
}

func resources(t *testing.T) (int, int) {
	t.Helper()
	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return runtime.NumGoroutine(), len(fds)
}

func TestSoak(t *testing.T) {
	dir := fixture(t)
	t.Setenv("HOME", dir)
	const clients = 4
	if err := os.Mkdir(dir+"/seed", 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range clients {
		write(t, fmt.Sprintf("%s/seed/f%d", dir, i), "seed")
	}
	repoURL, err := svnpath.DirentToFileURL(filepath.Join(dir, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, dir, "svn", "import", "seed", repoURL, "-m", "initial import")
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pid := filepath.Join(dir, "pid")
	var stderr bytes.Buffer
	done := make(chan int, 1)
	g0, f0 := resources(t)
	go func() {
		done <- run(ctx, []string{"-d", "-r", dir, "--listen-host", "127.0.0.1", "--listen-port", strconv.Itoa(port), "--pid-file", pid, "--log-file", dir + "/log"}, nil, io.Discard, &stderr)
	}()
	for {
		if _, err := os.Stat(pid); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatal(stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Each client owns a path; concurrent commits must merge without conflicts.
	until := time.Now().Add(3 * time.Second)
	results := make(chan error, clients)
	for i := range clients {
		go func() { results <- exercise(ctx, dir, "svn://"+addr+"/repo", i, until) }()
	}
	for range clients {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	cancel()
	if <-done != 0 {
		t.Fatal(stderr.String())
	}
	mustRun(t, dir, "svnadmin", "verify", "-q", "repo")
	g1, f1 := resources(t)
	for deadline := time.Now().Add(time.Second); (g1 > g0 || f1 > f0) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		g1, f1 = resources(t)
	}
	t.Logf("%d clients, youngest %s, goroutines %d -> %d, FDs %d -> %d", clients, strings.TrimSpace(mustRun(t, dir, "svnlook", "youngest", "repo")), g0, g1, f0, f1)
	if g1 > g0 || f1 > f0 {
		buf := make([]byte, 64<<10)
		n := runtime.Stack(buf, true)
		t.Errorf("resources grew after shutdown:\n%s", buf[:n])
	}
}

func exercise(ctx context.Context, dir, url string, i int, until time.Time) error {
	wc := fmt.Sprintf("wc%d", i)
	file := fmt.Sprintf("%s/f%d", wc, i)
	svn := func(args ...string) error {
		_, err := command(ctx, dir, "svn", append([]string{"--non-interactive", "--no-auth-cache", "--username", "alice", "--password", "secret"}, args...)...)
		return err
	}
	if err := svn("checkout", url, wc); err != nil {
		return err
	}
	for n := 0; n < 2 || time.Now().Before(until); n++ {
		if err := svn("update", wc); err != nil {
			return err
		}
		if err := svn("lock", file); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(strconv.Itoa(n)), 0o600); err != nil {
			return err
		}
		if err := svn("commit", file, "-m", "change"); err != nil {
			return err
		}
		if err := svn("log", "-l", "2", url); err != nil {
			return err
		}
	}
	return nil
}
