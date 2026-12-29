package dav

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestHEADHeaderParityGetDeltaCleanFailureAndTypedNilWriter(t *testing.T) {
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
	if err = root.MakeFile(ctx, "/readme.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/readme.txt", strings.NewReader("hello $Id$\n")); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/readme.txt", svnprops.Keywords, []byte("Id")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{RootPath: repoDir, MountPath: "/svn"}

	// 1. Typed-nil http.ResponseWriter returns cleanly without panicking inside recoverPanic.
	var typedNilRec *httptest.ResponseRecorder
	var rwIface http.ResponseWriter = typedNilRec
	h.ServeHTTP(rwIface, httptest.NewRequestWithContext(ctx, http.MethodGet, "/svn/readme.txt", nil))

	// 2. RFC 9110 §9.3.2: HEAD on text/* returns 200 OK with the exact same Vary header as GET.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/svn/readme.txt", nil))
	headRec := httptest.NewRecorder()
	h.ServeHTTP(headRec, httptest.NewRequestWithContext(ctx, http.MethodHead, "/svn/readme.txt", nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /svn/readme.txt = (status=%d, len=%d), want (200, 0)", headRec.Code, headRec.Body.Len())
	}
	if headRec.Header().Get("Vary") != getRec.Header().Get("Vary") || headRec.Header().Get("Vary") == "" {
		t.Fatalf("HEAD Vary = %q, GET Vary = %q (want matching non-empty Vary)", headRec.Header().Get("Vary"), getRec.Header().Get("Vary"))
	}

	// HEAD with ?kw=1 also commits 200 OK cleanly with empty body and matching Vary header.
	headKW := httptest.NewRecorder()
	h.ServeHTTP(headKW, httptest.NewRequestWithContext(ctx, http.MethodHead, "/svn/readme.txt?kw=1", nil))
	if headKW.Code != http.StatusOK || headKW.Body.Len() != 0 {
		t.Fatalf("HEAD ?kw=1 = (status=%d, len=%d), want (200, 0)", headKW.Code, headKW.Body.Len())
	}
	if headKW.Header().Get("Vary") != getRec.Header().Get("Vary") {
		t.Fatalf("HEAD ?kw=1 Vary = %q, want %q", headKW.Header().Get("Vary"), getRec.Header().Get("Vary"))
	}

	// 3. GET with X-SVN-VR-Base pointing to a missing base resource returns 404 HTML
	// WITHOUT leaking stale X-SVN-VR-Base or svndiff Content-Type headers.
	deltaMiss := httptest.NewRecorder()
	deltaReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/svn/readme.txt", nil)
	deltaReq.Header.Set(davxml.DeltaBase, "/svn/!svn/rvr/1/nonexistent.txt")
	h.ServeHTTP(deltaMiss, deltaReq)
	if deltaMiss.Code != http.StatusNotFound {
		t.Fatalf("GET missing delta base status = %d, want 404", deltaMiss.Code)
	}
	if got := deltaMiss.Header().Get(davxml.DeltaBase); got != "" {
		t.Fatalf("404 response leaked %s = %q", davxml.DeltaBase, got)
	}
	if ct := deltaMiss.Header().Get("Content-Type"); strings.Contains(ct, "svndiff") {
		t.Fatalf("404 response leaked svndiff Content-Type = %q", ct)
	}

	// 4. PROPFIND requesting only md5-checksum + sha1-checksum on an open HTTPv2 txn file
	// resolves stored FSFS checksums cleanly.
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
	pfBody := `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:" xmlns:V="http://subversion.tigris.org/xmlns/dav/"><D:prop><V:md5-checksum/><V:sha1-checksum/></D:prop></D:propfind>`
	pfRec := httptest.NewRecorder()
	pfReq := httptest.NewRequestWithContext(ctx, "PROPFIND", "/svn/!svn/txr/"+txnName+"/readme.txt", strings.NewReader(pfBody))
	pfReq.Header.Set("Depth", "0")
	h.ServeHTTP(pfRec, pfReq)
	if pfRec.Code != http.StatusMultiStatus {
		t.Fatalf("txn checksum PROPFIND status = %d, want 207 (%s)", pfRec.Code, pfRec.Body.String())
	}
	var ms struct {
		Responses []struct {
			Propstats []struct {
				Status string `xml:"status"`
				Prop   struct {
					MD5  string `xml:"http://subversion.tigris.org/xmlns/dav/ md5-checksum"`
					SHA1 string `xml:"http://subversion.tigris.org/xmlns/dav/ sha1-checksum"`
				} `xml:"prop"`
			} `xml:"propstat"`
		} `xml:"response"`
	}
	if err = xml.Unmarshal(pfRec.Body.Bytes(), &ms); err != nil {
		t.Fatalf("unmarshal txn checksum PROPFIND XML: %v (%s)", err, pfRec.Body.String())
	}
	md5Sum := md5.Sum([]byte("hello $Id$\n"))
	sha1Sum := sha1.Sum([]byte("hello $Id$\n"))
	wantMD5 := hex.EncodeToString(md5Sum[:])
	wantSHA1 := hex.EncodeToString(sha1Sum[:])
	var gotMD5, gotSHA1 string
	for _, resp := range ms.Responses {
		for _, ps := range resp.Propstats {
			if !strings.Contains(ps.Status, "200 OK") {
				t.Fatalf("unexpected non-200 propstat %q in txn checksum PROPFIND (%s)", ps.Status, pfRec.Body.String())
			}
			if ps.Prop.MD5 != "" {
				gotMD5 = ps.Prop.MD5
			}
			if ps.Prop.SHA1 != "" {
				gotSHA1 = ps.Prop.SHA1
			}
		}
	}
	if gotMD5 != wantMD5 || gotSHA1 != wantSHA1 {
		t.Fatalf("txn checksum PROPFIND digests = (md5=%q, sha1=%q), want (%q, %q)", gotMD5, gotSHA1, wantMD5, wantSHA1)
	}
}

func TestLowercaseUsernameAndPublicURIZeroAlloc(t *testing.T) {
	policy := &AccessPolicy{Lowercase: true}
	if got := policy.username("Alice_1"); got != "alice_1" {
		t.Fatalf("username(Alice_1) = %q, want alice_1", got)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if got := policy.username("alice_1"); got != "alice_1" {
			t.Fatal(got)
		}
	}); allocs != 0 {
		t.Fatalf("AccessPolicy.username(lowercase) allocs/op = %v, want 0", allocs)
	}

	if got := publicURI("dir/a b"); got != "dir/a%20b" {
		t.Fatalf("publicURI(dir/a b) = %q, want dir/a%%20b", got)
	}
	if got := publicURI("dir/a\xc3\xa9"); got != "dir/a%c3%a9" {
		t.Fatalf("publicURI(UTF-8) = %q, want lowercase hex dir/a%%c3%%a9", got)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if got := publicURI("trunk/pkg/handler.go"); got != "trunk/pkg/handler.go" {
			t.Fatal(got)
		}
	}); allocs != 0 {
		t.Fatalf("publicURI(unescaped) allocs/op = %v, want 0", allocs)
	}

	// diffVersion honors multi-line Accept-Encoding/Accept headers, rejects
	// out-of-range/NaN/Inf quality weights, and allocates 0 bytes.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/svn/readme.txt", nil)
	req.Header.Add("Accept-Encoding", "gzip, svndiff1;q=0.8")
	req.Header.Add("Accept-Encoding", "svndiff2;q=Inf, svndiff;q=-0.5, svndiff2;q=0.9")
	q := &request{r: req, resource: resource{rev: 7}}
	if got := q.diffVersion(); got != 2 {
		t.Fatalf("diffVersion(multi-header) = %d, want 2", got)
	}
	reqInf := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/svn/readme.txt", nil)
	reqInf.Header.Add("Accept-Encoding", "svndiff1;q=0.5, svndiff2;q=Inf, svndiff2;q=2.0, svndiff2;q=NaN, svndiff2;q=+0.9, svndiff2;q=9e-1, svndiff2;q=0.1234, svndiff2;q=1.0000000000000001")
	if got := (&request{r: reqInf}).diffVersion(); got != 1 {
		t.Fatalf("diffVersion(reject non-RFC9110 qvalues) = %d, want 1", got)
	}
	reqEdge := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/svn/readme.txt", nil)
	reqEdge.Header.Add("Accept-Encoding", "svndiff1;q=0.999, svndiff2;q=1.000")
	if got := (&request{r: reqEdge}).diffVersion(); got != 2 {
		t.Fatalf("diffVersion(valid RFC9110 q=1.000 vs 0.999) = %d, want 2", got)
	}

	// refineDAVErrorMessage handles typed-nil *svn.Error without panicking.
	var typedNilSVNErr *svn.Error
	var errIface error = typedNilSVNErr
	st, msg := refineDAVErrorMessage("REPORT", q, errIface, http.StatusInternalServerError, svn.ErrFSNoSuchRevision, "fallback")
	if st != http.StatusInternalServerError || msg != "No such revision 7" {
		t.Fatalf("refineDAVErrorMessage(typed-nil) = (%d, %q), want (500, 'No such revision 7')", st, msg)
	}
	st2, msg2 := refineDAVErrorMessage("REPORT", q, errIface, http.StatusBadRequest, svn.ErrFSPathSyntax, "fallback")
	if st2 != http.StatusBadRequest || msg2 != "fallback" {
		t.Fatalf("refineDAVErrorMessage(REPORT typed-nil) = (%d, %q), want (400, 'fallback')", st2, msg2)
	}

	// OPTIONS/GET/HEAD on nonexistent revisioned special URLs (> youngest)
	// must return 404 with E160006 (matching Apache mod_dav_svn get_resource),
	// whereas existing !svn/rev|bln revisions return 200 on OPTIONS/HEAD and 409 on GET.
	dir := t.TempDir()
	revDir := filepath.Join(dir, "revcheck")
	r, err := repos.Create(t.Context(), revDir, repos.CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	revHandler := &Handler{RootPath: revDir, MountPath: "/revcheck"}
	for _, tc := range []struct {
		method   string
		path     string
		want     int
		wantCode string
	}{
		{http.MethodOptions, "/revcheck/!svn/bln/99", http.StatusNotFound, `errcode="160006"`},
		{http.MethodOptions, "/revcheck/!svn/rev/99", http.StatusNotFound, `errcode="160006"`},
		{http.MethodOptions, "/revcheck/!svn/rvr/99/trunk", http.StatusNotFound, `errcode="160006"`},
		{http.MethodOptions, "/revcheck/!svn/bc/99/trunk", http.StatusNotFound, `errcode="160006"`},
		{http.MethodGet, "/revcheck/!svn/rev/99", http.StatusNotFound, `errcode="160006"`},
		{http.MethodGet, "/revcheck/!svn/bln/99", http.StatusNotFound, `errcode="160006"`},
		{http.MethodHead, "/revcheck/!svn/rev/99", http.StatusNotFound, ""},
		{http.MethodHead, "/revcheck/!svn/bln/99", http.StatusNotFound, ""},
		{http.MethodOptions, "/revcheck/!svn/bln/0", http.StatusOK, ""},
		{http.MethodGet, "/revcheck/!svn/rev/0", http.StatusConflict, ""},
		{http.MethodHead, "/revcheck/!svn/bln/0", http.StatusOK, ""},
		{http.MethodHead, "/revcheck/!svn/rev/0", http.StatusOK, ""},
		{http.MethodHead, "/revcheck/!svn/vcc/default", http.StatusOK, ""},
	} {
		w := httptest.NewRecorder()
		revHandler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Fatalf("%s %s status = %d, want %d (body=%q)", tc.method, tc.path, w.Code, tc.want, w.Body.String())
		}
		if tc.wantCode != "" && !strings.Contains(w.Body.String(), tc.wantCode) {
			t.Fatalf("%s %s body missing %s: %q", tc.method, tc.path, tc.wantCode, w.Body.String())
		}
	}
	for _, immutableHead := range []string{"/revcheck/!svn/rev/0", "/revcheck/!svn/bln/0"} {
		wh := httptest.NewRecorder()
		revHandler.ServeHTTP(wh, httptest.NewRequestWithContext(t.Context(), http.MethodHead, immutableHead, nil))
		if gotCC := wh.Header().Get(headerCacheControl); gotCC != cacheControlImmutable {
			t.Fatalf("HEAD %s Cache-Control = %q, want %q", immutableHead, gotCC, cacheControlImmutable)
		}
	}
}
