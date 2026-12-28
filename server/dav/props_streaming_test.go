package dav

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestPropfindDepth1StreamsValidMultistatusAndPreservesErrors(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	h := &Handler{ParentPath: root}

	// Depth:1 on a non-empty collection streams valid multistatus XML with parent + children.
	req := httptest.NewRequest("PROPFIND", "/basic/trunk", strings.NewReader(`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`))
	req.Header.Set(davxml.Depth, "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND Depth:1 status = %d, want 207", w.Code)
	}
	var ms struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Href string `xml:"DAV: href"`
		} `xml:"DAV: response"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &ms); err != nil {
		t.Fatalf("invalid multistatus XML: %v\n%s", err, w.Body.String())
	}
	if len(ms.Responses) < 2 {
		t.Fatalf("expected parent + children responses, got %d: %+v", len(ms.Responses), ms.Responses)
	}
	if w.Header().Get("Content-Length") != "" {
		t.Fatalf("expected non-empty Depth:1 PROPFIND to stream without Content-Length, got %q", w.Header().Get("Content-Length"))
	}

	// Depth:1 on an empty collection stays buffered with an exact Content-Length.
	emptyParent := t.TempDir()
	emptyRepo, err := repos.Create(t.Context(), filepath.Join(emptyParent, "empty"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = emptyRepo.Close() }()
	hEmpty := &Handler{ParentPath: emptyParent}
	reqEmpty := httptest.NewRequest("PROPFIND", "/empty", nil)
	reqEmpty.Header.Set(davxml.Depth, "1")
	wEmpty := httptest.NewRecorder()
	hEmpty.ServeHTTP(wEmpty, reqEmpty)
	if wEmpty.Code != http.StatusMultiStatus {
		t.Fatalf("empty Depth:1 PROPFIND status = %d, want 207", wEmpty.Code)
	}
	if got := wEmpty.Header().Get("Content-Length"); got != strconv.Itoa(wEmpty.Body.Len()) {
		t.Fatalf("empty Depth:1 Content-Length = %q, want %d", got, wEmpty.Body.Len())
	}

	// Depth:0 on a single resource preserves exact Content-Length.
	req0 := httptest.NewRequest("PROPFIND", "/basic/trunk", nil)
	req0.Header.Set(davxml.Depth, "0")
	w0 := httptest.NewRecorder()
	h.ServeHTTP(w0, req0)
	if w0.Code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND Depth:0 status = %d, want 207", w0.Code)
	}
	if w0.Header().Get("Content-Length") == "" {
		t.Fatal("expected Content-Length header on Depth:0 PROPFIND")
	}

	// Depth:1 on a missing path must fail with 404 BEFORE committing 207.
	req404 := httptest.NewRequest("PROPFIND", "/basic/no-such-dir", nil)
	req404.Header.Set(davxml.Depth, "1")
	w404 := httptest.NewRecorder()
	h.ServeHTTP(w404, req404)
	if w404.Code != http.StatusNotFound {
		t.Fatalf("PROPFIND Depth:1 missing path status = %d, want 404", w404.Code)
	}
}

func TestDecodePropertiesNilBodySafe(t *testing.T) {
	t.Parallel()
	q := &request{r: &http.Request{Method: "PROPFIND"}, w: httptest.NewRecorder()}
	var f find
	if err := q.decodeProperties(&f); !errors.Is(err, io.EOF) {
		t.Fatalf("decodeProperties(nil Body) = %v, want io.EOF", err)
	}
}

func TestGetDirStreamingHTMLXMLHeadAndCancellation(t *testing.T) {
	t.Parallel()
	root := fixture(t)

	// HTML directory listing with signature and Cache-Control: max-age=0.
	h := &Handler{ParentPath: root}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/basic/trunk/?p=4", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("HTML dir GET status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != cacheControlDynamic {
		t.Fatalf("dir Cache-Control = %q, want %q", got, cacheControlDynamic)
	}
	if !strings.Contains(w.Body.String(), "README.txt?p=4") || !strings.Contains(w.Body.String(), apacheServerVersion) {
		t.Fatalf("unexpected HTML dir body: %q", w.Body.String())
	}

	// HEAD on directory returns 200 with empty body and Content-Type set.
	wh := httptest.NewRecorder()
	h.ServeHTTP(wh, httptest.NewRequest(http.MethodHead, "/basic/trunk/", nil))
	if wh.Code != http.StatusOK || wh.Body.Len() != 0 || !strings.HasPrefix(wh.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("HEAD dir = (%d, %q, len=%d)", wh.Code, wh.Header().Get("Content-Type"), wh.Body.Len())
	}

	// XSLT XML directory listing.
	hx := &Handler{ParentPath: root, IndexXSLT: "/svnindex.xsl", HideSignature: true}
	wx := httptest.NewRecorder()
	hx.ServeHTTP(wx, httptest.NewRequest(http.MethodGet, "/basic/trunk/", nil))
	if wx.Code != http.StatusOK || wx.Header().Get("Content-Type") != "text/xml" {
		t.Fatalf("XML dir GET = (%d, %q)", wx.Code, wx.Header().Get("Content-Type"))
	}
	if !strings.Contains(wx.Body.String(), `<svn version="`+apacheServerVersion+`"`) || !strings.Contains(wx.Body.String(), `name="README.txt"`) {
		t.Fatalf("unexpected XML dir body: %q", wx.Body.String())
	}

	// Immutable file GET sets 7-day Cache-Control.
	wf := httptest.NewRecorder()
	h.ServeHTTP(wf, httptest.NewRequest(http.MethodGet, "/basic/trunk/README.txt?p=4", nil))
	if wf.Code != http.StatusOK || wf.Header().Get("Cache-Control") != cacheControlImmutable {
		t.Fatalf("pegged file GET = (%d, Cache-Control=%q), want (200, %q)", wf.Code, wf.Header().Get("Cache-Control"), cacheControlImmutable)
	}

	// Canceled context stops writeHTMLIndex and writeXMLIndex immediately during iteration.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	q := &request{ctx: canceled, repo: "basic", indexXSLT: "/svnindex.xsl", resource: resource{name: "trunk", rev: 4}}
	children := []svn.Dirent{{Path: "a", Kind: svn.NodeFile}, {Path: "b", Kind: svn.NodeFile}}
	bw := bufio.NewWriter(io.Discard)
	if err := q.writeHTMLIndex(bw, children, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeHTMLIndex(canceled) = %v, want context.Canceled", err)
	}
	if err := q.writeXMLIndex(bw, children, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeXMLIndex(canceled) = %v, want context.Canceled", err)
	}
}

func TestGetDirLargeDirectoryStreamsWithoutContentLength(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	parent := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(parent, "many"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()
	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const count = maxBufferedDirEntries + 6
	for i := range count {
		if err = root.MakeFile(ctx, "/f"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{ParentPath: parent}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/many/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("large dir GET status = %d, want 200", w.Code)
	}
	if w.Header().Get("Content-Length") != "" {
		t.Fatalf("expected streamed large dir response without Content-Length, got %q", w.Header().Get("Content-Length"))
	}
	body := w.Body.String()
	if !strings.Contains(body, `href="f0"`) || !strings.Contains(body, `href="f`+strconv.Itoa(count-1)+`"`) {
		t.Fatalf("missing expected entries in streamed dir listing (len=%d)", len(body))
	}
}

func TestPropfindDepth1CommitsChildLockHeadersBeforeWriteHeader(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	parent := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(parent, "locks"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/dir/a.txt", "/dir/b.txt", "/dir/c.txt"} {
		if err = root.MakeFile(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	lockCtx := fsaccess.WithLockTarget(ctx, fsaccess.LockTarget{Revision: svn.InvalidRevnum})
	lockA, err := repo.Lock(lockCtx, "/dir/a.txt", fsaccess.NewLockToken(), "alice", "first lock", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	lockB, err := repo.Lock(lockCtx, "/dir/b.txt", fsaccess.NewLockToken(), "bob", "second lock", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	wantCreation := svn.FormatDate(lockB.CreationDate)

	h := &Handler{ParentPath: parent}

	// Verify via ResponseRecorder.Result().Header (which snapshots headers at WriteHeader(207) time).
	for _, tc := range []struct {
		name      string
		body      string
		wantOwner string
		wantDate  string
	}{
		{
			name:      "allprop",
			body:      `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`,
			wantOwner: "bob",
			wantDate:  wantCreation,
		},
		{
			name:      "explicit-lockdiscovery",
			body:      `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>`,
			wantOwner: "bob",
			wantDate:  wantCreation,
		},
		{
			name:      "non-lock-prop",
			body:      `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`,
			wantOwner: "",
			wantDate:  "",
		},
	} {
		req := httptest.NewRequest("PROPFIND", "/locks/dir", strings.NewReader(tc.body))
		req.Header.Set(davxml.Depth, "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		res := w.Result()
		_ = res.Body.Close()
		if res.StatusCode != http.StatusMultiStatus {
			t.Fatalf("%s: status = %d, want 207", tc.name, res.StatusCode)
		}
		if got := res.Header.Get(davxml.LockOwner); got != tc.wantOwner {
			t.Fatalf("%s: committed %s = %q, want %q", tc.name, davxml.LockOwner, got, tc.wantOwner)
		}
		if got := res.Header.Get(davxml.CreationDate); got != tc.wantDate {
			t.Fatalf("%s: committed %s = %q, want %q", tc.name, davxml.CreationDate, got, tc.wantDate)
		}
		if tc.wantOwner != "" {
			xmlBody := w.Body.String()
			if !strings.Contains(xmlBody, lockA.Token) || !strings.Contains(xmlBody, lockB.Token) {
				t.Fatalf("%s: expected both lock tokens in multistatus body:\n%s", tc.name, xmlBody)
			}
		}
	}

	// Verify over a real net/http wire round-trip as well.
	srv := httptest.NewServer(h)
	defer srv.Close()
	wireReq, err := http.NewRequestWithContext(ctx, "PROPFIND", srv.URL+"/locks/dir", strings.NewReader(`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:lockdiscovery/></D:prop></D:propfind>`))
	if err != nil {
		t.Fatal(err)
	}
	wireReq.Header.Set(davxml.Depth, "1")
	wireResp, err := srv.Client().Do(wireReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wireResp.Body.Close() }()
	if wireResp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("wire status = %d, want 207", wireResp.StatusCode)
	}
	if got := wireResp.Header.Get(davxml.LockOwner); got != "bob" {
		t.Fatalf("wire %s = %q, want \"bob\"", davxml.LockOwner, got)
	}
	if got := wireResp.Header.Get(davxml.CreationDate); got != wantCreation {
		t.Fatalf("wire %s = %q, want %q", davxml.CreationDate, got, wantCreation)
	}
}
