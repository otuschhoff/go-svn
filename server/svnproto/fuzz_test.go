package svnproto

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
)

const (
	maxProtoFuzzInputBytes = 32 << 10
	connectionPanicErrText = "svnproto: connection panic"
)

type protoLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *protoLogCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *protoLogCapture) Drain() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.buf.String()
	l.buf.Reset()
	return s
}

type duplexBuffer struct {
	io.Reader
	out bytes.Buffer
}

func (d *duplexBuffer) Write(p []byte) (int, error) {
	return d.out.Write(p)
}

func setupSVNProtoFuzzFixture(tb testing.TB) string {
	tb.Helper()
	ctx := tb.Context()
	parentDir := tb.TempDir()
	repoDir := filepath.Join(parentDir, "basic")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		tb.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		_ = repo.Close()
		tb.Fatal(err)
	}
	if err := repo.Load(ctx, bytes.NewReader(raw), repos.LoadOptions{}); err != nil {
		_ = repo.Close()
		tb.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		tb.Fatal(err)
	}
	confDir := filepath.Join(repoDir, "conf")
	if err := os.WriteFile(filepath.Join(confDir, "svnserve.conf"), []byte("[general]\nanon-access = read\nauth-access = write\npassword-db = passwd\nauthz-db = authz\n"), 0o600); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "passwd"), []byte("[users]\nalice = secret\n"), 0o600); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "authz"), []byte("[/]\n* = r\nalice = rw\n[/trunk/run.sh]\n* =\nalice = r\n"), 0o600); err != nil {
		tb.Fatal(err)
	}
	return parentDir
}

// FuzzSVNProtoWire fuzzes raw ra_svn wire streams directly through
// Server.ServeConn with bounded request/response sizes.
func FuzzSVNProtoWire(f *testing.F) {
	parentDir := setupSVNProtoFuzzFixture(f)
	const hello = "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 21:svn://localhost/basic 9:fuzz-wire ( ) ) "
	for _, seed := range []string{
		hello + "( ANONYMOUS ( 0: ) ) ( get-latest-rev ( ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( get-file ( 16:trunk/README.txt ( 4 ) true true false ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( get-locations ( 16:trunk/README.txt 4 ( 1 2 3 4 ) ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( get-location-segments ( 16:trunk/README.txt 4 ( 4 ) ( 1 ) ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( get-file-revs ( 16:trunk/README.txt ( 1 ) ( 4 ) false ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( replay ( 4 0 true ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( replay-range ( 1 4 0 true ) ) ",
		hello + "( ANONYMOUS ( 0: ) ) ( list ( 5:trunk ( 4 ) infinity ( kind size ) ( ) ) ) ",
	} {
		f.Add([]byte(seed))
	}

	var logCap protoLogCapture
	srv := &Server{
		Locator:         server.Locator{Root: parentDir},
		Logger:          slog.New(slog.NewTextHandler(&logCap, nil)),
		ReadOnly:        true,
		MaxRequestSize:  64 << 10,
		MaxResponseSize: 256 << 10,
		MaxAuthAttempts: 2,
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxProtoFuzzInputBytes {
			raw = raw[:maxProtoFuzzInputBytes]
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		rw := &duplexBuffer{Reader: bytes.NewReader(raw)}
		err := srv.ServeConn(ctx, rw, "")
		logs := logCap.Drain()
		if (err != nil && err.Error() == connectionPanicErrText) || hasEditPeerPanicLog(logs) {
			t.Fatalf("ServeConn panic: err=%v logs=%s", err, logs)
		}
	})
}

func hasEditPeerPanicLog(logs string) bool {
	return strings.Contains(logs, connectionPanicErrText) ||
		strings.Contains(logs, "svnproto: panic ") ||
		strings.Contains(logs, "panic in edit peer status read")
}

// FuzzSVNProtoCommands translates compact fuzz seeds into valid ra_svn v2
// handshakes followed by multi-command pipelines so deep command, report,
// history, and replay handlers execute at high throughput without lexer stalls.
func FuzzSVNProtoCommands(f *testing.F) {
	parentDir := setupSVNProtoFuzzFixture(f)
	f.Add([]byte{0, 1, 2, 3, 4, 5}, "trunk/README.txt")
	f.Add([]byte{6, 7, 8, 9, 10}, "../escape\x00bad")
	f.Add([]byte{11, 12, 13, 0}, "trunk")

	var cmdLogCap protoLogCapture
	srv := &Server{
		Locator:         server.Locator{Root: parentDir},
		Logger:          slog.New(slog.NewTextHandler(&cmdLogCap, nil)),
		ReadOnly:        true,
		MaxRequestSize:  64 << 10,
		MaxResponseSize: 256 << 10,
	}

	f.Fuzz(func(t *testing.T, ops []byte, argPath string) {
		if len(ops) > 16 {
			ops = ops[:16]
		}
		if len(argPath) > 256 {
			argPath = argPath[:256]
		}
		var wire strings.Builder
		wire.WriteString("( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 21:svn://localhost/basic 8:fuzz-cmd ( ) ) ( EXTERNAL ( 0: ) ) ")
		pathToken := fmt.Sprintf("%d:%s", len(argPath), argPath)
		for _, op := range ops {
			switch op % 14 {
			case 0:
				wire.WriteString("( get-latest-rev ( ) ) ")
			case 1:
				fmt.Fprintf(&wire, "( check-path ( %s ( 4 ) ) ) ", pathToken)
			case 2:
				fmt.Fprintf(&wire, "( stat ( %s ( 4 ) ) ) ", pathToken)
			case 3:
				fmt.Fprintf(&wire, "( get-file ( %s ( 4 ) true true false ) ) ", pathToken)
			case 4:
				fmt.Fprintf(&wire, "( get-dir ( %s ( 4 ) true true ( kind size created-rev ) ) ) ", pathToken)
			case 5:
				fmt.Fprintf(&wire, "( get-iprops ( %s ( 4 ) ) ) ", pathToken)
			case 6:
				fmt.Fprintf(&wire, "( get-lock ( %s ) ) ", pathToken)
			case 7:
				fmt.Fprintf(&wire, "( get-locks ( %s ( infinity ) ) ) ", pathToken)
			case 8:
				fmt.Fprintf(&wire, "( log ( ( %s ) ( 4 ) ( 0 ) true false 5 false revprops ( 7:svn:log ) ) ) ", pathToken)
			case 9:
				fmt.Fprintf(&wire, "( get-locations ( %s 4 ( 1 4 ) ) ) ", pathToken)
			case 10:
				fmt.Fprintf(&wire, "( get-location-segments ( %s 4 ( 4 ) ( 1 ) ) ) ", pathToken)
			case 11:
				fmt.Fprintf(&wire, "( get-mergeinfo ( ( %s ) ( 4 ) explicit false ) ) ", pathToken)
			case 12:
				fmt.Fprintf(&wire, "( status ( %s true ( 4 ) infinity ) ) ( set-path ( 0: 4 false ( ) infinity ) ) ( finish-report ( ) ) ( success ( ) ) ", pathToken)
			case 13:
				wire.WriteString("( replay ( 4 0 true ) ) ( success ( ) ) ")
			}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		rw := &duplexBuffer{Reader: strings.NewReader(wire.String())}
		err := srv.ServeConn(ctx, rw, "alice")
		logs := cmdLogCap.Drain()
		if (err != nil && err.Error() == connectionPanicErrText) || hasEditPeerPanicLog(logs) {
			t.Fatalf("ServeConn panic: err=%v logs=%s", err, logs)
		}
	})
}
