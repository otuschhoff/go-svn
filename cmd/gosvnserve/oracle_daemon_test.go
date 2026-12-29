package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svnsync"
)

func seedSvnserveBasicRepo(t testing.TB, parentDir, name string) *repos.Repository {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(parentDir, name)
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "repos", "basic.dump"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Load(ctx, bytes.NewReader(raw), repos.LoadOptions{}); err != nil {
		t.Fatalf("repos.Load basic.dump: %v", err)
	}
	return repo
}

func makeSimpleCallbacks(username, password string) *ra.Callbacks {
	cb := &ra.Callbacks{Config: config.New()}
	if username != "" || password != "" {
		cb.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
			return &auth.Credentials{Username: username, Password: password}, nil
		}
	}
	return cb
}

func commitSingleFileOverRA(ctx context.Context, sess ra.Session, relPath, logMsg string, payload []byte) (svn.Revnum, error) {
	var committed svn.Revnum
	ed, err := sess.GetCommitEditor(ctx, svn.Props{"svn:log": []byte(logMsg)}, nil, false, func(info *ra.CommitInfo) error {
		committed = info.Revision
		return nil
	})
	if err != nil {
		return svn.InvalidRevnum, err
	}
	root, err := ed.OpenRoot(ctx, svn.InvalidRevnum)
	if err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	fe, err := root.AddFile(ctx, relPath, nil)
	if err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	wh, err := fe.ApplyTextDelta(ctx, nil)
	if err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	sum, err := delta.SendContents(payload, wh)
	if err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	if err = fe.Close(ctx, &sum); err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	if err = root.Close(ctx); err != nil {
		_ = ed.AbortEdit(ctx)
		return svn.InvalidRevnum, err
	}
	if err = ed.CloseEdit(ctx); err != nil {
		return svn.InvalidRevnum, err
	}
	return committed, nil
}

