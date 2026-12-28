package dav

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
)

type trackingDeltaCloser struct {
	closed bool
}

func (d *trackingDeltaCloser) NextWindow() (*delta.Window, error) {
	return nil, context.Canceled
}

func (d *trackingDeltaCloser) Close() error {
	d.closed = true
	return nil
}

func TestHasDAVOptionMultiHeaderAndExactTokenMatching(t *testing.T) {
	h := make(http.Header)
	h.Add(davxml.Options, "dont-keep-locks, release-locks-extra")
	if hasDAVOption(h, davOptionKeepLocks) {
		t.Fatal("substring 'dont-keep-locks' must not match token 'keep-locks'")
	}
	if hasDAVOption(h, davOptionReleaseLocks) {
		t.Fatal("prefix 'release-locks-extra' must not match token 'release-locks'")
	}

	h.Add(davxml.Options, "  no-merge-response , KEEP-LOCKS\t")
	if !hasDAVOption(h, davOptionNoMergeResponse) {
		t.Fatal("expected second X-SVN-Options header line to match 'no-merge-response'")
	}
	if !hasDAVOption(h, davOptionKeepLocks) {
		t.Fatal("expected case-insensitive token match for 'keep-locks'")
	}

	// Punctuation delimiters (such as ';') are non-tchar HTTP token boundaries
	// per Apache httpd ap_find_token / T_HTTP_TOKEN_STOP.
	punct := make(http.Header)
	punct.Add(davxml.Options, "keep-locks;no-merge-response")
	if !hasDAVOption(punct, davOptionKeepLocks) || !hasDAVOption(punct, davOptionNoMergeResponse) {
		t.Fatal("expected semicolon-delimited X-SVN-Options to match both keep-locks and no-merge-response")
	}

	if allocs := testing.AllocsPerRun(50, func() {
		if !hasDAVOption(h, davOptionKeepLocks) {
			t.Fatal("expected match")
		}
	}); allocs != 0 {
		t.Fatalf("hasDAVOption allocs/op = %v, want 0", allocs)
	}
}

func TestPutWildcardMD5HeadersAndWriteFileRevisionClosesDelta(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/file.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/file.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{RootPath: repoDir, MountPath: "/svn"}

	postRec := httptest.NewRecorder()
	postReq := httptest.NewRequestWithContext(ctx, http.MethodPost, "/svn/!svn/me", strings.NewReader("( create-txn )"))
	postReq.Header.Set("Content-Type", svnSkelContentType)
	h.ServeHTTP(postRec, postReq)
	txnName := postRec.Header().Get(headerSVNTxnName)
	if postRec.Code != http.StatusCreated || txnName == "" {
		t.Fatalf("POST /!svn/me = (%d, txn=%q)", postRec.Code, txnName)
	}
	t.Cleanup(func() {
		delRec := httptest.NewRecorder()
		h.ServeHTTP(delRec, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/svn/!svn/txn/"+txnName, nil))
	})

	// 1. Malformed X-SVN-Result-Fulltext-MD5 fails 400 Bad Request before mutating the txn.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequestWithContext(ctx, http.MethodPut, "/svn/!svn/txr/"+txnName+"/file.txt", strings.NewReader("mutated"))
	badReq.Header.Set(headerSVNResultMD5, "not-a-valid-md5")
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT malformed result MD5 status = %d, want 400", badRec.Code)
	}
	openTxn, err := repo.OpenTxn(ctx, txnName)
	if err != nil {
		t.Fatal(err)
	}
	openRoot, err := openTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var beforeWildcard bytes.Buffer
	if err = openRoot.FileContents(ctx, "/file.txt", &beforeWildcard); err != nil {
		t.Fatal(err)
	}
	if beforeWildcard.String() != "v1\n" {
		t.Fatalf("txn /file.txt mutated after rejected PUT: got %q, want %q", beforeWildcard.String(), "v1\n")
	}

	// 2. All-zero 32-hex MD5 is accepted as Subversion's wildcard checksum sentinel
	// on both X-SVN-Base-Fulltext-MD5 and X-SVN-Result-Fulltext-MD5.
	putRec := httptest.NewRecorder()
	putReq := httptest.NewRequestWithContext(ctx, http.MethodPut, "/svn/!svn/txr/"+txnName+"/file.txt", strings.NewReader("v2\n"))
	putReq.Header.Set(headerSVNBaseMD5, wildcardMD5Hex)
	putReq.Header.Set(headerSVNResultMD5, wildcardMD5Hex)
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusNoContent {
		t.Fatalf("PUT wildcard MD5 status = %d, body=%s", putRec.Code, putRec.Body.String())
	}

	// 3. writeFileRevision closes f.Delta on both canceled contexts and mid-delta errors.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	stream1 := &trackingDeltaCloser{}
	q1 := &request{ctx: canceledCtx}
	_ = q1.writeFileRevision(bufio.NewWriter(&bytes.Buffer{}), ra.FileRevision{Path: "/file.txt", Revision: 1, Delta: stream1})
	if !stream1.closed {
		t.Fatal("writeFileRevision did not close f.Delta on canceled context")
	}

	stream2 := &trackingDeltaCloser{}
	q2 := &request{ctx: ctx, r: httptest.NewRequestWithContext(ctx, http.MethodPost, "/svn", nil)}
	_ = q2.writeFileRevision(bufio.NewWriter(&bytes.Buffer{}), ra.FileRevision{Path: "/file.txt", Revision: 1, Delta: stream2})
	if !stream2.closed {
		t.Fatal("writeFileRevision did not close f.Delta after NextWindow error")
	}
}
