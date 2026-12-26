package dav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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

type cancelAfterReader struct {
	data   []byte
	cancel context.CancelFunc
	read   bool
}

func (r *cancelAfterReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		n := copy(p, r.data)
		return n, nil
	}
	r.cancel()
	return 0, context.Canceled
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDAVMidStreamTruncationAndCancellation verifies that truncated PUT bodies
// (plain fulltext and svndiff) and mid-request canceled contexts during
// PUT/REPORT/MERGE never panic and never install partial data into the FSFS
// transaction or advance HEAD.
func TestDAVMidStreamTruncationAndCancellation(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), dir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	t.Cleanup(func() {
		if strings.Contains(logBuf.String(), "dav: request panic") {
			t.Errorf("handler recovered a panic during fault test:\n%s", logBuf.String())
		}
	})
	h := &Handler{RootPath: dir, MountPath: "/nested/a/b/svn", Logger: logger}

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

		putCtx, putCancel := context.WithCancel(t.Context())
		defer putCancel()
		putReq := httptest.NewRequestWithContext(putCtx, http.MethodPut, "/nested/a/b/svn/!svn/txr/"+txn+"/canceled.txt",
			&cancelAfterReader{data: []byte("partial"), cancel: putCancel})
		putReq.ContentLength = -1
		pw := httptest.NewRecorder()
		h.ServeHTTP(pw, putReq)
		if pw.Code < 400 {
			t.Fatalf("canceled PUT unexpectedly succeeded: status=%d", pw.Code)
		}
		opened, openErr := repo.OpenTxn(t.Context(), txn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		root, rootErr := opened.Root(t.Context())
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		if kind, ckErr := root.CheckPath(t.Context(), "/canceled.txt"); ckErr != nil || kind != svn.NodeNone {
			t.Fatalf("canceled PUT mutated txn: kind=%v err=%v", kind, ckErr)
		}

		repCtx, repCancel := context.WithCancel(t.Context())
		defer repCancel()
		repReq := httptest.NewRequestWithContext(repCtx, "REPORT", "/nested/a/b/svn/!svn/me",
			&cancelAfterReader{data: []byte(`<S:log-report xmlns:S="svn:"><S:start-revision>0`), cancel: repCancel})
		repReq.Header.Set("Content-Type", xmlType)
		repReq.ContentLength = -1
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, repReq)
		if rw.Code < 400 {
			t.Fatalf("canceled REPORT unexpectedly succeeded: status=%d", rw.Code)
		}

		mergeCtx, mergeCancel := context.WithCancel(t.Context())
		defer mergeCancel()
		mergeReq := httptest.NewRequestWithContext(mergeCtx, "MERGE", "/nested/a/b/svn",
			&cancelAfterReader{data: []byte(`<D:merge xmlns:D="DAV:"><D:source><D:href>/nested/a/b/svn/!svn/txn/` + txn), cancel: mergeCancel})
		mergeReq.Header.Set("Content-Type", xmlType)
		mergeReq.ContentLength = -1
		mw := httptest.NewRecorder()
		h.ServeHTTP(mw, mergeReq)
		if mw.Code < 400 {
			t.Fatalf("canceled MERGE unexpectedly succeeded: status=%d", mw.Code)
		}
		if head, headErr := repo.Youngest(t.Context()); headErr != nil || head != 0 {
			t.Fatalf("canceled MERGE advanced HEAD: head=%d err=%v", head, headErr)
		}
		if _, openErr = repo.OpenTxn(t.Context(), txn); openErr != nil {
			t.Fatalf("canceled MERGE removed pending txn %s: %v", txn, openErr)
		}
	})

	t.Run("nested_mount_and_DenyRecursiveRoot_mod_dontdothat", func(t *testing.T) {
		guarded := &Handler{RootPath: dir, MountPath: "/nested/a/b/svn", DenyRecursiveRoot: true, Logger: logger}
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
