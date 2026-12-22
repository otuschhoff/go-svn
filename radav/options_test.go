package radav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAdvertisedCapabilities(t *testing.T) {
	got := advertisedCapabilities([]string{"depth, /unknown, /svn/replay-rev-resource", " /svn/reverse-file-revs "})
	if len(got) != 2 || !got[ra.CapabilityFileRevsReverse] || !got["replay-rev-resource"] {
		t.Fatalf("unexpected DAV capabilities: %v", got)
	}
	if advertisedCapabilities([]string{"/file-revs-reverse"})[ra.CapabilityFileRevsReverse] {
		t.Fatal("accepted the RA capability name instead of the DAV token")
	}
}

func TestOpenDiscoversRedirectedRepository(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/repo" {
			http.Redirect(writer, request, "/repo/", http.StatusMovedPermanently)
			return
		}
		if request.Method != "OPTIONS" || request.Header.Get("User-Agent") != userAgent {
			t.Fatalf("request=%s user-agent=%q", request.Method, request.Header.Get("User-Agent"))
		}
		body, _ := io.ReadAll(request.Body)
		if !strings.Contains(string(body), "activity-collection-set") {
			t.Fatalf("body=%q", body)
		}
		writer.Header().Set("SVN-Repository-Root", "/repo/")
		writer.Header().Set("SVN-Repository-UUID", "uuid")
		writer.Header().Set("SVN-Youngest-Rev", "12")
		writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
		writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
		writer.Header().Set("DAV", "1, 2, http://subversion.tigris.org/xmlns/dav/svn/depth, http://subversion.tigris.org/xmlns/dav/svn/mergeinfo, http://subversion.tigris.org/xmlns/dav/svn/svndiff2")
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	session, corrected, err := openSession(context.Background(), mustURL(t, server.URL+"/repo"), &ra.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if corrected != server.URL+"/repo/" || session.URL() != corrected {
		t.Fatalf("corrected=%q session=%q", corrected, session.URL())
	}
	if root, _ := session.RepositoryRoot(context.Background()); root != server.URL+"/repo/" {
		t.Fatalf("root=%q", root)
	}
	if uuid, _ := session.UUID(context.Background()); uuid != "uuid" {
		t.Fatalf("uuid=%q", uuid)
	}
	if revision, _ := session.LatestRevision(context.Background()); revision != 12 {
		t.Fatalf("revision=%d", revision)
	}
	if capable, _ := session.HasCapability(t.Context(), ra.CapabilityCommitRevprops); !capable {
		t.Fatal("missing commit-revprops")
	}
	if capable, _ := session.HasCapability(context.Background(), ra.CapabilityDepth); !capable {
		t.Fatal("depth capability not discovered")
	}
	if capable, _ := session.HasCapability(context.Background(), ra.CapabilitySvndiff2); !capable {
		t.Fatal("svndiff2 capability not discovered")
	}
}

func TestLatestRevisionAfterReparentToForbiddenRoot(t *testing.T) {
	var committed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "OPTIONS" || r.URL.Path != "/repo/public" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("SVN-Repository-Root", "/repo")
		w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
		w.Header().Set("SVN-Youngest-Rev", "1")
		if committed.Load() {
			w.Header().Set("SVN-Youngest-Rev", "2")
		}
	}))
	defer server.Close()

	root := server.URL + "/repo"
	session, _, err := openSession(t.Context(), mustURL(t, root+"/public"), &ra.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	if err := session.Reparent(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	committed.Store(true)
	if head, err := session.LatestRevision(t.Context()); err != nil || head != 2 {
		t.Fatalf("after external commit: %d %v", head, err)
	}
	if session.URL() != root {
		t.Fatalf("editor anchor changed to %q", session.URL())
	}
}

func TestDiscoveryRejectsMalformedYoungestRevision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("SVN-Youngest-Rev", "bad")
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, _, err := openSession(context.Background(), mustURL(t, server.URL), &ra.Callbacks{})
	if !errors.Is(err, svn.ErrRADAVResponseHeaderBadness) {
		t.Fatalf("error=%v", err)
	}
}

func TestResponseErrorUsesSVNCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, `<D:error xmlns:D="DAV:" xmlns:S="svn:"><S:human-readable errcode="160013">missing path</S:human-readable></D:error>`)
	}))
	defer server.Close()
	transport, err := newTransport(nil, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.request(context.Background(), "GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = responseError(response)
	drainAndClose(response)
	if !errors.Is(err, svn.Code(160013)) || !strings.Contains(err.Error(), "missing path") {
		t.Fatalf("error=%v", err)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestOriginPinningAndRelocatedParity(t *testing.T) {
	// 1. Default-port and case normalization in resolveURL, plus fragment/cross-origin rejection.
	resolved, err := resolveURL("http://Example.COM/repo", "http://example.com:80/repo/!svn/me")
	if err != nil || resolved != "http://example.com:80/repo/!svn/me" {
		t.Fatalf("same-origin default port resolveURL = %q, err = %v", resolved, err)
	}
	for _, bad := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"//evil.example/repo",
		"https://example.com/repo",
		"mailto:admin@example.com",
		"/repo#frag",
	} {
		if _, badErr := resolveURL("http://example.com/repo", bad); !errors.Is(badErr, svn.ErrRAIllegalURL) {
			t.Fatalf("resolveURL(%q) err = %v, want ErrRAIllegalURL", bad, badErr)
		}
	}

	// 2. Cross-origin OPTIONS stub header is rejected at session open.
	foreignHit := atomic.Bool{}
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		foreignHit.Store(true)
	}))
	defer foreign.Close()

	badStubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("SVN-Repository-Root", "/repo")
		w.Header().Set("SVN-Me-Resource", foreign.URL+"/!svn/me")
	}))
	defer badStubServer.Close()
	if _, _, openErr := openSession(t.Context(), mustURL(t, badStubServer.URL+"/repo"), &ra.Callbacks{}); !errors.Is(openErr, svn.ErrRAIllegalURL) {
		t.Fatalf("cross-origin OPTIONS stub err = %v, want ErrRAIllegalURL", openErr)
	}

	// 3. Cross-origin PROPFIND VCC <D:href> is rejected without dialing foreign host.
	badPropServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:"><D:response><D:href>/repo</D:href><D:propstat><D:prop><D:version-controlled-configuration><D:href>`+foreign.URL+`/vcc</D:href></D:version-controlled-configuration></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
	}))
	defer badPropServer.Close()
	v1Sess, _, err := openSession(t.Context(), mustURL(t, badPropServer.URL+"/repo"), &ra.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, revErr := v1Sess.LatestRevision(t.Context()); !errors.Is(revErr, svn.ErrRAIllegalURL) || foreignHit.Load() {
		t.Fatalf("cross-origin PROPFIND href err = %v, foreignHit = %v", revErr, foreignHit.Load())
	}

	// 4. Once a session is open, subsequent 301 redirects (even on OPTIONS) are not followed and return ErrRADAVRelocated.
	relocate := atomic.Bool{}
	pinnedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if relocate.Load() {
			http.Redirect(w, r, foreign.URL+"/repo", http.StatusMovedPermanently)
			return
		}
		w.Header().Set("SVN-Repository-Root", "/repo")
		w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
		w.Header().Set("SVN-Youngest-Rev", "5")
	}))
	defer pinnedServer.Close()
	sess, _, err := openSession(t.Context(), mustURL(t, pinnedServer.URL+"/repo"), &ra.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	relocate.Store(true)
	if _, latestErr := sess.LatestRevision(t.Context()); !errors.Is(latestErr, svn.ErrRADAVRelocated) || foreignHit.Load() {
		t.Fatalf("post-open 301 err = %v, foreignHit = %v, want ErrRADAVRelocated", latestErr, foreignHit.Load())
	}
}

func TestReparentSessionAnchorDefaultPortAndHostCase(t *testing.T) {
	for _, tc := range []struct {
		root, reparent, wantAnchor string
	}{
		{"http://example.test/repo", "http://example.test:80/repo/trunk", "trunk"},
		{"http://example.test:80/repo", "HTTP://EXAMPLE.TEST/repo/trunk/sub", "trunk/sub"},
		{"https://example.test/repo", "HTTPS://Example.Test:443/repo/branches/v1", "branches/v1"},
	} {
		s := &Session{
			url:  tc.root,
			info: ServerInfo{RepositoryRoot: tc.root, RevRootStub: "/repo/!svn/rvr"},
		}
		if err := s.Reparent(t.Context(), tc.reparent); err != nil {
			t.Fatalf("Reparent(%q -> %q): %v", tc.root, tc.reparent, err)
		}
		if got := s.sessionAnchor(); got != tc.wantAnchor {
			t.Fatalf("sessionAnchor(%q -> %q) = %q, want %q", tc.root, tc.reparent, got, tc.wantAnchor)
		}
		ed := &commitEditor{session: s}
		copyURL, err := ed.copySourceURL(t.Context(), &delta.CopySource{Path: tc.reparent + "/file.txt", Rev: 3})
		if err != nil {
			t.Fatalf("copySourceURL(%q) err = %v", tc.reparent, err)
		}
		if parsedCopy := mustURL(t, copyURL); parsedCopy.Path != "/repo/!svn/rvr/3/"+tc.wantAnchor+"/file.txt" {
			t.Fatalf("copySourceURL(%q) path = %q", tc.reparent, parsedCopy.Path)
		}
	}

	// End-to-end check: reparenting a live session with uppercase scheme/host preserves trunk anchor on reads & commits.
	var lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			w.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			w.Header().Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
			w.Header().Set("SVN-Txn-Stub", "/repo/!svn/txn")
			w.Header().Set("SVN-Youngest-Rev", "1")
		case http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodGet:
			_, _ = io.WriteString(w, "trunk-data")
		case http.MethodPost:
			w.Header().Set("SVN-Txn-Name", "1-1")
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	live := openTestSession(t, srv.URL+"/repo")
	upperURL := strings.Replace(srv.URL, "http://", "HTTP://", 1) + "/repo/trunk"
	if err := live.Reparent(t.Context(), upperURL); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, _, err := live.GetFile(t.Context(), "readme.txt", 1, &out, false); err != nil {
		t.Fatal(err)
	}
	if lastPath != "/repo/!svn/rvr/1/trunk/readme.txt" {
		t.Fatalf("GetFile path after case-variant Reparent = %q, want /repo/!svn/rvr/1/trunk/readme.txt", lastPath)
	}
	commitEd, err := live.GetCommitEditor(t.Context(), svn.Props{"svn:log": []byte("msg")}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootDir, err := commitEd.OpenRoot(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	f, err := rootDir.AddFile(t.Context(), "new.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	wh, err := f.ApplyTextDelta(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = wh.Close()
	if err := f.Close(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if lastPath != "/repo/!svn/txr/1-1/trunk/new.txt" {
		t.Fatalf("commit PUT path after case-variant Reparent = %q, want /repo/!svn/txr/1-1/trunk/new.txt", lastPath)
	}
	_ = commitEd.AbortEdit(t.Context())
}
