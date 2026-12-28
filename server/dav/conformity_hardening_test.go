package dav

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
)

func TestIfNoneMatchRFC9110Conformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	parent := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(parent, "inm"), repos.CreateOptions{})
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
	if err = root.MakeFile(ctx, "/dir/a,b.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/dir/a,b.txt", strings.NewReader("payload")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{ParentPath: parent}

	// Obtain canonical file ETag ("1//dir/a,b.txt") and weak dir ETag (W/"1//dir").
	wFile := httptest.NewRecorder()
	h.ServeHTTP(wFile, httptest.NewRequest(http.MethodGet, "/inm/dir/a%2Cb.txt", nil))
	if wFile.Code != http.StatusOK {
		t.Fatalf("initial file GET = %d, want 200", wFile.Code)
	}
	fileETag := wFile.Header().Get(headerETag)
	if fileETag != `"1//dir/a,b.txt"` {
		t.Fatalf("unexpected file ETag = %q", fileETag)
	}

	for _, tc := range []struct {
		name       string
		target     string
		headers    []string
		wantStatus int
	}{
		{"wildcard_star", "/inm/dir/a%2Cb.txt", []string{"*"}, http.StatusNotModified},
		{"exact_match", "/inm/dir/a%2Cb.txt", []string{fileETag}, http.StatusNotModified},
		{"weak_client_vs_strong_server", "/inm/dir/a%2Cb.txt", []string{"W/" + fileETag}, http.StatusNotModified},
		{"strong_client_vs_weak_dir", "/inm/dir/", []string{`"1//dir"`}, http.StatusNotModified},
		{"multi_tag_with_embedded_comma", "/inm/dir/a%2Cb.txt", []string{`"0//other", ` + fileETag + `, "2//next"`}, http.StatusNotModified},
		{"second_header_line_matches", "/inm/dir/a%2Cb.txt", []string{`"0//miss"`, "W/" + fileETag}, http.StatusNotModified},
		{"non_matching_etag", "/inm/dir/a%2Cb.txt", []string{`"99//dir/a,b.txt"`}, http.StatusOK},
		{"malformed_unclosed_quote", "/inm/dir/a%2Cb.txt", []string{`"1//dir/a,b.txt`}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			for _, hv := range tc.headers {
				req.Header.Add(headerIfNoneMatch, hv)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (ETag=%q)", rec.Code, tc.wantStatus, rec.Header().Get(headerETag))
			}
			if tc.wantStatus == http.StatusNotModified && rec.Body.Len() != 0 {
				t.Fatalf("304 response must have empty body, got %q", rec.Body.String())
			}
		})
	}
}

