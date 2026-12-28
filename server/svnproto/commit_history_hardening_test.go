package svnproto

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

type trackingSVNProtoDelta struct {
	closed bool
}

func (d *trackingSVNProtoDelta) NextWindow() (*delta.Window, error) {
	return nil, context.Canceled
}

func (d *trackingSVNProtoDelta) Close() error {
	d.closed = true
	return nil
}

func TestCommitEditorRejectsInvalidMergeinfoWithExactSVNServeError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	err := validateCommitNodeProp("/trunk/a.txt", props.Mergeinfo, []byte("badinfo"))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrMergeinfoParseError {
		t.Fatalf("validateCommitNodeProp(bad syntax) = %v, want ErrMergeinfoParseError (200020)", err)
	}
	if !strings.Contains(err.Error(), "Commit rejected because mergeinfo on '/trunk/a.txt' is syntactically invalid") {
		t.Fatalf("unexpected error message: %v", err)
	}

	nulErr := validateCommitNodeProp("/trunk", props.Mergeinfo, []byte("/a:1\x00junk"))
	if code, ok := svn.ErrorCode(nulErr); !ok || code != svn.ErrMergeinfoParseError {
		t.Fatalf("validateCommitNodeProp(NUL) = %v, want ErrMergeinfoParseError (200020)", nulErr)
	}
	if !strings.Contains(nulErr.Error(), "Commit rejected because mergeinfo on '/trunk' contains unexpected string terminator") {
		t.Fatalf("unexpected NUL error message: %v", nulErr)
	}

	// Valid mergeinfo and nil deletion values pass cleanly.
	if err = validateCommitNodeProp("/trunk", props.Mergeinfo, []byte("/branches/b1:2-4\n")); err != nil {
		t.Fatalf("validateCommitNodeProp(valid) = %v", err)
	}
	if err = validateCommitNodeProp("/trunk", props.Mergeinfo, nil); err != nil {
		t.Fatalf("validateCommitNodeProp(delete nil) = %v", err)
	}

	// Verify full end-to-end ra_svn wire parity on a subpath session (svn://h/repo/trunk).
	s := newServer(t)
	mkTrunk := hello + "( EXTERNAL ( ) ) " +
		"( commit ( 8:mk trunk ) ) ( open-root ( ( 0 ) 1:r ) ) ( add-dir ( 5:trunk 1:r 1:d ( ) ) ) ( close-dir ( 1:d ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out1 bytes.Buffer
	c1 := connection{reader: rasvn.NewReader(strings.NewReader(mkTrunk)), writer: rasvn.NewWriter(&out1), tunnelUser: "alice"}
	if err = c1.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = c1.commands(ctx); err != nil {
		testutil.Close(t, c1.session)
		t.Fatal(err)
	}
	testutil.Close(t, c1.session)

	subpathHello := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 1 ) 1:r ) ) ( add-file ( 5:a.txt 1:r 1:f ( ) ) ) " +
		"( change-file-prop ( 1:f 13:svn:mergeinfo ( 7:badinfo ) ) ) ( close-file ( 1:f ( ) ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out2 bytes.Buffer
	c2 := connection{reader: rasvn.NewReader(strings.NewReader(subpathHello)), writer: rasvn.NewWriter(&out2), tunnelUser: "alice"}
	if err = c2.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c2.session)
	out2.Reset()
	_ = c2.commands(ctx)
	_ = c2.writer.Flush()
	if !strings.Contains(out2.String(), "200020") || !strings.Contains(out2.String(), "Commit rejected because mergeinfo on '/trunk/a.txt' is syntactically invalid") {
		t.Fatalf("unexpected subpath mergeinfo wire output: %s", out2.String())
	}

	// Verify nested edit-root-relative paths (add-dir "a" -> add-dir "a/b" -> add-file "a/b/c.txt")
	// do not duplicate parent segments in diagnostics (must report '/trunk/a/b/c.txt', not '/trunk/a/a/b/...').
	nestedAddWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 1 ) 1:r ) ) " +
		"( add-dir ( 1:a 1:r 2:d1 ( ) ) ) " +
		"( add-dir ( 3:a/b 2:d1 2:d2 ( ) ) ) " +
		"( add-file ( 9:a/b/c.txt 2:d2 2:f1 ( ) ) ) " +
		"( change-file-prop ( 2:f1 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out3 bytes.Buffer
	c3 := connection{reader: rasvn.NewReader(strings.NewReader(nestedAddWire)), writer: rasvn.NewWriter(&out3), tunnelUser: "alice"}
	if err = c3.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c3.session)
	out3.Reset()
	_ = c3.commands(ctx)
	_ = c3.writer.Flush()
	if !strings.Contains(out3.String(), "Commit rejected because mergeinfo on '/trunk/a/b/c.txt' is syntactically invalid") {
		t.Fatalf("nested add-dir/add-file duplicated path segment: %s", out3.String())
	}

	// Commit /trunk/a/b/c.txt cleanly, then verify open-dir "a" -> open-dir "a/b" -> open-file "a/b/c.txt"
	// also resolves edit-root-relative paths accurately for both directory and file batons.
	seedNested := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:seed ) ) ( open-root ( ( 1 ) 1:r ) ) " +
		"( add-dir ( 1:a 1:r 2:d1 ( ) ) ) " +
		"( add-dir ( 3:a/b 2:d1 2:d2 ( ) ) ) " +
		"( add-file ( 9:a/b/c.txt 2:d2 2:f1 ( ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var outSeed bytes.Buffer
	cSeed := connection{reader: rasvn.NewReader(strings.NewReader(seedNested)), writer: rasvn.NewWriter(&outSeed), tunnelUser: "alice"}
	if err = cSeed.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = cSeed.commands(ctx); err != nil {
		testutil.Close(t, cSeed.session)
		t.Fatal(err)
	}
	testutil.Close(t, cSeed.session)

	nestedOpenDirWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 2 ) 1:r ) ) " +
		"( open-dir ( 1:a 1:r 2:d1 ( 2 ) ) ) " +
		"( open-dir ( 3:a/b 2:d1 2:d2 ( 2 ) ) ) " +
		"( change-dir-prop ( 2:d2 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out4 bytes.Buffer
	c4 := connection{reader: rasvn.NewReader(strings.NewReader(nestedOpenDirWire)), writer: rasvn.NewWriter(&out4), tunnelUser: "alice"}
	if err = c4.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c4.session)
	out4.Reset()
	_ = c4.commands(ctx)
	_ = c4.writer.Flush()
	if !strings.Contains(out4.String(), "Commit rejected because mergeinfo on '/trunk/a/b' is syntactically invalid") {
		t.Fatalf("nested open-dir duplicated path segment: %s", out4.String())
	}

	nestedOpenFileWire := "( 2 ( edit-pipeline svndiff1 ) 18:svn://h/repo/trunk 4:test ( ) ) ( EXTERNAL ( ) ) " +
		"( commit ( 4:test ) ) ( open-root ( ( 2 ) 1:r ) ) " +
		"( open-dir ( 1:a 1:r 2:d1 ( 2 ) ) ) " +
		"( open-dir ( 3:a/b 2:d1 2:d2 ( 2 ) ) ) " +
		"( open-file ( 9:a/b/c.txt 2:d2 2:f1 ( 2 ) ) ) " +
		"( change-file-prop ( 2:f1 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-file ( 2:f1 ( ) ) ) ( close-dir ( 2:d2 ) ) ( close-dir ( 2:d1 ) ) ( close-dir ( 1:r ) ) ( close-edit ( ) ) "
	var out5 bytes.Buffer
	c5 := connection{reader: rasvn.NewReader(strings.NewReader(nestedOpenFileWire)), writer: rasvn.NewWriter(&out5), tunnelUser: "alice"}
	if err = c5.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c5.session)
	out5.Reset()
	_ = c5.commands(ctx)
	_ = c5.writer.Flush()
	if !strings.Contains(out5.String(), "Commit rejected because mergeinfo on '/trunk/a/b/c.txt' is syntactically invalid") {
		t.Fatalf("nested open-file duplicated path segment: %s", out5.String())
	}
}

