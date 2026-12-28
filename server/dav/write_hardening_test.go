package dav

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

func TestParseSVNAtolRevConformity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want svn.Revnum
	}{
		{"", 0},
		{"   \t\r\n", 0},
		{"abc", 0},
		{"+", 0},
		{"-", 0},
		{"0", 0},
		{"42", 42},
		{"  +123", 123},
		{"\t-1", -1},
		{"12abc", 12},
		{"-7xyz", -7},
		{"9223372036854775807", svn.Revnum(math.MaxInt64)},
		{"-9223372036854775808", svn.Revnum(math.MinInt64)},
		{"99999999999999999999999", svn.Revnum(math.MaxInt64)},
		{"-99999999999999999999999", svn.Revnum(math.MinInt64)},
	}
	for _, tc := range cases {
		if got := parseSVNAtolRev(tc.in); got != tc.want {
			t.Errorf("parseSVNAtolRev(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestCreateTxnSkelMaxBytesReturns413AndNilBodySafe(t *testing.T) {
	t.Parallel()
	root := fixture(t)

	// Oversized skel POST with explicit MaxRequestSize must return 413 Request Entity Too Large, not 400.
	h := &Handler{ParentPath: root, MaxRequestSize: 16}
	req := httptest.NewRequest(http.MethodPost, "/basic/!svn/me", strings.NewReader("( create-txn-with-props ( svn:log 32:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ) )"))
	req.Header.Set(httpHeaderContentType, svnSkelContentType)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST /!svn/me (MaxRequestSize=16) status = %d, want 413", w.Code)
	}

	// Oversized skel POST with default MaxRequestSize == 0 must hit createTxn's
	// internal maxDAVXMLRequestBytes (16 MiB) ceiling and return 413, not 400.
	const payloadLen = maxDAVXMLRequestBytes + 64
	defaultBody := io.MultiReader(
		strings.NewReader("( create-txn-with-props ( svn:log "+strconv.Itoa(payloadLen)+":"),
		&repeatByteReader{b: 'a', remaining: payloadLen},
		strings.NewReader(" ) )"),
	)
	hDefault := &Handler{ParentPath: root}
	reqDefault := httptest.NewRequest(http.MethodPost, "/basic/!svn/me", defaultBody)
	reqDefault.Header.Set(httpHeaderContentType, svnSkelContentType)
	wDefault := httptest.NewRecorder()
	hDefault.ServeHTTP(wDefault, reqDefault)
	if wDefault.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST /!svn/me (default MaxRequestSize=0) status = %d, want 413", wDefault.Code)
	}

	// Nil Body on direct createTxn must return 400 Bad Request without panicking.
	nilReq := &http.Request{Method: http.MethodPost, Header: http.Header{httpHeaderContentType: {svnSkelContentType}}}
	q := &request{ctx: t.Context(), r: nilReq, w: httptest.NewRecorder()}
	err := q.createTxn()
	if de, ok := errors.AsType[davError](err); !ok || de.status != http.StatusBadRequest {
		t.Fatalf("createTxn(nil body) = %v, want 400 davError", err)
	}
}

type repeatByteReader struct {
	b         byte
	remaining int
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range n {
		p[i] = r.b
	}
	r.remaining -= n
	return n, nil
}

type cancelInCopySourceLoopCtx struct {
	context.Context
	cancel     context.CancelFunc
	loopChecks int
}

func (c *cancelInCopySourceLoopCtx) Err() error {
	var pcs [4]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	if frame, _ := frames.Next(); strings.HasSuffix(frame.Function, ".checkCopySource") {
		c.loopChecks++
		if c.loopChecks >= 2 {
			c.cancel()
		}
	}
	return c.Context.Err()
}

func TestCheckCopySourceHonorsContextCancellation(t *testing.T) {
	t.Parallel()
	rootDir := fixture(t)
	ctx := t.Context()
	repo, err := repos.Open(ctx, filepath.Join(rootDir, "basic"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()
	sess, err := ralocal.NewSession(repo, "http://localhost/basic", "http://localhost/basic")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	rules, err := authz.Parse(strings.NewReader("[/]\n* = r\n"), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-canceled context returns immediately before traversal.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	q := &request{Session: sess, repository: repo, rules: rules, ctx: canceled, repo: "basic"}
	if err := q.checkCopySource(resource{name: "", rev: 4}); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkCopySource(pre-canceled) = %v, want context.Canceled", err)
	}

	// Mid-loop cancellation: CheckPath, Root, DirEntries, and entry #1 succeed;
	// entry #2 triggers cancellation inside checkCopySource's directory loop
	// before entry #3 ("trunk") is visited.
	loopBase, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	loopCtx := &cancelInCopySourceLoopCtx{Context: loopBase, cancel: loopCancel}
	qLoop := &request{Session: sess, repository: repo, rules: rules, ctx: loopCtx, repo: "basic"}
	if err := qLoop.checkCopySource(resource{name: "", rev: 4}); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkCopySource(mid-loop canceled) = %v, want context.Canceled", err)
	}
	if loopCtx.loopChecks != 2 {
		t.Fatalf("checkCopySource loop ctx.Err() checks = %d, want 2", loopCtx.loopChecks)
	}
}
