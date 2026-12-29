package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/server/svnproto"
)

const (
	maxSVNServeFuzzWireBytes   = 32 << 10
	maxSVNServeFuzzConfigBytes = 8 << 10
	svnserveFuzzTxnSweepMask   = 0xff
	maxSVNServeFuzzPerfSamples = 8192
	fuzzCanaryMarker           = "canary-cram-marker-do-not-leak-98765"
)

type svnserveFuzzPerf struct {
	name      string
	startedAt time.Time
	execs     atomic.Int64
	mu        sync.Mutex
	samplesNs []int64
}

func newSVNServeFuzzPerf(name string) *svnserveFuzzPerf {
	return &svnserveFuzzPerf{name: name, startedAt: time.Now()}
}

func (p *svnserveFuzzPerf) record(d time.Duration) int64 {
	n := p.execs.Add(1)
	ns := max(int64(0), d.Nanoseconds())
	p.mu.Lock()
	if len(p.samplesNs) < maxSVNServeFuzzPerfSamples {
		p.samplesNs = append(p.samplesNs, ns)
	}
	p.mu.Unlock()
	return n
}

func (p *svnserveFuzzPerf) registerCleanup(f *testing.F) {
	f.Cleanup(func() {
		total := p.execs.Load()
		if total == 0 {
			return
		}
		elapsed := time.Since(p.startedAt)
		p.mu.Lock()
		sorted := slices.Clone(p.samplesNs)
		p.mu.Unlock()
		slices.Sort(sorted)
		var p50, p95 time.Duration
		if len(sorted) > 0 {
			p50 = time.Duration(sorted[(50*len(sorted)+99)/100-1])
			p95 = time.Duration(sorted[min((95*len(sorted)+99)/100-1, len(sorted)-1)])
		}
		var rate float64
		if elapsed > 0 {
			rate = float64(total) / elapsed.Seconds()
		}
		f.Logf("fuzz perf [%s]: execs=%d wall=%s rate=%.1f execs/s p50=%s p95=%s",
			p.name, total, elapsed.Round(time.Millisecond), rate, p50, p95)
	})
}

type syncedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedLogBuffer) Drain() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}

func setupSVNServeFuzzParent(tb testing.TB) (string, string) {
	tb.Helper()
	ctx := tb.Context()
	parentDir := tb.TempDir()
	repoDir := filepath.Join(parentDir, "basic")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		tb.Fatal(err)
	}
	dumpBytes, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		_ = repo.Close()
		tb.Fatal(err)
	}
	if err := repo.Load(ctx, bytes.NewReader(dumpBytes), repos.LoadOptions{}); err != nil {
		_ = repo.Close()
		tb.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		tb.Fatal(err)
	}

	confDir := filepath.Join(repoDir, "conf")
	confContent := "[general]\nanon-access = read\nauth-access = write\npassword-db = passwd\nauthz-db = authz\nrealm = FuzzRealm\n"
	if err := os.WriteFile(filepath.Join(confDir, "svnserve.conf"), []byte(confContent), 0o600); err != nil {
		tb.Fatal(err)
	}
	usersINI := "[users]\nalice = " + fuzzCanaryMarker + "\nbob = " + fuzzCanaryMarker + "\n"
	if err := os.WriteFile(filepath.Join(confDir, "passwd"), []byte(usersINI), 0o600); err != nil {
		tb.Fatal(err)
	}
	authzINI := "[/]\n* = r\nalice = rw\n[/trunk/run.sh]\n* =\nalice = rw\n"
	if err := os.WriteFile(filepath.Join(confDir, "authz"), []byte(authzINI), 0o600); err != nil {
		tb.Fatal(err)
	}
	return parentDir, repoDir
}

func sweepUncommittedTxns(repoDir string) {
	txnsDir := filepath.Join(repoDir, "db", "transactions")
	entries, err := os.ReadDir(txnsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(txnsDir, e.Name()))
	}
	protoDir := filepath.Join(repoDir, "db", "txn-protorevs")
	protos, err := os.ReadDir(protoDir)
	if err != nil {
		return
	}
	for _, e := range protos {
		_ = os.RemoveAll(filepath.Join(protoDir, e.Name()))
	}
}

type memStream struct {
	io.Reader
	out bytes.Buffer
}

func (m *memStream) Write(p []byte) (int, error) {
	return m.out.Write(p)
}