func TestSVNServeMergeinfoParityOracle(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip("svnadmin not installed")
	}
	if _, err := exec.LookPath("svnserve"); err != nil {
		t.Skip("svnserve not installed")
	}
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if out, createErr := exec.CommandContext(ctx, "svnadmin", "create", repoDir).CombinedOutput(); createErr != nil { //nolint:gosec // test-only invocation of local Apache svnadmin binary
		t.Fatalf("svnadmin create: %v: %s", createErr, out)
	}
	wire := "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 15:svn://localhost 10:SVN/1.15.0 ( ) ) " +
		"( ANONYMOUS ( 0: ) ) " +
		"( commit ( 4:test ( ) false ( ( 7:svn:log 4:test ) ) ) ) " +
		"( open-root ( ( 0 ) 2:d0 ) ) " +
		"( change-dir-prop ( 2:d0 13:svn:mergeinfo ( 7:badinfo ) ) ) " +
		"( close-dir ( 2:d0 ) ) ( close-edit ( ) ) "
	// Default svnserve anon-access is read; pass a custom config enabling write.
	confPath := filepath.Join(t.TempDir(), "svnserve.conf")
	if writeErr := os.WriteFile(confPath, []byte("[general]\nanon-access = write\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	cmd := exec.CommandContext(ctx, "svnserve", "-i", "-r", repoDir, "--config-file", confPath) //nolint:gosec // test-only invocation of local Apache svnserve binary
	cmd.Stdin = strings.NewReader(wire)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("svnserve -i: %v: %s", err, out)
	}
	if !bytes.Contains(out, []byte("200020")) || !bytes.Contains(out, []byte("Commit rejected because mergeinfo on '/' is syntactically invalid")) {
		t.Fatalf("unexpected svnserve output: %s", out)
	}
}

