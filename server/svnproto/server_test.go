package svnproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

func newServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	if _, err := repos.Create(t.Context(), filepath.Join(root, "repo"), repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return &Server{Locator: server.Locator{Root: root}}
}

func configure(t *testing.T, s *Server, config, passwd string) {
	t.Helper()
	for name, data := range map[string]string{"svnserve.conf": "[general]\n" + config, "authz": "[repo:/]\n* =\n", "passwd": passwd} {
		if err := os.WriteFile(filepath.Join(s.Locator.Root, "repo", "conf", name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLockMissingHEAD(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	const root = "svn://localhost/repo"
	session, err := ralocal.NewSession(repo, root, root)
	if err != nil {
		t.Fatal(err)
	}
	c := connection{session: session, root: root}
	err = repo.LockMany(ctx, "", map[string]svn.Revnum{"gone": 0}, "alice", "", false, func(name string, _ *svn.Lock, e error) error {
		got := c.lockError(ctx, name, 0, errors.Join(e))
		if !errors.Is(got, svn.ErrFSOutOfDate) || !strings.Contains(got.Error(), "Path '/gone' doesn't exist in HEAD revision") {
			t.Fatalf("lock: %v", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestClientShutdown(t *testing.T) {
	s := newServer(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	defer func() {
		if stopErr := s.Shutdown(ctx); stopErr != nil {
			t.Errorf("shutdown: %v", stopErr)
		}
	}()
	url := "svn://" + l.Addr().String() + "/repo"
	session, _, err := ra.Open(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	if err = session.Reparent(ctx, url+"/trunk"); err != nil {
		t.Fatal(err)
	}
	if rev, err := session.LatestRevision(ctx); err != nil || rev != 0 {
		t.Fatalf("latest %d: %v", rev, err)
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrServerClosed) {
		t.Fatal(err)
	}
	if _, err := session.LatestRevision(ctx); err == nil {
		t.Fatal("connection still active")
	}
}

func TestResponseLimit(t *testing.T) {
	s := newServer(t)
	s.MaxResponseSize = 32
	var out bytes.Buffer
	err := s.ServeConn(t.Context(), &out, "")
	if !errors.Is(err, svn.ErrRASvnResponseSize) || out.Len() > 32 {
		t.Fatalf("greeting wrote %d bytes: %v", out.Len(), err)
	}
}

func TestCommandLogCode(t *testing.T) {
	var log bytes.Buffer
	s := newServer(t)
	s.Logger = slog.New(slog.NewTextHandler(&log, nil))
	input := hello + "( ANONYMOUS ( ) ) ( reparent ( 13:svn://h/other ) ) ( get-latest-rev ( ) ) "
	if err := s.ServeConn(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader(input), io.Discard}, ""); err != nil {
		t.Fatal(err)
	}
	for cmd, code := range map[string]string{"reparent": "170000", "get-latest-rev": "0"} {
		_, tail, ok := strings.Cut(log.String(), "msg="+cmd+" ")
		line, _, _ := strings.Cut(tail, "\n")
		if !ok || !strings.HasSuffix(line, "apr_err="+code) {
			t.Error(log.String())
		}
	}
}

func TestIllegalURLOmitsAmbiguousCredentials(t *testing.T) {
	c := &connection{root: "svn://h/repo"}
	for _, bad := range []string{
		"svn://alice:s3cr?et@other/repo",
		"svn://alice:s3cr#et@other/repo",
		"http://al?ice:s3cr3t@other/repo",
	} {
		err := c.illegalURL(bad)
		if !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), "s3cr") {
			t.Fatalf("illegalURL(%q) = %v, want ErrRAIllegalURL without password", bad, err)
		}
	}

	// End-to-end reparent failure on the wire must not echo ambiguous passwords.
	s := newServer(t)
	badURL := "svn://alice:s3cr?et@other/repo"
	var out bytes.Buffer
	input := fmt.Sprintf("%s( ANONYMOUS ( ) ) ( reparent ( %d:%s ) ) ", hello, len(badURL), badURL)
	if err := s.ServeConn(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader(input), &out}, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "s3cr") {
		t.Fatalf("reparent wire response leaked password: %q", out.String())
	}
}

func TestPipe(t *testing.T) {
	s := newServer(t)
	client, peer := net.Pipe()
	defer testutil.Close(t, client)
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ServeConn(ctx, peer, "alice") }()
	r := rasvn.NewReader(client)
	read := func(word string) rasvn.Item {
		t.Helper()
		v, err := r.Decode()
		if err != nil || len(v.List) != 2 || v.List[0].Word != word {
			t.Fatalf("%s: %v %v", word, v, err)
		}
		return v.List[1]
	}
	send := func(input string) {
		t.Helper()
		if _, err := io.WriteString(client, input); err != nil {
			t.Fatal(err)
		}
	}
	read("success")
	send("( 2 ( edit-pipeline ) 12:svn://h/repo ) ")
	if got := read("success").List[0].List; len(got) != 2 || got[1].Word != "EXTERNAL" {
		t.Fatal(got)
	}
	send("( EXTERNAL ( 5:Alice ) ) ")
	read("failure")
	send("( EXTERNAL ( 5:alice ) ) ")
	read("success")
	read("success")
	send("( bogus ( ) ) ")
	if got := read("failure").List[0].List[0].Number; got != 210001 {
		t.Fatal(got)
	}
	send("( get-latest-rev ( ) ) ")
	read("success")
	read("success")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestWrappedEditorFailure(t *testing.T) {
	var buf bytes.Buffer
	c := connection{writer: rasvn.NewWriter(&buf)}
	peer := svn.Wrap(2, "stream", svn.NewError(2, "temp"))
	if err := c.failure(fmt.Errorf("write svndiff window: %w", peer)); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "( failure ( ( 2 6:stream 0: 0 ) ( 2 4:temp 0: 0 ) ) ) " {
		t.Fatal(got)
	}
}

func TestFailure(t *testing.T) {
	var buf bytes.Buffer
	c := connection{writer: rasvn.NewWriter(&buf)}
	if err := c.failure(svn.Wrap(svn.ErrRAIllegalURL, "bad", svn.NewError(svn.ErrRANotAuthorized, "no"))); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "( failure ( ( 170000 3:bad 0: 0 ) ( 170001 2:no 0: 0 ) ) ) " {
		t.Fatal(got)
	}
}

type panicStream struct{ closed bool }

func (*panicStream) Read([]byte) (int, error)    { panic("secret") }
func (*panicStream) Write(p []byte) (int, error) { return len(p), nil }
func (p *panicStream) Close() error              { p.closed = true; return nil }
func TestPanic(t *testing.T) {
	var buf bytes.Buffer
	s := Server{Logger: slog.New(slog.NewTextHandler(&buf, nil))}
	p := new(panicStream)
	if err := s.ServeConn(t.Context(), p, ""); err == nil || !p.closed || !strings.Contains(buf.String(), "panic") || strings.Contains(buf.String(), "secret") {
		t.Fatalf("%v %v %s", err, p, buf.String())
	}
}

func TestRootCopyPermissions(t *testing.T) {
	for _, rules := range []string{"alice =\n* = rw", "* = rw\nalice ="} {
		db, err := authz.Parse(strings.NewReader("[/]\n"+rules+"\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		check := permissions(&server.RepoConfig{AuthAccess: server.WriteAccess, Authz: db}, "repo", "alice")
		if ok, err := check(t.Context(), "/", false, true); err != nil || !ok {
			t.Fatalf("root copy: %t %v", ok, err)
		}
	}
}

func TestPermissions(t *testing.T) {
	db, err := authz.Parse(strings.NewReader("[repo:/]\n* = rw\n[repo:/private]\n* =\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	check := permissions(&server.RepoConfig{AnonAccess: server.ReadAccess, Authz: db}, "repo", "")
	for _, tc := range []struct {
		path                   string
		write, recursive, want bool
	}{{"/", false, false, true}, {"/", true, false, false}, {"/private", false, false, false}, {"/private", false, true, false}} {
		if ok, err := check(t.Context(), tc.path, tc.write, tc.recursive); err != nil || ok != tc.want {
			t.Fatalf("%+v: %t %v", tc, ok, err)
		}
	}
}

func TestLargeLockMany(t *testing.T) {
	var input strings.Builder
	input.WriteString(hello + "( EXTERNAL ( ) ) ( lock-many ( ( ) false ( ")
	for i := range 5000 {
		fmt.Fprintf(&input, "( 5:%05d ( ) ) ", i)
	}
	input.WriteString(") ) ) ")
	c := connection{reader: rasvn.NewLimitedReader(strings.NewReader(input.String()), 1<<20), writer: rasvn.NewWriter(io.Discard), tunnelUser: "alice"}
	if err := c.handshake(t.Context(), newServer(t)); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	if err := c.commands(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestHandshakeStringLimit(t *testing.T) {
	c := connection{reader: rasvn.NewReader(strings.NewReader("( 2 ( ) 70000:" + strings.Repeat("a", 70000) + " ) ")), writer: rasvn.NewWriter(io.Discard)}
	if err := c.handshake(t.Context(), newServer(t)); !errors.Is(err, svn.ErrRASvnMalformedData) {
		t.Fatal(err)
	}
}

func TestDriveIdleTimeout(t *testing.T) {
	server, client := net.Pipe()
	defer testutil.Close(t, client)
	defer testutil.Close(t, server)
	c := timedConn{Conn: server, idle: 200 * time.Millisecond}
	peer := editPeer{c: &connection{reader: rasvn.NewReader(&c), writer: rasvn.NewWriter(&c)}}
	go func() { _, _ = io.Copy(io.Discard, client) }() // Ends when the pipe closes.
	block := make([]byte, 64<<10)
	for range 16 {
		if err := peer.pending(); err != nil {
			t.Fatalf("active drive: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
		if err := peer.c.reply("w(cs)", "textdelta-chunk", "f", block); err != nil {
			t.Fatal(err)
		}
	}
	if err := peer.pending(); err != nil {
		t.Fatal(err)
	}
	if err := client.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, "( success ( ) ) "); err != nil {
		t.Fatal(err)
	}
	if err := peer.finish(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestServerBaseContextCancellation(t *testing.T) {
	baseCtx, cancelBase := context.WithCancel(t.Context())
	defer cancelBase()

	srv := newServer(t)
	srv.BaseContext = func(net.Listener) context.Context { return baseCtx }
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 64)
	if _, readErr := conn.Read(buf); readErr != nil {
		t.Fatal(readErr)
	}
	cancelBase()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, readAfterCancel := io.ReadAll(conn)
	if readAfterCancel != nil && !errors.Is(readAfterCancel, net.ErrClosed) {
		t.Fatalf("expected connection to close when BaseContext cancels, got %v", readAfterCancel)
	}
	_ = srv.Shutdown(t.Context())
	if serveErr := <-serveDone; !errors.Is(serveErr, ErrServerClosed) {
		t.Fatalf("Serve error = %v, want ErrServerClosed", serveErr)
	}
}

func TestServerShutdownWhileMaxConnectionsSaturated(t *testing.T) {
	srv := newServer(t)
	srv.MaxConnections = 1
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 64)
	if _, readErr := conn.Read(buf); readErr != nil {
		t.Fatal(readErr)
	}

	shutdownCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown while MaxConnections saturated: %v", err)
	}
	if serveErr := <-serveDone; !errors.Is(serveErr, ErrServerClosed) {
		t.Fatalf("Serve error = %v, want ErrServerClosed", serveErr)
	}
}