// TestDaemonWireFramingModesCompressionAndLimits exercises compiled gosvnserve
// wire behavior across daemon (-d), listen-once (-X), inetd (-i), and SSH
// tunnel (-t --tunnel-user) modes, compression levels (-c 0 vs -c 9),
// --read-only (-R), --max-request-size, and --max-auth-attempts.
func TestDaemonWireFramingModesCompressionAndLimits(t *testing.T) {
	binPath := servers.BuildGosvnserveBinary(t)
	perf := testutil.NewParityPerfTracker("gosvnserve-daemon-wire", "ralocal", "gosvnserve")
	perf.AttachCleanup(t)
	ctx := t.Context()

	// 1. Verify compression levels -c 0 (uncompressed svndiff) and -c 9 (zlib)
	//    round-trip commits and reads accurately, plus --max-request-size=1
	//    rejects >1 MiB wire frames without crashing the daemon.
	for _, comp := range []int{0, 9} {
		parentDir := t.TempDir()
		seedSvnserveBasicRepo(t, parentDir, "basic")
		lvl := comp
		srv, _ := servers.StartGosvnserve(t, binPath, parentDir, servers.SvnserveSuiteOptions{
			AnonymousAccess:     servers.AccessNone,
			AuthenticatedAccess: servers.AccessWrite,
			Users:               map[string]string{"alice": "secret"},
			CompressionLevel:    &lvl,
			MaxRequestMiB:       1,
			MaxAuthAttempts:     2,
			Perf:                perf,
		})

		t0 := time.Now()
		sess, _, err := ra.Open(ctx, srv.URL+"/basic", makeSimpleCallbacks("alice", "secret"))
		if err != nil {
			srv.Close()
			t.Fatalf("ra.Open(c=%d): %v", comp, err)
		}
		payload := bytes.Repeat([]byte("compressible-svnserve-payload-line\n"), 600)
		fileRel := fmt.Sprintf("trunk/comp-%d.txt", comp)
		newRev, err := commitSingleFileOverRA(ctx, sess, fileRel, "compression test", payload)
		if err != nil || newRev != 5 {
			_ = sess.Close()
			srv.Close()
			t.Fatalf("commit(c=%d) = (%d, %v), want (5, nil)", comp, newRev, err)
		}
		var gotBuf bytes.Buffer
		gotRev, _, err := sess.GetFile(ctx, fileRel, newRev, &gotBuf, false)
		_ = sess.Close()
		if err != nil || gotRev != 5 || !bytes.Equal(gotBuf.Bytes(), payload) {
			srv.Close()
			t.Fatalf("GetFile(c=%d) = (rev=%d, len=%d, err=%v), want (5, %d, nil)", comp, gotRev, gotBuf.Len(), err, len(payload))
		}
		perf.RecordTarget(fmt.Sprintf("RASVN:Commit+GetFile(c=%d)", comp), time.Since(t0), int64(len(payload)))

		// Oversized raw wire string literal (>1 MiB) must be rejected cleanly
		// while the daemon remains alive for subsequent connections.
		rawConn, err := net.DialTimeout("tcp", srv.Address, 5*time.Second)
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		_ = rawConn.SetDeadline(time.Now().Add(5 * time.Second))
		greetBuf := make([]byte, 512)
		if _, err = rawConn.Read(greetBuf); err != nil {
			_ = rawConn.Close()
			srv.Close()
			t.Fatalf("read greeting: %v", err)
		}
		_, _ = io.WriteString(rawConn, fmt.Sprintf("( 2 ( edit-pipeline svndiff1 ) %d:", (1<<20)+4096))
		_, _ = rawConn.Write(make([]byte, 8192))
		_, _ = io.Copy(io.Discard, rawConn)
		_ = rawConn.Close()

		// Wrong password fails closed under --max-auth-attempts=2, and valid
		// credentials continue to succeed afterward.
		if _, _, badErr := ra.Open(ctx, srv.URL+"/basic", makeSimpleCallbacks("alice", "wrong-pass")); badErr == nil {
			srv.Close()
			t.Fatal("wrong CRAM-MD5 password unexpectedly succeeded")
		}
		healthSess, _, err := ra.Open(ctx, srv.URL+"/basic", makeSimpleCallbacks("alice", "secret"))
		if err != nil {
			srv.Close()
			t.Fatalf("daemon unhealthy after oversized frame + failed auth: %v", err)
		}
		latest, err := healthSess.LatestRevision(ctx)
		_ = healthSess.Close()
		if err != nil || latest != 5 {
			srv.Close()
			t.Fatalf("LatestRevision after recovery = (%d, %v), want (5, nil)", latest, err)
		}
		if err := srv.StopGraceful(); err != nil {
			t.Fatalf("StopGraceful(c=%d): %v", comp, err)
		}
	}

	// 2. Verify --read-only (-R) blocks mutations even when auth-access = write.
	roParent := t.TempDir()
	seedSvnserveBasicRepo(t, roParent, "basic")
	roSrv, _ := servers.StartGosvnserve(t, binPath, roParent, servers.SvnserveSuiteOptions{
		AnonymousAccess:     servers.AccessRead,
		AuthenticatedAccess: servers.AccessWrite,
		Users:               map[string]string{"alice": "secret"},
		ReadOnly:            true,
		Perf:                perf,
	})
	defer roSrv.Close()

	roSess, _, err := ra.Open(ctx, roSrv.URL+"/basic", makeSimpleCallbacks("alice", "secret"))
	if err != nil {
		t.Fatalf("ra.Open(--read-only): %v", err)
	}
	_, roCommitErr := commitSingleFileOverRA(ctx, roSess, "trunk/denied.txt", "denied", []byte("no\n"))
	_ = roSess.Close()
	if !errors.Is(roCommitErr, svn.ErrRANotAuthorized) {
		t.Fatalf("--read-only commit err = %v, want ErrRANotAuthorized", roCommitErr)
	}

	// 3. Verify svn+ssh:// tunnel mode (-t --tunnel-user) via SVN_SSH across OSes.
	tunParent := t.TempDir()
	tunRepo := seedSvnserveBasicRepo(t, tunParent, "basic")
	sshCmd := servers.WriteSvnserveTunnelScript(t, binPath, tunParent, "tunnel-alice", false)
	t.Setenv("SVN_SSH", sshCmd)

	t0 := time.Now()
	tunSess, _, err := ra.Open(ctx, "svn+ssh://localhost/basic", makeSimpleCallbacks("", ""))
	if err != nil {
		t.Fatalf("ra.Open(svn+ssh://): %v", err)
	}
	tunRev, err := commitSingleFileOverRA(ctx, tunSess, "trunk/via-tunnel.txt", "tunnel commit", []byte("via svn+ssh\n"))
	_ = tunSess.Close()
	if err != nil || tunRev != 5 {
		t.Fatalf("svn+ssh commit = (%d, %v), want (5, nil)", tunRev, err)
	}
	perf.RecordTarget("RASVN:TunnelCommit", time.Since(t0), 12)

	revProps, err := tunRepo.RevisionProps(ctx, 5)
	if err != nil || string(revProps["svn:author"]) != "tunnel-alice" {
		t.Fatalf("svn+ssh committed svn:author = (%q, %v), want %q", revProps["svn:author"], err, "tunnel-alice")
	}

	// 4. Verify -i (--inetd) stdio transport via in-process serve(): server
	//    emits the ra_svn v2 greeting on stdout and exits cleanly once the
	//    client completes handshake + disconnects cleanly (or returns io.EOF on
	//    abrupt pre-handshake disconnect).
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	inetdDone := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		inetdDone <- serve(ctx, []string{"-i", "-r", roParent}, c2sR, s2cW, io.Discard)
	}()
	greet := make([]byte, 512)
	n, err := s2cR.Read(greet)
	if err != nil || !strings.HasPrefix(string(greet[:n]), "( success ( 2 2 ") {
		_ = c2sW.Close()
		_ = s2cR.Close()
		t.Fatalf("inetd greeting = (%q, %v), want '( success ( 2 2 ...'", greet[:n], err)
	}
	// Complete client greeting + ANONYMOUS auth over the inetd pipes, then close
	// cleanly at a command boundary so serve("-i") returns nil.
	go func() {
		_, _ = io.Copy(io.Discard, s2cR)
	}()
	_, _ = io.WriteString(c2sW, "( 2 ( edit-pipeline svndiff1 ) 21:svn://localhost/basic 9:gosvn-e2e ( ) )\n( ANONYMOUS ( 0: ) )\n")
	time.Sleep(30 * time.Millisecond)
	_ = c2sW.Close()
	if inetdErr := <-inetdDone; inetdErr != nil && !errors.Is(inetdErr, io.EOF) {
		t.Fatalf("inetd serve exit = %v, want nil", inetdErr)
	}
	_ = s2cR.Close()
}