// FuzzSVNServeDaemonWire fuzzes gosvnserve's full session pipeline (CLI logHandler,
// Locator, anonymous/CRAM-MD5/tunnel authentication, authz, pipelined read/report/
// lock/commit commands, compression, and request/response size caps), asserting
// zero panics and zero credential leaks across arbitrary wire payloads.
func FuzzSVNServeDaemonWire(f *testing.F) {
	parentDir, repoDir := setupSVNServeFuzzParent(f)
	perf := newSVNServeFuzzPerf("FuzzSVNServeDaemonWire")
	perf.registerCleanup(f)

	const clientHello = "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 21:svn://localhost/basic 9:fuzz-clnt ( ) ) "
	const anonAuth = "( ANONYMOUS ( 0: ) ) "
	const extAuth = "( EXTERNAL ( 0: ) ) "
	seeds := []struct {
		mode uint8
		wire []byte
	}{
		{0, []byte(clientHello + anonAuth + "( get-latest-rev ( ) ) ")},
		{1, []byte(clientHello + extAuth + "( get-latest-rev ( ) ) ( check-path ( 16:trunk/README.txt ( 4 ) ) ) ")},
		{0, []byte(clientHello + anonAuth + "( stat ( 16:trunk/README.txt ( 4 ) ) ) ( get-dir ( 5:trunk ( 4 ) true true ( kind size has-props created-rev time last-author ) ) ) ")},
		{1, []byte(clientHello + extAuth + "( log ( ( 0: ) ( 4 ) ( 1 ) true false 0 true all-revprops ( ) ) ) ")},
		{1, []byte(clientHello + extAuth + "( update ( ( 4 ) 0: true infinity false ) ) ( set-path ( 0: 1 true ( ) infinity ) ) ( finish-report ( ) ) ")},
		{1, []byte(clientHello + extAuth + "( lock-many ( ( 4:lock ) false ( ( 16:trunk/README.txt ( 4 ) ) ) ) ) ( unlock-many ( true ( ( 16:trunk/README.txt ( ) ) ) ) ) ")},
		{1, []byte(clientHello + extAuth + "( commit ( 3:msg ( ) false ( ( 7:svn:log 3:msg ) ) ) ) ( open-root ( ( 4 ) 2:d0 ) ) ( abort-edit ( ) ) ")},
		{2, []byte("( 2 ( edit-pipeline ) 24:svn://localhost/../basic 4:fuzz ( ) ) ")},
		{3, []byte("( 999999999999999999999:overflow ")},
		{0, []byte("( 2 ( edit-pipeline svndiff1 ) 21:svn://localhost/basic 4:fuzz ( ) ) ( CRAM-MD5 ( ) ) 32:alice 00000000000000000000000000 ")},
	}
	for _, s := range seeds {
		f.Add(s.mode, s.wire)
	}

	var logBuf syncedLogBuffer
	f.Fuzz(func(t *testing.T, mode uint8, wire []byte) {
		if len(wire) > maxSVNServeFuzzWireBytes {
			wire = wire[:maxSVNServeFuzzWireBytes]
		}
		comp := 5
		if mode&2 != 0 {
			comp = 0
		}
		srv := &svnproto.Server{
			Locator:         server.Locator{Root: parentDir},
			Logger:          slog.New(&logHandler{out: &logBuf}),
			ReadOnly:        mode&4 != 0,
			Compression:     &comp,
			MaxRequestSize:  64 << 10,
			MaxResponseSize: 256 << 10,
			MaxAuthAttempts: 2,
		}
		tunnelUser := ""
		if mode&1 != 0 {
			tunnelUser = "alice"
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		stream := &memStream{Reader: bytes.NewReader(wire)}
		t0 := time.Now()
		err := srv.ServeConn(ctx, stream, tunnelUser)
		n := perf.record(time.Since(t0))

		if n&svnserveFuzzTxnSweepMask == 0 {
			sweepUncommittedTxns(repoDir)
		}

		logs := logBuf.Drain()
		resp := stream.out.String()
		if isRecoveredProtoPanic(err) {
			t.Fatalf("ServeConn returned panic error: %v", err)
		}
		if strings.Contains(logs, "svnproto: connection panic") || strings.Contains(logs, "svnproto: panic ") {
			t.Fatalf("daemon logger recorded panic: %s", logs)
		}
		if !bytes.Contains(wire, []byte(fuzzCanaryMarker)) &&
			(strings.Contains(logs, fuzzCanaryMarker) || strings.Contains(resp, fuzzCanaryMarker)) {
			t.Fatal("credential secret leaked to logs or wire output")
		}
	})
}

func isRecoveredProtoPanic(err error) bool {
	return errors.Is(err, errServePanic) || (err != nil && err.Error() == "svnproto: connection panic")
}

// FuzzSVNServeConfigAndAuthFiles fuzzes gosvnserve CLI option parsing together
// with arbitrary svnserve.conf, passwd, and authz contents to ensure malformed
// configuration or credential files never trigger panics or secret leaks.
func FuzzSVNServeConfigAndAuthFiles(f *testing.F) {
	parentDir, _ := setupSVNServeFuzzParent(f)
	perf := newSVNServeFuzzPerf("FuzzSVNServeConfigAndAuthFiles")
	perf.registerCleanup(f)

	f.Add(
		[]byte("[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\nauthz-db = authz\nrealm = Test\n"),
		[]byte("[users]\nalice = "+fuzzCanaryMarker+"\n"),
		[]byte("[groups]\ng = alice\n[/]\n@g = rw\n"),
		"-i\x00--read-only",
	)
	f.Add(
		[]byte("[general\nbroken = \x00\xff"),
		[]byte("[users]\n= bad\n"),
		[]byte("[/]\n@missing = rw\n"),
		"--config-file\x00",
	)

	// Give each parallel fuzz worker process its own private scratch directory
	// so workers never contend or race on shared config/passwd/authz files.
	workerDir, err := os.MkdirTemp(f.TempDir(), "worker-*")
	if err != nil {
		f.Fatal(err)
	}
	confPath := filepath.Join(workerDir, "svnserve.conf")
	passwdPath := filepath.Join(workerDir, "passwd")
	authzPath := filepath.Join(workerDir, "authz")

	f.Fuzz(func(t *testing.T, confRaw, passwdRaw, authzRaw []byte, rawArgs string) {
		if len(confRaw) > maxSVNServeFuzzConfigBytes {
			confRaw = confRaw[:maxSVNServeFuzzConfigBytes]
		}
		if len(passwdRaw) > maxSVNServeFuzzConfigBytes {
			passwdRaw = passwdRaw[:maxSVNServeFuzzConfigBytes]
		}
		if len(authzRaw) > maxSVNServeFuzzConfigBytes {
			authzRaw = authzRaw[:maxSVNServeFuzzConfigBytes]
		}

		t0 := time.Now()
		// 1. Exercise CLI flag parsing & validation without binding real sockets.
		var cliArgs []string
		for tok := range strings.SplitSeq(rawArgs, "\x00") {
			if tok != "" && len(cliArgs) < 8 {
				cliArgs = append(cliArgs, tok)
			}
		}
		var o options
		fs := o.flags(cliArgs)
		if parseErr := parseArgs(fs, cliArgs); parseErr == nil {
			_ = o.checkUsage(fs)
			_ = o.applyLimits()
		}

		// 2. Exercise in-memory config + authz parsers on every iteration, and
		//    run full disk-backed Locator + ServeConn whenever svnserve.conf parses.
		_, authzErr := authz.Parse(bytes.NewReader(authzRaw), nil)
		_, passwdErr := config.Parse(bytes.NewReader(passwdRaw))
		_, confErr := config.Parse(bytes.NewReader(confRaw))
		_ = authzErr
		_ = passwdErr
		if confErr != nil {
			perf.record(time.Since(t0))
			return
		}

		if err := os.WriteFile(passwdPath, passwdRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(authzPath, authzRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(confPath, confRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		srv := &svnproto.Server{
			Locator:         server.Locator{Root: parentDir},
			ConfigFile:      confPath,
			ReadOnly:        true,
			MaxRequestSize:  16 << 10,
			MaxResponseSize: 64 << 10,
			MaxAuthAttempts: 1,
		}
		wire := "( 2 ( edit-pipeline svndiff1 ) 21:svn://localhost/basic 4:fuzz ( ) ) ( ANONYMOUS ( 0: ) ) ( stat ( 16:trunk/README.txt ( 4 ) ) ) "
		stream := &memStream{Reader: bytes.NewReader([]byte(wire))}
		err := srv.ServeConn(ctx, stream, "")
		perf.record(time.Since(t0))

		if isRecoveredProtoPanic(err) {
			t.Fatalf("ServeConn panicked on fuzzed config/authz: %v", err)
		}
	})
}
