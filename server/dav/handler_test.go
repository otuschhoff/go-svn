package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/conformance"
	_ "github.com/otuschhoff/go-svn/radav"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func fixture(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	repo, err := repos.Create(t.Context(), filepath.Join(root, "basic"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("../../testdata/repos/basic.dump")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = repo.Load(t.Context(), f, repos.LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestDAVReads(t *testing.T) {
	root := fixture(t)
	for _, v1 := range []bool{false, true} {
		t.Run(map[bool]string{false: "v2", true: "v1"}[v1], func(t *testing.T) {
			s := httptest.NewServer(&Handler{ParentPath: root, DisableV2: v1})
			defer s.Close()
			runReads(t, s.URL+"/basic")
		})
	}
}

func runReads(t *testing.T, u string) {
	open := func(t *testing.T) ra.Session {
		session, _, err := ra.Open(t.Context(), u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	conformance.Run(t, conformance.Fixture{
		Open: open, RootURL: u, UUID: "00000000-0000-0000-0000-000000000001", Latest: 4,
		FilePath: "trunk/README.txt", OldContent: "go-svn fixture\nsecond line\n", Content: "go-svn fixture\nsecond line\n", Deleted: "trunk/run.sh",
		LatestTime: time.Date(2020, 1, 5, 0, 0, 0, 0, time.UTC), RevProp: "svn:log", RevValue: "delete executable",
	})
}

func TestRevpropRequiresHook(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	const patch = `<D:propertyupdate xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:set><D:prop><C:test>value</C:test></D:prop></D:set></D:propertyupdate>`
	w := httptest.NewRecorder()
	req := httptest.NewRequest("PROPPATCH", "/basic/!svn/rev/4?use-pre-revprop-change-hook=false", strings.NewReader(patch))
	h.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "pre-revprop-change") {
		t.Fatalf("missing pre-hook: %d %s", w.Code, w.Body)
	}
}

func TestCacheControl(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	for p, want := range map[string]string{"/trunk/?p=2": "max-age=0", "/!svn/rvr/2/trunk/": "max-age=0", "/trunk/README.txt?p=2": "max-age=604800"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/basic"+p, nil))
		if got := w.Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

func TestConcurrentCachedGET(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	for range 8 {
		t.Run("reader", func(t *testing.T) {
			t.Parallel()
			for range 4 {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "/basic/trunk/README.txt?p=2", nil))
				if w.Code != http.StatusOK || w.Body.String() != "go-svn fixture\n" {
					t.Fatalf("GET: %d %q", w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestGET(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	for _, tc := range []struct {
		p      string
		status int
		want   string
	}{
		{"/basic/trunk/README.txt?r=2", 302, "/basic/trunk/README.txt?p=2"},
		{"/basic/trunk/README.txt?p=4&r=2", 301, "/basic/trunk/README.txt?p=2"},
		{"/basic/trunk/README.txt?p=2&r=4", 400, "Bad Request"},
		{"/basic/trunk/run.sh?p=2&kw=1", 200, "$Revision: 2 $"},
		{"/basic/trunk/?p=2", 200, `href="run.sh?p=2"`},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.p, nil))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s", tc.p, w.Code, w.Body.String())
		}
	}
	h.IndexXSLT = "/index.xsl"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/basic/trunk/", nil))
	if w.Code != 200 || xml.Unmarshal(w.Body.Bytes(), new(any)) != nil || !strings.Contains(w.Body.String(), `<file name="README.txt"`) {
		t.Fatalf("XML listing: %d %s", w.Code, w.Body.String())
	}
	for _, v := range []string{"svndiff", "svndiff1", "svndiff2"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/basic/!svn/rvr/4/trunk/README.txt", nil)
		r.Header.Set("X-SVN-VR-Base", "/basic/!svn/rvr/2/trunk/README.txt")
		r.Header.Set("Accept-Encoding", v)
		h.ServeHTTP(w, r)
		stream, e := delta.NewSvndiffReader(w.Body)
		if e != nil {
			t.Fatal(e)
		}
		var got bytes.Buffer
		if _, e = delta.Apply(strings.NewReader("go-svn fixture\n"), &got, stream, nil); e != nil || got.String() != "go-svn fixture\nsecond line\n" {
			t.Fatalf("%s: %q %v", v, got.String(), e)
		}
	}
}

func TestPropfindLayout(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	r := httptest.NewRequest("PROPFIND", "/basic/!svn/rvr/1", strings.NewReader(`<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`))
	r.Header.Set("Depth", "0")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	const want = declaration + `<D:multistatus xmlns:D="DAV:" xmlns:ns0="DAV:">
<D:response xmlns:lp1="DAV:" xmlns:lp2="http://subversion.tigris.org/xmlns/dav/">
<D:href>/basic/!svn/rvr/1/</D:href>
<D:propstat>
<D:prop>
<lp1:resourcetype><D:collection/></lp1:resourcetype>
</D:prop>
<D:status>HTTP/1.1 200 OK</D:status>
</D:propstat>
</D:response>
</D:multistatus>
`
	if got := w.Body.String(); got != want {
		t.Errorf("PROPFIND: %s", got)
	}
}

func TestPropfindBodyLimit(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	for n, status := range map[int]int{1_000_000: 207, 1_000_001: 413} {
		body := `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`
		r := httptest.NewRequest("PROPFIND", "/basic", strings.NewReader(body+strings.Repeat(" ", n-len(body))))
		r.Header.Set("Depth", "0")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%d bytes: status %d, want %d", n, w.Code, status)
		}
	}
}

func TestResourceAccess(t *testing.T) {
	root := fixture(t)
	rules := filepath.Join(root, "authz")
	if err := os.WriteFile(rules, []byte("[/]\n* = r\n[basic:/trunk]\n* =\nalice = r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := Handler{RootPath: filepath.Join(root, "basic"), AuthzFile: rules}
	for _, tc := range []struct {
		method, p string
		status    int
	}{
		{"GET", "/trunk/README.txt", 403}, {"GET", "/!svn/ver/3/trunk/README.txt", 403}, {"GET", "/!svn/bc/2/trunk/run.sh", 403}, {"GET", "/!svn/rvr/4/trunk/README.txt", 403}, {"GET", "/!svn/rvr/4/../trunk/README.txt", 404}, {"GET", "/missing", 404}, {"PROPFIND", "/missing", 404}, {"PROPFIND", "/", 207}, {"PUT", "/new", 405},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(tc.method, tc.p, nil)
		r.Header.Set("Depth", "1")
		h.ServeHTTP(w, r)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "trunk") {
			t.Errorf("%s %s: %d %s", tc.method, tc.p, w.Code, w.Body.String())
		}
	}
	h.User = func(*http.Request) string { return "alice" }
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/trunk/README.txt", nil))
	if w.Code != 200 || w.Body.String() != "go-svn fixture\nsecond line\n" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

type panickingWriter struct {
	*httptest.ResponseRecorder
	panicOnWrite bool
}

func (p *panickingWriter) Write(b []byte) (int, error) {
	if p.panicOnWrite {
		panic("secret-stream-panic")
	}
	return p.ResponseRecorder.Write(b)
}

func TestServeHTTPPanicRecovery(t *testing.T) {
	root := fixture(t)
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	// Uncommitted panic: falls back to default logger, clears staged headers, returns 500.
	h := &Handler{
		ParentPath: root,
		User: func(*http.Request) string {
			panic("secret-auth-panic")
		},
	}
	w := httptest.NewRecorder()
	w.Header().Set("Content-Length", "99999")
	h.ServeHTTP(w, httptest.NewRequest("GET", "/basic/trunk/README.txt", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if w.Header().Get("Content-Length") != "" {
		t.Fatalf("staged Content-Length was not cleared: %q", w.Header().Get("Content-Length"))
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "dav: request panic") || strings.Contains(logged, "secret-auth-panic") {
		t.Fatalf("unexpected log output: %q", logged)
	}

	// Committed panic: re-panics with http.ErrAbortHandler without appending HTML.
	logBuf.Reset()
	h2 := &Handler{ParentPath: root}
	rec := httptest.NewRecorder()
	pw := &panickingWriter{ResponseRecorder: rec, panicOnWrite: true}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		h2.ServeHTTP(pw, httptest.NewRequest("GET", "/basic/trunk/README.txt", nil))
	}()
	err, ok := recovered.(error)
	if !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
	}
	if strings.Contains(rec.Body.String(), "<html>") {
		t.Fatalf("committed response must not have HTML error appended: %q", rec.Body.String())
	}
}

func TestDAVSecurityEscapingAndHeaders(t *testing.T) {
	root := fixture(t)
	h := &Handler{ParentPath: root, ListParentPath: true}

	// Untrusted method token must be HTML-escaped in 405/501 HTML responses.
	req := httptest.NewRequest("GET", "/", nil)
	req.Method = "<script>alert(1)</script>"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
	if strings.Contains(w.Body.String(), "<script>") || !strings.Contains(w.Body.String(), "&lt;script&gt;") {
		t.Fatalf("method was not HTML-escaped in body: %q", w.Body.String())
	}

	// Browser file GET sets nosniff and sandbox CSP headers.
	fileResp := httptest.NewRecorder()
	h.ServeHTTP(fileResp, httptest.NewRequest("GET", "/basic/trunk/README.txt", nil))
	if fileResp.Code != http.StatusOK {
		t.Fatalf("file GET status = %d, want 200", fileResp.Code)
	}
	if got := fileResp.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := fileResp.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want sandbox", got)
	}

	// Malformed lock-token characters in MERGE return 400 Bad Request, not 403 Forbidden.
	postReq := httptest.NewRequest("POST", "/basic/!svn/me", strings.NewReader("( create-txn )"))
	postReq.Header.Set("Content-Type", "application/vnd.svn-skel")
	postResp := httptest.NewRecorder()
	h.ServeHTTP(postResp, postReq)
	txnName := postResp.Header().Get("SVN-Txn-Name")
	mergeBody := `<?xml version="1.0" encoding="utf-8"?><D:merge xmlns:D="DAV:" xmlns:S="svn:"><D:source><D:href>/basic/!svn/txn/` + txnName + `</D:href></D:source><S:lock-token-list><S:lock><S:lock-path>trunk/README.txt</S:lock-path><S:lock-token>bad|token</S:lock-token></S:lock></S:lock-token-list></D:merge>`
	mergeResp := httptest.NewRecorder()
	h.ServeHTTP(mergeResp, httptest.NewRequest("MERGE", "/basic", strings.NewReader(mergeBody)))
	if mergeResp.Code != http.StatusBadRequest {
		t.Fatalf("MERGE malformed lock token status = %d, want 400", mergeResp.Code)
	}
}

type recordCaptureHandler struct {
	records []slog.Record
}

func (*recordCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *recordCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestWriteErrorLogsTypedIntegerAttributesOnly(t *testing.T) {
	t.Parallel()
	capture := &recordCaptureHandler{}
	h := &Handler{Logger: slog.New(capture)}
	r := httptest.NewRequest(http.MethodGet, "/basic/missing", nil)
	w := httptest.NewRecorder()
	q := &request{ctx: t.Context(), r: r, w: w}
	h.writeError(w, r, q, davError{status: http.StatusBadRequest, message: "forged\nlevel=ERROR msg=injected"})

	if len(capture.records) != 1 {
		t.Fatalf("captured %d records, want 1", len(capture.records))
	}
	rec := capture.records[0]
	if rec.Level != slog.LevelDebug || rec.Message != "DAV request failed" {
		t.Fatalf("record = (%v, %q), want (DEBUG, %q)", rec.Level, rec.Message, "DAV request failed")
	}
	attrs := make([]slog.Attr, 0, rec.NumAttrs())
	rec.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a)
		return true
	})
	if len(attrs) != 2 {
		t.Fatalf("got %d attrs (%v), want exactly 2 (status, code)", len(attrs), attrs)
	}
	if attrs[0].Key != "status" || attrs[0].Value.Kind() != slog.KindInt64 || attrs[0].Value.Int64() != http.StatusBadRequest {
		t.Fatalf("attr[0] = (%q, %v, %v), want (\"status\", Int64, %d)", attrs[0].Key, attrs[0].Value.Kind(), attrs[0].Value, http.StatusBadRequest)
	}
	if attrs[1].Key != "code" || attrs[1].Value.Kind() != slog.KindInt64 || attrs[1].Value.Int64() != int64(svn.ErrRADAVRequestFailed) {
		t.Fatalf("attr[1] = (%q, %v, %v), want (\"code\", Int64, %d)", attrs[1].Key, attrs[1].Value.Kind(), attrs[1].Value, int64(svn.ErrRADAVRequestFailed))
	}
}

func TestServeHTTPNilGuards(t *testing.T) {
	t.Parallel()
	root := fixture(t)

	// Nil ResponseWriter must return cleanly without panicking.
	(&Handler{ParentPath: root}).ServeHTTP(nil, httptest.NewRequest(http.MethodGet, "/", nil))

	// Nil Handler must answer 500 without panicking inside deferred recoverPanic.
	var nilHandler *Handler
	w := httptest.NewRecorder()
	nilHandler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("nil Handler status = %d, want 500", w.Code)
	}

	h := &Handler{ParentPath: root, MaxRequestSize: 1024}

	// Nil *http.Request must answer 400 Bad Request.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("nil Request status = %d, want 400", w.Code)
	}

	// Request with nil URL must answer 400 Bad Request.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, &http.Request{Method: http.MethodGet})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("nil URL status = %d, want 400", w.Code)
	}

	// Synthetic request with nil Body and MaxRequestSize > 0 must not panic.
	req := httptest.NewRequest(http.MethodOptions, "/basic", nil)
	req.Body = nil
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("nil Body OPTIONS status = %d, want 200", w.Code)
	}

	// Direct request.decode with nil Body must return io.EOF cleanly.
	q := &request{r: &http.Request{Method: "PROPFIND"}, w: httptest.NewRecorder()}
	var dst struct{}
	if err := q.decode(&dst); !errors.Is(err, io.EOF) {
		t.Fatalf("decode(nil Body) = %v, want io.EOF", err)
	}
}

type failingResponseWriter struct {
	header http.Header
	err    error
}

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (*failingResponseWriter) WriteHeader(int) {}

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestStreamingWriteErrorsPassThroughUnwrapped(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("broken pipe")
	fw := &failingResponseWriter{err: sentinel}

	rt := &responseTracker{ResponseWriter: fw}
	if _, err := rt.Write([]byte("x")); err != sentinel { //nolint:errorlint // intentionally asserting zero-alloc direct pass-through identity
		t.Fatalf("responseTracker.Write error = %v (%T), want exact sentinel", err, err)
	}
	if !rt.committed {
		t.Fatal("expected responseTracker.committed == true after Write")
	}

	q := &request{
		r: httptest.NewRequest("REPORT", "/basic", nil),
		w: fw,
	}
	if _, err := q.Write([]byte("<S:report/>")); err != sentinel { //nolint:errorlint // intentionally asserting zero-alloc direct pass-through identity
		t.Fatalf("request.Write error = %v (%T), want exact sentinel", err, err)
	}
	if !q.started {
		t.Fatal("expected request.started == true after Write")
	}
}

type stubTxnRoot struct{ fs.TxnRoot }

func TestWriteErrorCopyNilTxnGuard(t *testing.T) {
	t.Parallel()
	h := &Handler{}
	r := httptest.NewRequest("COPY", "/basic/trunk", nil)
	w := httptest.NewRecorder()
	// Non-nil tree with nil txn must not panic on q.txn.Name() when formatting COPY ErrFSNotFound.
	q := &request{ctx: t.Context(), r: r, w: w, tree: stubTxnRoot{}}
	h.writeError(w, r, q, svn.ErrFSNotFound)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}