func TestFileRevClosesDeltaStreamAndSendListEntryWireParity(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stream := &trackingSVNProtoDelta{}
	conn := &connection{writer: rasvn.NewWriter(&bytes.Buffer{})}
	if err := conn.fileRev(ctx, ra.FileRevision{Path: "/a.txt", Revision: 1, Delta: stream}); !errors.Is(err, context.Canceled) {
		t.Fatalf("fileRev(canceled) = %v, want context.Canceled", err)
	}
	if !stream.closed {
		t.Fatal("fileRev did not close rev.Delta on canceled context")
	}

	ts := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	entry := &svn.Dirent{
		Kind:       svn.NodeFile,
		Size:       42,
		HasProps:   true,
		CreatedRev: 7,
		Time:       ts,
		LastAuthor: "alice",
	}
	cases := []struct {
		fields svn.DirentFields
		want   string
	}{
		{
			fields: svn.DirentKind,
			want:   "( 9:dir/a.txt file ) ",
		},
		{
			fields: svn.DirentAll,
			want:   "( 9:dir/a.txt file ( 42 ) ( true ) ( 7 ) ( 27:2026-04-15T12:00:00.000000Z ) ( 5:alice ) ) ",
		},
		{
			fields: svn.DirentSize | svn.DirentTime,
			want:   "( 9:dir/a.txt unknown ( 42 ) ( ) ( ) ( 27:2026-04-15T12:00:00.000000Z ) ( ) ) ",
		},
	}
	for _, tc := range cases {
		var gotBuf bytes.Buffer
		c := &connection{writer: rasvn.NewWriter(&gotBuf)}
		if err := c.sendListEntry("dir/a.txt", entry, tc.fields); err != nil {
			t.Fatal(err)
		}
		if err := c.writer.Flush(); err != nil {
			t.Fatal(err)
		}
		if gotBuf.String() != tc.want {
			t.Fatalf("sendListEntry(fields=%v) = %q, want %q", tc.fields, gotBuf.String(), tc.want)
		}
	}
}
