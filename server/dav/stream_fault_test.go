package dav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

type errAfterReader struct {
	data []byte
	err  error
	read bool
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		n := copy(p, r.data)
		return n, nil
	}
	return 0, r.err
}

// TestDAVMidStreamTruncationAndCancellation verifies that truncated PUT bodies
// (plain fulltext and svndiff) and canceled contexts during PUT/REPORT/MERGE
// never panic and never install partial data into the FSFS transaction.
func TestDAVMidStreamTruncationAndCancellation(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), dir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	h := &Handler{RootPath: dir, MountPath: "/nested/a/b/svn"}

	createTxn := func(t *testing.T) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/nested/a/b/svn/!svn/me", strings.NewReader("( create-txn )"))
		req.Header.Set("Content-Type", "application/vnd.svn-skel")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("create-txn on nested mount: %d %s", w.Code, w.Body.String())
		}
		return w.Header().Get("SVN-Txn-Name")
	}

	t.Run("truncated_fulltext_PUT_does_not_create_file", func(t *testing.T) {
		txn := createTxn(t)
		req := httptest.NewRequest(http.MethodPut, "/nested/a/b/svn/!svn/txr/"+txn+"/partial.txt",
			&errAfterReader{data: []byte("partial"), err: io.ErrUnexpectedEOF})
		req.ContentLength = -1 // simulate chunked transfer aborted mid-body
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code < 400 {
			t.Fatalf("expected error on truncated PUT, got %d", w.Code)
		}
		opened, openErr := repo.OpenTxn(t.Context(), txn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		root, rootErr := opened.Root(t.Context())
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		if kind, ckErr := root.CheckPath(t.Context(), "/partial.txt"); ckErr != nil || kind != svn.NodeNone {
			t.Fatalf("truncated PUT mutated txn: kind=%v err=%v", kind, ckErr)
		}
	})

	t.Run("truncated_svndiff_PUT_does_not_create_file", func(t *testing.T) {
		txn := createTxn(t)
		// Valid svndiff0 magic followed by abrupt EOF mid-window.
		req := httptest.NewRequest(http.MethodPut, "/nested/a/b/svn/!svn/txr/"+txn+"/delta.bin",
			&errAfterReader{data: []byte("SVN\x00\x00\x00\x10"), err: errors.New("connection reset")})
		req.Header.Set("Content-Type", davxml.Svndiff)
		req.ContentLength = -1
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code < 400 {
			t.Fatalf("expected error on truncated svndiff PUT, got %d", w.Code)
		}
		opened, openErr := repo.OpenTxn(t.Context(), txn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		root, rootErr := opened.Root(t.Context())
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		if kind, ckErr := root.CheckPath(t.Context(), "/delta.bin"); ckErr != nil || kind != svn.NodeNone {
			t.Fatalf("truncated svndiff PUT mutated txn: kind=%v err=%v", kind, ckErr)
		}
	})

	t.Run("canceled_ctx_on_PUT_REPORT_MERGE", func(t *testing.T) {
		txn := createTxn(t)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		putReq := httptest.NewRequestWithContext(canceled, http.MethodPut, "/nested/a/b/svn/!svn/txr/"+txn+"/canceled.txt", strings.NewReader("data"))
		pw := httptest.NewRecorder()
		h.ServeHTTP(pw, putReq)
		if pw.Code == http.StatusCreated {
			t.Fatalf("canceled PUT unexpectedly succeeded")
		}

		repReq := httptest.NewRequestWithContext(canceled, "REPORT", "/nested/a/b/svn/!svn/me",
			strings.NewReader(`<S:log-report xmlns:S="svn:"><S:start-revision>0</S:start-revision><S:end-revision>0</S:end-revision></S:log-report>`))
		repReq.Header.Set("Content-Type", xmlType)
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, repReq)

		mergeReq := httptest.NewRequestWithContext(canceled, "MERGE", "/nested/a/b/svn",
			strings.NewReader(`<D:merge xmlns:D="DAV:"><D:source><D:href>/nested/a/b/svn/!svn/txn/`+txn+`</D:href></D:source></D:merge>`))
		mergeReq.Header.Set("Content-Type", xmlType)
		mw := httptest.NewRecorder()
		h.ServeHTTP(mw, mergeReq)
		if mw.Code == http.StatusOK {
			t.Fatalf("canceled MERGE unexpectedly succeeded")
		}
	})

	t.Run("nested_mount_and_DenyRecursiveRoot_mod_dontdothat", func(t *testing.T) {
		guarded := &Handler{RootPath: dir, MountPath: "/nested/a/b/svn", DenyRecursiveRoot: true}
		updateBody := `<S:update-report xmlns:S="svn:"><S:src-path>/nested/a/b/svn</S:src-path><S:entry rev="0" start-empty="true"></S:entry></S:update-report>`
		req := httptest.NewRequest("REPORT", "/nested/a/b/svn/!svn/me", strings.NewReader(updateBody))
		req.Header.Set("Content-Type", xmlType)
		w := httptest.NewRecorder()
		guarded.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("DenyRecursiveRoot on nested mount = %d, want 403\nbody: %s", w.Code, w.Body.String())
		}
	})
}
