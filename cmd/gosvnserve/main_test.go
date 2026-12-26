package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/svnproto"
)

func TestTimeoutFlags(t *testing.T) {
	if run(t.Context(), []string{"--handshake-timeout=1s", "--idle-timeout=1m", "--write-timeout=5s", "--max-auth-attempts=3", "-h"}, nil, io.Discard, io.Discard) != 0 {
		t.Fatal("limits rejected")
	}
}

func TestClientLimit(t *testing.T) {
	for args, want := range map[string]int{
		"-d": 0, "-d -T": 256, "-d --single-thread": 1, "-d --max-threads=5": 5, "-d --max-threads=0": 1, "-d -T --max-threads=5": 5,
	} {
		var o options
		f := o.flags(strings.Fields(args))
		if err := errors.Join(f.Parse(strings.Fields(args)), o.checkUsage(f), o.applyLimits()); err != nil {
			t.Fatal(err)
		}
		if got := o.server.MaxConnections; got != want {
			t.Errorf("%s: limit %d, want %d", args, got, want)
		}
	}
}

func TestServiceOption(t *testing.T) {
	var out, stderr bytes.Buffer
	windows := runtime.GOOS == "windows"
	if run(t.Context(), []string{"--help"}, nil, &out, &stderr) != 0 || strings.Contains(out.String(), "--service") != windows {
		t.Fatalf("usage: %s", &out)
	}
	want := "invalid option: --service\nType 'gosvnserve --help' for usage."
	if windows {
		want = "The --service flag is only valid if the process is started by the Service Control Manager."
	}
	if run(t.Context(), []string{"--service", "-r", t.TempDir()}, nil, io.Discard, &stderr) != 1 || stderr.String() != "gosvnserve: "+want+"\n" {
		t.Fatalf("service: %q", stderr.String())
	}
	stderr.Reset()
	reason := "invalid option"
	if windows {
		reason = "erroneous argument"
	}
	if run(t.Context(), []string{"--service=false"}, nil, io.Discard, &stderr) != 1 || stderr.String() != "gosvnserve: "+reason+": --service=false\nType 'gosvnserve --help' for usage.\n" {
		t.Fatalf("argument: %q", stderr.String())
	}
	if windows {
		stderr.Reset()
		if run(t.Context(), []string{"--service", "-d"}, nil, io.Discard, &stderr) != 1 || stderr.String() != "You must specify exactly one of -d, -i, -t, --service or -X.\nType 'gosvnserve --help' for usage.\n" {
			t.Fatalf("conflict: %s", &stderr)
		}
	}
}

func TestOptions(t *testing.T) {
	for _, args := range [][]string{nil, {"-i", "-d"}, {"-i", "--tunnel-user", "alice"}, {"-t", "--tunnel-user="}, {"-i", "--config-file="}, {"-i", "-M", "-1"}, {"-i", "--memory-cache-size", "bad"}, {"-i", "--max-request-size", "-1"}, {"-i", "-T", "--single-thread"}, {"-d", "--listen-port", "-1"}, {"-d", "--listen-port", "70000"}} {
		if run(t.Context(), args, strings.NewReader(""), io.Discard, io.Discard) == 0 {
			t.Errorf("accepted %v", args)
		}
	}
	for _, arg := range []string{"-h", "--version"} {
		var out bytes.Buffer
		if run(t.Context(), []string{arg}, nil, &out, io.Discard) != 0 || !strings.Contains(out.String(), "gosvnserve") {
			t.Errorf("%s: %s", arg, &out)
		}
	}
}

func TestInetdReadOnly(t *testing.T) {
	root := t.TempDir()
	if _, err := repos.Create(t.Context(), filepath.Join(root, "repo"), repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg, log := filepath.Join(root, "config"), filepath.Join(root, "log")
	if err := os.WriteFile(cfg, []byte("[general]\nanon-access = write\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := "( 2 ( edit-pipeline svndiff1 ) 12:svn://h/repo ) ( ANONYMOUS ( ) ) ( get-latest-rev ( ) ) ( commit ( 3:msg ) ) "
	var out, stderr bytes.Buffer
	if run(t.Context(), []string{"--inetd", "-r", root, "--config-file", cfg, "--log-file", log, "-R", "-c", "0", "-M", "2", "--cache-txdeltas", "no", "--cache-fulltexts", "yes", "--cache-revprops", "on", "--cache-nodeprops", "off", "--block-read", "1"}, strings.NewReader(input), &out, &stderr) != 0 {
		t.Fatal(stderr.String())
	}
	if strings.Contains(out.String(), "svndiff") || !strings.Contains(out.String(), "( success ( 0 ) ) ( failure ( ( 170001 ") {
		t.Fatal(out.String())
	}
	data, err := os.ReadFile(log) //nolint:gosec // Log file below t.TempDir().
	if err != nil || !strings.Contains(string(data), "Z - - repo get-latest-rev\n") || !strings.Contains(string(data), "ERR - 0 170001 ") {
		t.Fatalf("%s: %v", data, err)
	}
}

func TestListenOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	l, err := listen(ctx, "[::1]", 0, false)
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	defer func() { _ = l.Close() }() // Usually closed after the only connection.
	done := make(chan error, 1)
	go func() { done <- serveConnections(ctx, &svnproto.Server{}, l, true, "", nil, nil) }()
	conn, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err = conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [10]byte
	n, err := io.ReadFull(conn, buf[:])
	if err != nil || !strings.HasPrefix(string(buf[:n]), "( success ") {
		t.Fatalf("%q: %v", buf[:n], err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
		t.Logf("connection ended: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