// TestDaemonConcurrencySlotsMidCommitShutdownIntegrityAndNativeMirror verifies:
//  1. -T --max-threads=1 serializes concurrent clients without dropping queued
//     accepts and recovers cleanly once the active client disconnects.
//  2. Canceling the daemon context mid-commit aborts the in-flight FSFS
//     transaction cleanly without partial revisions or repository corruption.
//  3. Native go-svn rasvn + svnsync.Mirror replicates basic.dump end-to-end
//     with live credential rotation.
func TestDaemonConcurrencySlotsMidCommitShutdownIntegrityAndNativeMirror(t *testing.T) {
	ctx := t.Context()
	parentDir := t.TempDir()
	srcRepo := seedSvnserveBasicRepo(t, parentDir, "basic")
	confDir := filepath.Join(parentDir, "basic", "conf")
	if err := os.WriteFile(filepath.Join(confDir, "svnserve.conf"), []byte("[general]\nanon-access = none\nauth-access = write\npassword-db = passwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "passwd"), []byte("[users]\nalice = secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reserve an ephemeral loopback port for in-process serve() with -T --max-threads=1.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	addr := ln.Addr().String()
	_ = ln.Close()
	if err != nil {
		t.Fatal(err)
	}

	srvCtx, cancelSrv := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- serve(srvCtx, []string{
			"-d", "--foreground",
			"--listen-host", "127.0.0.1",
			"--listen-port", port,
			"-T", "--max-threads", "1",
			"-r", parentDir,
		}, strings.NewReader(""), io.Discard, io.Discard)
	}()

	// Wait for listener readiness and hold the single connection slot with sess1.
	var sess1 ra.Session
	deadline := time.Now().Add(5 * time.Second)
	for {
		sess1, _, err = ra.Open(ctx, "svn://"+addr+"/basic", makeSimpleCallbacks("alice", "secret"))
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancelSrv()
			t.Fatalf("gosvnserve did not start listening on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Start a second client concurrently while sess1 holds the sole thread slot:
	// it must block on the server's accept semaphore and complete as soon as sess1 closes.
	secondDone := make(chan error, 1)
	go func() {
		s2, _, openErr := ra.Open(ctx, "svn://"+addr+"/basic", makeSimpleCallbacks("alice", "secret"))
		if openErr != nil {
			secondDone <- openErr
			return
		}
		defer func() { _ = s2.Close() }()
		rev, revErr := s2.LatestRevision(ctx)
		if revErr != nil {
			secondDone <- revErr
			return
		}
		if rev != 4 {
			secondDone <- fmt.Errorf("LatestRevision = %d, want 4", rev)
			return
		}
		secondDone <- nil
	}()

	select {
	case earlyErr := <-secondDone:
		_ = sess1.Close()
		cancelSrv()
		t.Fatalf("second session completed while --max-threads=1 slot was still held: %v", earlyErr)
	case <-time.After(75 * time.Millisecond):
	}

	// Release slot 1 and verify the queued second client finishes cleanly.
	_ = sess1.Close()
	if secondErr := <-secondDone; secondErr != nil {
		cancelSrv()
		t.Fatalf("queued second session failed after slot release: %v", secondErr)
	}

	// Open an uncommitted transaction over rasvn and trigger daemon shutdown
	// mid-commit: Shutdown must abort the transaction cleanly without corrupting FSFS.
	midSess, _, err := ra.Open(ctx, "svn://"+addr+"/basic", makeSimpleCallbacks("alice", "secret"))
	if err != nil {
		cancelSrv()
		t.Fatalf("open mid-commit session: %v", err)
	}
	ed, err := midSess.GetCommitEditor(ctx, svn.Props{"svn:log": []byte("interrupted")}, nil, false, nil)
	if err != nil {
		_ = midSess.Close()
		cancelSrv()
		t.Fatalf("GetCommitEditor: %v", err)
	}
	rootEd, err := ed.OpenRoot(ctx, 4)
	if err != nil {
		_ = midSess.Close()
		cancelSrv()
		t.Fatalf("OpenRoot: %v", err)
	}
	fileEd, err := rootEd.AddFile(ctx, "trunk/never-committed.txt", nil)
	if err != nil {
		_ = midSess.Close()
		cancelSrv()
		t.Fatalf("AddFile: %v", err)
	}
	_, err = fileEd.ApplyTextDelta(ctx, nil)
	if err != nil {
		_ = midSess.Close()
		cancelSrv()
		t.Fatalf("ApplyTextDelta: %v", err)
	}

	// Trigger SIGTERM-equivalent context cancellation while the transaction is open.
	cancelSrv()
	if shutdownErr := <-srvDone; shutdownErr != nil && !errors.Is(shutdownErr, context.Canceled) {
		t.Fatalf("serve shutdown error = %v, want nil", shutdownErr)
	}
	_ = ed.AbortEdit(ctx)
	_ = midSess.Close()

	// Verify FSFS youngest revision is still 4 and FSFS Verify(ctx) succeeds cleanly.
	youngest, err := srcRepo.Youngest(ctx)
	if err != nil || youngest != 4 {
		t.Fatalf("Youngest after interrupted commit = (%d, %v), want (4, nil)", youngest, err)
	}
	rawFS, err := fsfs.Open(ctx, srcRepo.Path())
	if err != nil {
		t.Fatalf("fsfs.Open after mid-commit shutdown: %v", err)
	}
	verifyErr := rawFS.Verify(ctx, 0, youngest)
	_ = rawFS.Close()
	if verifyErr != nil {
		t.Fatalf("fsfs.Verify after mid-commit shutdown: %v", verifyErr)
	}

	// Part 3: Live credential rotation + pure-Go rasvn -> svnsync.Mirror E2E.
	perf := testutil.NewParityPerfTracker("gosvnserve-rasvn-svnsync", "ralocal", "gosvnserve")
	perf.AttachCleanup(t)
	binPath := servers.BuildGosvnserveBinary(t)
	subSrv, art := servers.StartGosvnserve(t, binPath, parentDir, servers.SvnserveSuiteOptions{
		AnonymousAccess:     servers.AccessNone,
		AuthenticatedAccess: servers.AccessWrite,
		Users:               map[string]string{"syncer": "v1-pass"},
		Perf:                perf,
	})
	defer subSrv.Close()

	// Rotate passwd file in place: old password must fail on the very next
	// connection, and new password must authenticate immediately.
	if writeErr := os.WriteFile(art.GoPasswdPath, []byte("[users]\nsyncer = v2-pass\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, _, oldErr := ra.Open(ctx, subSrv.URL+"/basic", makeSimpleCallbacks("syncer", "v1-pass")); oldErr == nil {
		t.Fatal("rotated-out password unexpectedly authenticated")
	}

	remoteSess, _, err := ra.Open(ctx, subSrv.URL+"/basic", makeSimpleCallbacks("syncer", "v2-pass"))
	if err != nil {
		t.Fatalf("ra.Open with rotated password: %v", err)
	}
	defer func() { _ = remoteSess.Close() }()

	dstDir := filepath.Join(t.TempDir(), "mirror")
	dstRepo, err := repos.Create(ctx, dstDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRepo.Close() }()

	dstURL, err := svnpath.DirentToFileURL(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	dstSess, err := ralocal.NewSession(dstRepo.WithRevpropHooks(false, false), dstURL, dstURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstSess.Close() }()

	t0 := time.Now()
	mirror := &svnsync.Mirror{Source: remoteSess, Destination: dstSess}
	if err = mirror.Init(ctx, false); err != nil {
		t.Fatalf("svnsync.Mirror.Init: %v", err)
	}
	if err = mirror.Sync(ctx); err != nil {
		t.Fatalf("svnsync.Mirror.Sync: %v", err)
	}
	perf.RecordTarget("SVNSYNC:Init+Sync(svn://)", time.Since(t0), 0)

	var srcDump, dstDump bytes.Buffer
	if err = srcRepo.Dump(ctx, &srcDump, repos.DumpOptions{StartRevision: 1, EndRevision: 4, Incremental: true}); err != nil {
		t.Fatal(err)
	}
	if err = dstRepo.Dump(ctx, &dstDump, repos.DumpOptions{StartRevision: 1, EndRevision: 4, Incremental: true}); err != nil {
		t.Fatal(err)
	}
	srcCanon, err := testutil.CanonicalizeDumpStream(srcDump.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	dstCanon, err := testutil.CanonicalizeDumpStream(dstDump.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	stripUUIDLine := func(s string) string {
		var out strings.Builder
		for line := range strings.SplitSeq(s, "\n") {
			if !strings.HasPrefix(line, "UUID ") {
				out.WriteString(line)
				out.WriteByte('\n')
			}
		}
		return out.String()
	}
	if stripUUIDLine(srcCanon) != stripUUIDLine(dstCanon) {
		t.Fatalf("mirrored dump mismatch:\n%s", testutil.DiffLines("source", stripUUIDLine(srcCanon), "mirror", stripUUIDLine(dstCanon)))
	}
}