func TestHostAuthorityValidationAndParentIndexHead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	parent := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(parent, "kwrepo"), repos.CreateOptions{})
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
	if err = root.MakeDir(ctx, "/sub"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/sub/url.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/sub/url.txt", props.Keywords, []byte("URL")); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/sub/url.txt", strings.NewReader("$URL$\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{ParentPath: parent, ListParentPath: true}

	// HEAD on parentIndex commits explicit 200 OK with empty body.
	wHead := httptest.NewRecorder()
	h.ServeHTTP(wHead, httptest.NewRequest(http.MethodHead, "/", nil))
	resHead := wHead.Result()
	_ = resHead.Body.Close()
	if resHead.StatusCode != http.StatusOK || wHead.Body.Len() != 0 || resHead.Header.Get(httpHeaderContentType) != htmlUTF8Type {
		t.Fatalf("HEAD parentIndex = (%d, %q, body=%d)", resHead.StatusCode, resHead.Header.Get(httpHeaderContentType), wHead.Body.Len())
	}

	// Untrusted or empty Host headers never emit "http:///..." or injected authorities.
	for _, badHost := range []string{"", "evil.example/injected", "user:secret@evil.example", "[1::2::3]"} {
		// 1. Directory trailing-slash redirect falls back to clean relative path.
		reqDir := httptest.NewRequest(http.MethodGet, "/kwrepo/sub", nil)
		reqDir.Host = badHost
		wDir := httptest.NewRecorder()
		h.ServeHTTP(wDir, reqDir)
		if wDir.Code != http.StatusMovedPermanently || wDir.Header().Get(headerLocation) != "/kwrepo/sub/" {
			t.Fatalf("redirectDir(Host=%q) = (%d, Location=%q), want (301, \"/kwrepo/sub/\")", badHost, wDir.Code, wDir.Header().Get(headerLocation))
		}

		// 2. Keyword expansion falls back to localhost instead of empty/injected authority.
		reqKW := httptest.NewRequest(http.MethodGet, "/kwrepo/sub/url.txt?kw=1", nil)
		reqKW.Host = badHost
		wKW := httptest.NewRecorder()
		h.ServeHTTP(wKW, reqKW)
		if wKW.Code != http.StatusOK || !strings.Contains(wKW.Body.String(), "http://localhost/kwrepo/sub/url.txt") {
			t.Fatalf("getExpanded(Host=%q) = (%d, %q), want localhost URL", badHost, wKW.Code, wKW.Body.String())
		}
	}

	// created() with empty/invalid Host emits clean relative Location; valid IPv6 Host emits full URL.
	reqPost := httptest.NewRequest(http.MethodPost, "/kwrepo/!svn/me", strings.NewReader("( create-txn )"))
	reqPost.Header.Set(httpHeaderContentType, svnSkelContentType)
	wPost := httptest.NewRecorder()
	h.ServeHTTP(wPost, reqPost)
	txnID := wPost.Header().Get(headerSVNTxnName)
	if wPost.Code != http.StatusCreated || txnID == "" {
		t.Fatalf("POST /!svn/me = (%d, txn=%q)", wPost.Code, txnID)
	}

	reqMkcolRel := httptest.NewRequest("MKCOL", "/kwrepo/!svn/txr/"+txnID+"/rel-dir", nil)
	reqMkcolRel.Host = "bad/host"
	wMkcolRel := httptest.NewRecorder()
	h.ServeHTTP(wMkcolRel, reqMkcolRel)
	if wMkcolRel.Code != http.StatusCreated || wMkcolRel.Header().Get(headerLocation) != "/kwrepo/!svn/txr/"+txnID+"/rel-dir" {
		t.Fatalf("MKCOL(invalid Host) = (%d, Location=%q)", wMkcolRel.Code, wMkcolRel.Header().Get(headerLocation))
	}

	reqMkcolV6 := httptest.NewRequest("MKCOL", "/kwrepo/!svn/txr/"+txnID+"/v6-dir", nil)
	reqMkcolV6.Host = "[::1]:8080"
	wMkcolV6 := httptest.NewRecorder()
	h.ServeHTTP(wMkcolV6, reqMkcolV6)
	if wMkcolV6.Code != http.StatusCreated || wMkcolV6.Header().Get(headerLocation) != "http://[::1]:8080/kwrepo/!svn/txr/"+txnID+"/v6-dir" {
		t.Fatalf("MKCOL(IPv6 Host) = (%d, Location=%q)", wMkcolV6.Code, wMkcolV6.Header().Get(headerLocation))
	}
}

func TestTxnPropfindDemandChecksumsAndPutStagingCancellation(t *testing.T) {
	t.Parallel()
	root := fixture(t)
	h := &Handler{ParentPath: root}

	reqPost := httptest.NewRequest(http.MethodPost, "/basic/!svn/me", strings.NewReader("( create-txn )"))
	reqPost.Header.Set(httpHeaderContentType, svnSkelContentType)
	wPost := httptest.NewRecorder()
	h.ServeHTTP(wPost, reqPost)
	txnID := wPost.Header().Get(headerSVNTxnName)
	if txnID == "" {
		t.Fatalf("missing SVN-Txn-Name: %d", wPost.Code)
	}

	const content = "staged-transaction-file-body"
	wPut := httptest.NewRecorder()
	h.ServeHTTP(wPut, httptest.NewRequest(http.MethodPut, "/basic/!svn/txr/"+txnID+"/staged.txt", strings.NewReader(content)))
	if wPut.Code != http.StatusCreated {
		t.Fatalf("PUT staged.txt = %d, want 201", wPut.Code)
	}

	// 1. PROPFIND requesting only resourcetype skips reading or hashing file contents.
	reqType := httptest.NewRequest("PROPFIND", "/basic/!svn/txr/"+txnID+"/staged.txt",
		strings.NewReader(`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`))
	reqType.Header.Set(davxml.Depth, "0")
	wType := httptest.NewRecorder()
	h.ServeHTTP(wType, reqType)
	if wType.Code != http.StatusMultiStatus || strings.Contains(wType.Body.String(), "checksum") {
		t.Fatalf("PROPFIND resourcetype = (%d, %s)", wType.Code, wType.Body.String())
	}

	// 2. PROPFIND requesting only getcontentlength measures length without computing MD5/SHA1.
	reqLen := httptest.NewRequest("PROPFIND", "/basic/!svn/txr/"+txnID+"/staged.txt",
		strings.NewReader(`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:getcontentlength/></D:prop></D:propfind>`))
	reqLen.Header.Set(davxml.Depth, "0")
	wLen := httptest.NewRecorder()
	h.ServeHTTP(wLen, reqLen)
	if wLen.Code != http.StatusMultiStatus || !strings.Contains(wLen.Body.String(), ">28</lp1:getcontentlength>") {
		t.Fatalf("PROPFIND getcontentlength = (%d, %s)", wLen.Code, wLen.Body.String())
	}

	// 2. PROPFIND allprop computes exact MD5 and SHA1 digests.
	mdSum := md5.Sum([]byte(content))
	shaSum := sha1.Sum([]byte(content))
	reqAll := httptest.NewRequest("PROPFIND", "/basic/!svn/txr/"+txnID+"/staged.txt", nil)
	reqAll.Header.Set(davxml.Depth, "0")
	wAll := httptest.NewRecorder()
	h.ServeHTTP(wAll, reqAll)
	if wAll.Code != http.StatusMultiStatus ||
		!strings.Contains(wAll.Body.String(), hex.EncodeToString(mdSum[:])) ||
		!strings.Contains(wAll.Body.String(), hex.EncodeToString(shaSum[:])) {
		t.Fatalf("PROPFIND allprop missing expected checksums:\n%s", wAll.Body.String())
	}

	// 3. stagePutPayload propagates canceled contexts directly (Tier 1) and handles nil body.
	var emptyOut bytes.Buffer
	sum, err := stagePutPayload(t.Context(), nil, false, nil, &emptyOut)
	emptyMD5 := md5.Sum(nil)
	if err != nil || sum != hex.EncodeToString(emptyMD5[:]) {
		t.Fatalf("stagePutPayload(nil body) = (%q, %v)", sum, err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = stagePutPayload(canceled, strings.NewReader("abc"), false, nil, &emptyOut); !errors.Is(err, context.Canceled) {
		t.Fatalf("stagePutPayload(canceled) = %v, want context.Canceled", err)
	}
}
