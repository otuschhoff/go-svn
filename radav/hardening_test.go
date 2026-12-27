package radav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

type nilDeltaEditor struct{}

func (nilDeltaEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }
func (nilDeltaEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return nilDeltaDir{}, nil
}
func (nilDeltaEditor) CloseEdit(context.Context) error { return nil }
func (nilDeltaEditor) AbortEdit(context.Context) error { return nil }

type nilDeltaDir struct{}

func (nilDeltaDir) DeleteEntry(context.Context, string, svn.Revnum) error { return nil }
func (nilDeltaDir) AddDirectory(context.Context, string, *delta.CopySource) (delta.DirEditor, error) {
	return nilDeltaDir{}, nil
}

func (nilDeltaDir) OpenDirectory(context.Context, string, svn.Revnum) (delta.DirEditor, error) {
	return nilDeltaDir{}, nil
}
func (nilDeltaDir) ChangeProp(context.Context, string, []byte) error { return nil }
func (nilDeltaDir) AbsentDirectory(context.Context, string) error    { return nil }
func (nilDeltaDir) AbsentFile(context.Context, string) error         { return nil }
func (nilDeltaDir) Close(context.Context) error                      { return nil }
func (nilDeltaDir) AddFile(context.Context, string, *delta.CopySource) (delta.FileEditor, error) {
	return nilDeltaFile{}, nil
}

func (nilDeltaDir) OpenFile(context.Context, string, svn.Revnum) (delta.FileEditor, error) {
	return nilDeltaFile{}, nil
}

type nilDeltaFile struct{}

func (nilDeltaFile) ApplyTextDelta(context.Context, *svn.Checksum) (delta.WindowHandler, error) {
	return nil, nil //nolint:nilnil // exercises finishFile nil WindowHandler contract
}
func (nilDeltaFile) ChangeProp(context.Context, string, []byte) error { return nil }
func (nilDeltaFile) Close(context.Context, *svn.Checksum) error       { return nil }

func sessionTransportForTest(t *testing.T) *transport {
	t.Helper()
	tr, err := newTransport(nil, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func newMockDAVSession(t *testing.T, handler http.HandlerFunc) (*Session, *httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "00000000-0000-0000-0000-000000000001")
			w.Header().Set("SVN-Youngest-Rev", "4")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			w.Header().Set("SVN-Rev-Stub", "/repo/!svn/rev")
			w.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			w.Header().Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
			w.Header().Set("SVN-Txn-Stub", "/repo/!svn/txn")
			w.Header().Set("DAV", "1, 2, http://subversion.tigris.org/xmlns/dav/svn/depth, http://subversion.tigris.org/xmlns/dav/svn/mergeinfo, http://subversion.tigris.org/xmlns/dav/svn/atomic-revprops")
			return
		}
		hits.Add(1)
		if handler != nil {
			handler(w, r)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	sess := openTestSession(t, srv.URL+"/repo/trunk")
	t.Cleanup(func() { testutil.Close(t, sess) })
	return sess, srv, &hits
}

func TestSessionPathConfinementRejectsDotDotAndNUL(t *testing.T) {
	ctx := t.Context()
	session, srv, hits := newMockDAVSession(t, nil)

	malicious := []string{
		"..",
		"../secret",
		"sub/../../secret",
		"a/../b",
		".",
		"/README.txt",
		"README.txt/",
		"a//b",
		"README.txt\x00extra",
	}

	for _, bad := range malicious {
		checkBad := func(op string, err error) {
			t.Helper()
			if !errors.Is(err, svn.ErrBadFilename) {
				t.Errorf("%s(%q) = %v, want ErrBadFilename", op, bad, err)
			}
		}
		_, err := session.CheckPath(ctx, bad, 4)
		checkBad("CheckPath", err)
		_, err = session.Stat(ctx, bad, 4)
		checkBad("Stat", err)
		_, _, err = session.GetFile(ctx, bad, 4, &bytes.Buffer{}, true)
		checkBad("GetFile", err)
		_, _, _, err = session.GetDir(ctx, bad, 4, svn.DirentAll)
		checkBad("GetDir", err)
		checkBad("List", session.List(ctx, bad, 4, nil, svn.DepthInfinity, svn.DirentKind, nil))
		checkBad("Log", session.Log(ctx, ra.LogOptions{Paths: []string{bad}, Start: 1, End: 4}, nil))
		_, err = session.GetLocations(ctx, bad, 4, []svn.Revnum{1})
		checkBad("GetLocations", err)
		checkBad("GetLocationSegments", session.GetLocationSegments(ctx, bad, 4, 4, 1, nil))
		checkBad("GetFileRevs", session.GetFileRevs(ctx, bad, 1, 4, false, nil))
		_, err = session.GetDeletedRev(ctx, bad, 1, 4)
		checkBad("GetDeletedRev", err)
		_, err = session.GetMergeinfo(ctx, []string{bad}, 4, mergeinfo.InheritanceExplicit, false)
		checkBad("GetMergeinfo", err)
		_, err = session.GetInheritedProps(ctx, bad, 4)
		checkBad("GetInheritedProps", err)
		_, err = session.GetLock(ctx, bad)
		checkBad("GetLock", err)
		_, err = session.GetLocks(ctx, bad, svn.DepthInfinity)
		checkBad("GetLocks", err)
		checkBad("Lock", session.Lock(ctx, map[string]svn.Revnum{bad: 4}, "", false, nil))
		checkBad("Unlock", session.Unlock(ctx, map[string]string{bad: "opaquelocktoken:1"}, false, nil))
		_, err = session.DoUpdate(ctx, 4, bad, svn.DepthInfinity, false, false, delta.NewTreeBuilder())
		checkBad("DoUpdate", err)
		_, err = session.DoSwitch(ctx, 4, bad, svn.DepthInfinity, srv.URL+"/repo/branches", false, false, delta.NewTreeBuilder())
		checkBad("DoSwitch", err)
		_, err = session.DoStatus(ctx, bad, 4, svn.DepthInfinity, delta.NewTreeBuilder())
		checkBad("DoStatus", err)
		_, err = session.DoDiff(ctx, 4, bad, svn.DepthInfinity, false, false, srv.URL+"/repo/branches", delta.NewTreeBuilder())
		checkBad("DoDiff", err)
		_, err = session.GetCommitEditor(ctx, nil, map[string]string{bad: "opaquelocktoken:1"}, false, nil)
		checkBad("GetCommitEditor", err)

		rep, repErr := session.DoUpdate(ctx, 4, "", svn.DepthEmpty, false, false, delta.NewTreeBuilder())
		if repErr != nil {
			t.Fatal(repErr)
		}
		checkBad("Reporter.SetPath", rep.SetPath(ctx, bad, 4, svn.DepthEmpty, false, ""))
		checkBad("Reporter.LinkPath", rep.LinkPath(ctx, bad, srv.URL+"/repo/trunk", 4, svn.DepthEmpty, false, ""))
		checkBad("Reporter.DeletePath", rep.DeletePath(ctx, bad))
		_ = rep.AbortReport(ctx)
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("invalid paths triggered %d non-OPTIONS HTTP requests, want 0", got)
	}
}

func TestRepositoryRelpathAndCredentialRedaction(t *testing.T) {
	ctx := t.Context()
	session, srv, hits := newMockDAVSession(t, nil)

	const secret = "s3cr3t-radav"
	const qTokenSecret = "qtok-s3cr3t"
	const fragTokenSecret = "ftok-s3cr3t"
	badURLs := []string{
		"http://alice:" + secret + "@evil.invalid/repo/trunk?x=" + qTokenSecret + "#" + fragTokenSecret,
		"http://alice:" + secret + "@example.test/%zz?tok=" + qTokenSecret,
		strings.Replace(srv.URL, "http://", "http://alice:"+secret+"@", 1) + "/repo/trunk",
		strings.Replace(srv.URL, "http://", "http://alice:"+secret+"@", 1) + "/repo/%zz",
		srv.URL + "/repo/%2E%2E/outside",
		srv.URL + "/repo/a/../b",
		srv.URL + "/repo/trunk%00bad",
		srv.URL + "/repo//trunk",
		srv.URL + "/repo/trunk//",
		srv.URL + "/repo/trunk?token=" + qTokenSecret,
		srv.URL + "/repo/trunk?",
		srv.URL + "/repo/trunk#" + fragTokenSecret,
		srv.URL + "/repo/trunk#",
		srv.URL + "/repo#",
		srv.URL + "/repo?",
		srv.URL + "/repo%2Ftrunk",
		srv.URL + "/repo%2ftrunk",
		srv.URL + "/repo/trunk%2Fsub",
		srv.URL + "/repoX/trunk",
	}

	for _, bad := range badURLs {
		for name, err := range map[string]error{
			"Reparent": session.Reparent(ctx, bad),
			"DoSwitch": func() error {
				_, e := session.DoSwitch(ctx, 4, "", svn.DepthEmpty, bad, false, false, delta.NewTreeBuilder())
				return e
			}(),
			"DoDiff": func() error {
				_, e := session.DoDiff(ctx, 4, "", svn.DepthEmpty, false, false, bad, delta.NewTreeBuilder())
				return e
			}(),
			"LinkPath": func() error {
				rep, e := session.DoUpdate(ctx, 4, "", svn.DepthEmpty, false, false, delta.NewTreeBuilder())
				if e != nil {
					return e
				}
				defer func() { _ = rep.AbortReport(ctx) }()
				return rep.LinkPath(ctx, "file.txt", bad, 4, svn.DepthEmpty, false, "")
			}(),
			"copySourceURL": func() error {
				ed := &commitEditor{session: session}
				_, e := ed.copySourceURL(ctx, &delta.CopySource{Path: bad, Rev: 2})
				return e
			}(),
		} {
			if !errors.Is(err, svn.ErrRAIllegalURL) {
				t.Errorf("%s(%q) = %v, want ErrRAIllegalURL", name, bad, err)
			}
			if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), qTokenSecret) || strings.Contains(err.Error(), fragTokenSecret)) {
				t.Errorf("%s(%q) leaked secret in error: %v", name, bad, err)
			}
		}
	}

	// Malformed *url.Error inputs, advertised DAV references, and cross-origin URLs
	// must strip query/fragment secrets and redact userinfo passwords.
	var tr transport
	if err := tr.pinOrigin("http://alice:" + secret + "@evil.invalid/%zz?tok=" + qTokenSecret); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), qTokenSecret) {
		t.Fatalf("pinOrigin malformed URL leaked secret or wrong code: %v", err)
	}
	if _, err := resolveAdvertisedURL(srv.URL+"/repo", "/repo/!svn/rvr?tok="+qTokenSecret+"#"+fragTokenSecret); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), qTokenSecret) || strings.Contains(err.Error(), fragTokenSecret) {
		t.Fatalf("resolveAdvertisedURL leaked query/fragment secret or wrong code: %v", err)
	}
	if _, err := resolveURL("http://alice:"+secret+"@evil.invalid/%zz?tok="+qTokenSecret, "/svn"); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), qTokenSecret) {
		t.Fatalf("resolveURL malformed base leaked secret or wrong code: %v", err)
	}
	if _, err := resolveURL(srv.URL+"/repo", "http://alice:"+secret+"@evil.invalid/%zz?tok="+qTokenSecret); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), qTokenSecret) {
		t.Fatalf("resolveURL malformed ref leaked secret or wrong code: %v", err)
	}
	if _, err := resolveURL(srv.URL+"/repo", "/repo/!svn/rvr#"+fragTokenSecret); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), fragTokenSecret) {
		t.Fatalf("resolveURL fragment leaked secret or wrong code: %v", err)
	}
	if _, err := resolveURL(srv.URL+"/repo", "http://alice:"+secret+"@evil.invalid/svn?tok="+qTokenSecret); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), qTokenSecret) {
		t.Fatalf("resolveURL leaked secret or wrong code: %v", err)
	}
	badLegacy := &Session{url: "http://alice:" + secret + "@evil.invalid/%zz"}
	if _, _, err := badLegacy.legacyAncestor(ctx); !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) {
		t.Fatalf("legacyAncestor malformed URL leaked secret or wrong code: %v", err)
	}
	crossResp, crossErr := session.transport.request(ctx, http.MethodGet, "http://alice:"+secret+"@evil.invalid/svn", nil, nil)
	drainAndClose(crossResp)
	if !errors.Is(crossErr, svn.ErrRAIllegalURL) || strings.Contains(crossErr.Error(), secret) {
		t.Fatalf("pinned transport request leaked secret or wrong code: %v", crossErr)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("rejected URLs triggered %d non-OPTIONS HTTP requests, want 0", got)
	}
}

func TestOpenSessionAnchorValidationAndRelativeStubTrailingSlash(t *testing.T) {
	ctx := t.Context()

	// 1. openSession rejects query, fragment, '..', and mismatched SVN-Repository-Root.
	var rootHeader atomic.Value
	rootHeader.Store("/repo")
	var redirectTarget atomic.Value
	redirectTarget.Store("")

	var optionsHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			optionsHits.Add(1)
		}
		if target := redirectTarget.Load().(string); target != "" && (r.URL.Path == "/redirect-me" || strings.Contains(r.URL.RawPath, "%2E%2E") || strings.Contains(r.URL.Path, "outside")) {
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", rootHeader.Load().(string))
			w.Header().Set("SVN-Repository-UUID", "00000000-0000-0000-0000-000000000001")
			w.Header().Set("SVN-Youngest-Rev", "2")
			// Relative DAV stubs (no leading '/') exercise RFC 3986 resolution against session.url!
			w.Header().Set("SVN-Rev-Root-Stub", "!svn/rvr")
			w.Header().Set("SVN-Rev-Stub", "!svn/rev")
			w.Header().Set("SVN-Me-Resource", "!svn/me")
			w.Header().Set("SVN-Txn-Root-Stub", "!svn/txr")
			w.Header().Set("SVN-Txn-Stub", "!svn/txn")
			w.Header().Set("DAV", "1, 2, http://subversion.tigris.org/xmlns/dav/svn/replay-rev-resource")
			return
		}
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/repo/!svn/rvr/2/readme.txt" || r.URL.Path == "/repo/!svn/rvr/2/trunk/readme.txt"):
			href := "/repo/!svn/rvr/2/readme.txt"
			if r.URL.Path == "/repo/!svn/rvr/2/trunk/readme.txt" {
				href = "/repo/!svn/rvr/2/trunk/readme.txt"
			}
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>`+href+`</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>5</D:getcontentlength><D:version-name>2</D:version-name></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
		case r.Method == "REPORT" && r.URL.Path == "/repo/!svn/me":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:version-name>2</D:version-name></S:dated-rev-report>`)
		case r.Method == http.MethodPost && r.URL.Path == "/repo/!svn/me":
			w.Header().Set("SVN-Txn-Name", "2-1")
			w.WriteHeader(http.StatusCreated)
		case r.Method == "PROPPATCH" && r.URL.Path == "/repo/!svn/txn/2-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/repo/!svn/txn/2-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected HTTP request %s %s (resolved against wrong stub base!)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Even if the server would 301-redirect invalid paths to a clean "/repo/" URL,
	// openSession must reject invalid initial paths BEFORE sending OPTIONS.
	redirectTarget.Store(srv.URL + "/repo/")
	optionsHits.Store(0)
	for _, badOpen := range []string{
		srv.URL + "/repo/trunk?x=1",
		srv.URL + "/repo/trunk?",
		srv.URL + "/repo/trunk#frag",
		srv.URL + "/repo/%2E%2E/outside",
		srv.URL + "/repo/%2e%2e/outside",
		srv.URL + "/repo/%2E/sub",
		srv.URL + "/repo%00bad",
		srv.URL + "/repo//sub",
		srv.URL + "/repo%2Ftrunk",
		srv.URL + "/repo%2ftrunk",
	} {
		parsed := mustURL(t, badOpen)
		if _, _, err := openSession(ctx, parsed, &ra.Callbacks{}); !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Errorf("openSession(%q) = %v, want ErrRAIllegalURL", badOpen, err)
		}
	}
	if got := optionsHits.Load(); got != 0 {
		t.Fatalf("invalid initial URLs sent %d OPTIONS requests, want 0", got)
	}
	redirectTarget.Store("")
	if _, _, err := ra.Open(ctx, srv.URL+"/repo/trunk#", nil); !errors.Is(err, svn.ErrRAIllegalURL) {
		t.Errorf("ra.Open(trailing '#') = %v, want ErrRAIllegalURL", err)
	}

	// Mismatched SVN-Repository-Root (/other vs /repo/trunk) must fail at open time.
	rootHeader.Store("/other")
	if _, _, misErr := openSession(ctx, mustURL(t, srv.URL+"/repo/trunk"), &ra.Callbacks{}); !errors.Is(misErr, svn.ErrRAIllegalURL) {
		t.Fatalf("mismatched SVN-Repository-Root openSession = %v, want ErrRAIllegalURL", misErr)
	}
	// When OPTIONS omits SVN-Repository-Root (empty header, HTTPv1 fallback to session.url),
	// parent '..', '.', '//' or NUL segments in the URL must still be rejected.
	rootHeader.Store("")
	for _, badOmittedRoot := range []string{
		srv.URL + "/repo/%2E%2E/outside",
		srv.URL + "/repo/%2E/sub",
		srv.URL + "/repo%00bad",
		srv.URL + "/repo//sub",
		srv.URL + "/repo%2Ftrunk",
		srv.URL + "/repo%2ftrunk",
	} {
		if _, _, omitErr := openSession(ctx, mustURL(t, badOmittedRoot), &ra.Callbacks{}); !errors.Is(omitErr, svn.ErrRAIllegalURL) {
			t.Errorf("omitted SVN-Repository-Root openSession(%q) = %v, want ErrRAIllegalURL", badOmittedRoot, omitErr)
		}
	}
	// A server advertising '..' (escaped or unescaped), '.', '//', '?', '#',
	// '%2f', or NUL inside SVN-Repository-Root itself must fail closed before
	// ResolveReference can collapse '..' into '/outside'.
	for _, badRootHdr := range []string{
		"/repo/../outside",
		"/repo/%2E%2E/outside",
		"/repo/./outside",
		"/outside?x=1",
		"/outside?",
		"/outside#",
		"/outside//sub",
		"/outside%2fsub",
	} {
		rootHeader.Store(badRootHdr)
		if _, _, badRootErr := openSession(ctx, mustURL(t, srv.URL+"/outside/trunk"), &ra.Callbacks{}); !errors.Is(badRootErr, svn.ErrRAIllegalURL) {
			t.Errorf("SVN-Repository-Root=%q openSession = %v, want ErrRAIllegalURL", badRootHdr, badRootErr)
		}
	}
	rootHeader.Store("/repo")
	// Direct repositoryRelpath must also reject query/fragment/userinfo on RepositoryRoot.
	for _, badStoredRoot := range []string{
		srv.URL + "/repo?x=1",
		srv.URL + "/repo?",
		srv.URL + "/repo#",
		strings.Replace(srv.URL, "http://", "http://alice:pw@", 1) + "/repo",
	} {
		corruptRootSess := &Session{info: ServerInfo{RepositoryRoot: badStoredRoot}}
		if _, relErr := corruptRootSess.repositoryRelpath(srv.URL + "/repo/trunk"); !errors.Is(relErr, svn.ErrRAIllegalURL) {
			t.Errorf("repositoryRelpath with RepositoryRoot=%q = %v, want ErrRAIllegalURL", badStoredRoot, relErr)
		}
	}

	// 301 discovery redirects to URLs with '?', '#', '..', '.', '//', or NUL
	// (escaped or unescaped) must not be followed into a session, AND relocation
	// diagnostics must strip query/fragment secrets and redact userinfo passwords.
	const redirQuerySecret = "q-s3cr3t-tok"
	const redirFragSecret = "f-s3cr3t-tok"
	const redirPassSecret = "p-s3cr3t-pw"
	for _, badRedirect := range []string{
		srv.URL + "/repo/trunk?token=" + redirQuerySecret + "#" + redirFragSecret,
		"/repo?token=" + redirQuerySecret,
		"https://" + redirPassSecret + "@other.example/repo",
		"//" + redirPassSecret + "@other.example/repo",
		"https://alice:" + redirPassSecret + "@other.example/repo?sig=" + redirQuerySecret + "#" + redirFragSecret,
		"https://alice:" + redirPassSecret + "@other.example/%zz?token=" + redirQuerySecret + "#" + redirFragSecret,
		"http:/alice:" + redirPassSecret + "@other.example/repo?token=" + redirQuerySecret,
		"http:alice:" + redirPassSecret + "@other.example/repo#" + redirFragSecret,
		"http:///alice:" + redirPassSecret + "@other.example/repo?token=" + redirQuerySecret,
		"https://alice:p@" + redirPassSecret + "?tail@other.example/%zz?token=" + redirQuerySecret,
		"https://alice:p@" + redirPassSecret + "/part%zz?tail@other.example/repo",
		"https://alice:p@" + redirPassSecret + "/part%zz#tail@other.example/repo",
		"https://alice:987654?rest@" + redirPassSecret + ".example/repo",
		srv.URL + "/repo/trunk?",
		srv.URL + "/repo/trunk#",
		srv.URL + "/repo/%2E%2E/outside",
		"/repo/../outside",
		"../repo",
		"/repo//trunk",
		"/repo%2Ftrunk",
		"/repo%2ftrunk",
		"/repo%00bad",
	} {
		redirectTarget.Store(badRedirect)
		for _, cb := range []*ra.Callbacks{{}, {HTTP: &http.Client{}}} {
			_, _, redirErr := openSession(ctx, mustURL(t, srv.URL+"/redirect-me"), cb)
			if !errors.Is(redirErr, svn.ErrRADAVRelocated) {
				t.Errorf("redirect to %q = %v, want ErrRADAVRelocated", badRedirect, redirErr)
			}
			if redirErr != nil && (strings.Contains(redirErr.Error(), redirQuerySecret) || strings.Contains(redirErr.Error(), redirFragSecret) || strings.Contains(redirErr.Error(), redirPassSecret) || strings.Contains(redirErr.Error(), "987654")) {
				t.Errorf("redirect to %q leaked secret in error: %v", badRedirect, redirErr)
			}
			for unwrapped := errors.Unwrap(redirErr); unwrapped != nil; unwrapped = errors.Unwrap(unwrapped) {
				if strings.Contains(unwrapped.Error(), redirQuerySecret) || strings.Contains(unwrapped.Error(), redirFragSecret) || strings.Contains(unwrapped.Error(), redirPassSecret) || strings.Contains(unwrapped.Error(), "987654") {
					t.Errorf("redirect to %q leaked secret in unwrapped error chain: %v", badRedirect, unwrapped)
				}
			}
		}
	}
	// Malformed request URL passed directly to transport.request must also sanitize secrets.
	badReqResp, badReqErr := sessionTransportForTest(t).request(ctx, http.MethodGet, "https://alice:"+redirPassSecret+"@other.example/%zz?token="+redirQuerySecret, nil, nil)
	drainAndClose(badReqResp)
	if !errors.Is(badReqErr, svn.ErrRADAVCreatingRequest) || strings.Contains(badReqErr.Error(), redirPassSecret) || strings.Contains(badReqErr.Error(), redirQuerySecret) {
		t.Fatalf("malformed transport.request leaked secret or wrong code: %v", badReqErr)
	}
	// Temporary redirects (302/307) in statusError must also sanitize Location.
	tempResp := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": []string{"https://alice:" + redirPassSecret + "@other.example/moved?token=" + redirQuerySecret + "#" + redirFragSecret}},
	}
	tempErr := statusError(tempResp)
	if tempErr.Code != svn.ErrRADAVRelocated || strings.Contains(tempErr.Message, redirPassSecret) || strings.Contains(tempErr.Message, redirQuerySecret) || strings.Contains(tempErr.Message, redirFragSecret) || !strings.Contains(tempErr.Message, "https://alice:xxxxx@other.example/moved") {
		t.Fatalf("temporary redirect statusError = %q", tempErr.Message)
	}
	// Permanent and temporary redirect diagnostics (301/302/303/307/308), DAV
	// reference/href validators, and confinement errors must also redact
	// username-only bearer tokens ("https://token@host/...").
	for _, statusCode := range []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		bearerResp := &http.Response{
			StatusCode: statusCode,
			Header:     http.Header{"Location": []string{"https://" + redirPassSecret + "@other.example/repo"}},
		}
		bearerErr := statusError(bearerResp)
		if bearerErr.Code != svn.ErrRADAVRelocated || strings.Contains(bearerErr.Message, redirPassSecret) || !strings.Contains(bearerErr.Message, "'<redacted>'") {
			t.Fatalf("statusError(%d, bearer Location) = %q, want redacted relocation", statusCode, bearerErr.Message)
		}
	}
	if _, advErr := resolveAdvertisedURL(srv.URL+"/repo", "https://"+redirPassSecret+"@other.example/repo"); !errors.Is(advErr, svn.ErrRAIllegalURL) || strings.Contains(advErr.Error(), redirPassSecret) {
		t.Fatalf("resolveAdvertisedURL(bearer) = %v", advErr)
	}
	if _, resErr := resolveURL(srv.URL+"/repo", "https://"+redirPassSecret+"@other.example/repo"); !errors.Is(resErr, svn.ErrRAIllegalURL) || strings.Contains(resErr.Error(), redirPassSecret) {
		t.Fatalf("resolveURL(bearer) = %v", resErr)
	}
	if _, _, childErr := extractDirChildName("https://"+redirPassSecret+"@other.example/repo/child", "https://example.test", "/repo"); childErr == nil || strings.Contains(childErr.Error(), redirPassSecret) {
		t.Fatalf("extractDirChildName(bearer) = %v", childErr)
	}
	if confBearerErr := illegalRepositoryURL("https://" + redirPassSecret + "@other.example/repo"); !errors.Is(confBearerErr, svn.ErrRAIllegalURL) || strings.Contains(confBearerErr.Error(), redirPassSecret) {
		t.Fatalf("illegalRepositoryURL(bearer) = %v", confBearerErr)
	}
	pinnedTr := sessionTransportForTest(t)
	if pinErr := pinnedTr.pinOrigin("https://example.test/repo"); pinErr != nil {
		t.Fatal(pinErr)
	}
	bearerCrossResp, bearerCrossErr := pinnedTr.request(ctx, http.MethodGet, "https://"+redirPassSecret+"@other.example/repo", nil, nil)
	drainAndClose(bearerCrossResp)
	if !errors.Is(bearerCrossErr, svn.ErrRAIllegalURL) || strings.Contains(bearerCrossErr.Error(), redirPassSecret) {
		t.Fatalf("transport.request(bearer) = %v", bearerCrossErr)
	}
	// Whereas a clean 301 discovery redirect ("/redirect-me" -> "/repo/") still succeeds!
	redirectTarget.Store("/repo/")
	cleanRedirSess, correctedURL, redirOK := openSession(ctx, mustURL(t, srv.URL+"/redirect-me"), &ra.Callbacks{})
	if redirOK != nil || correctedURL != srv.URL+"/repo/" {
		t.Fatalf("clean 301 redirect = (%q, %v), want (%q, nil)", correctedURL, redirOK, srv.URL+"/repo/")
	}
	testutil.Close(t, cleanRedirSess)
	redirectTarget.Store("")

	// 2. Reparenting from "/repo/" to "/repo/trunk/" MUST preserve the trailing
	// slash AND keep relative stubs ("!svn/rvr", "!svn/me", "!svn/txr", "!svn/txn")
	// anchored at "/repo/!svn/..." (never "/repo/trunk/!svn/...").
	rawSess, _, err := openSession(ctx, mustURL(t, srv.URL+"/repo/"), &ra.Callbacks{})
	if err != nil {
		t.Fatalf("openSession(/repo/): %v", err)
	}
	defer testutil.Close(t, rawSess)
	sess := rawSess.(*Session)

	if err = sess.Reparent(ctx, srv.URL+"/repo/trunk/"); err != nil {
		t.Fatalf("Reparent(/repo/trunk/): %v", err)
	}
	if sess.URL() != srv.URL+"/repo/trunk/" {
		t.Fatalf("URL after Reparent(/repo/trunk/) = %q, want trailing slash preserved", sess.URL())
	}
	entry, err := sess.Stat(ctx, "readme.txt", 2)
	if err != nil || entry == nil || entry.Kind != svn.NodeFile {
		t.Fatalf("Stat with relative !svn/rvr stub after Reparent(/repo/trunk/) = (%+v, %v)", entry, err)
	}
	if datedRev, datedErr := sess.DatedRevision(ctx, time.Now()); datedErr != nil || datedRev != 2 {
		t.Fatalf("DatedRevision with relative !svn/me stub after Reparent(/repo/trunk/) = (%d, %v)", datedRev, datedErr)
	}
	commitEd, err := sess.GetCommitEditor(ctx, svn.Props{"svn:log": []byte("msg")}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootEd, err := commitEd.OpenRoot(ctx, 2)
	if err != nil {
		t.Fatalf("OpenRoot with relative !svn/me stub after Reparent(/repo/trunk/): %v", err)
	}
	_ = rootEd.Close(ctx)
	if err = commitEd.AbortEdit(ctx); err != nil {
		t.Fatalf("AbortEdit with relative !svn/txn stub: %v", err)
	}

	// 3. Propagate invalid sessionAnchor errors instead of falling back to root "".
	sess.url = srv.URL + "/outside"
	if _, statErr := sess.Stat(ctx, "readme.txt", 2); !errors.Is(statErr, svn.ErrRAIllegalURL) {
		t.Errorf("Stat with corrupted session.url = %v, want ErrRAIllegalURL", statErr)
	}
	if _, lockErr := sess.GetLocks(ctx, "", svn.DepthEmpty); !errors.Is(lockErr, svn.ErrRAIllegalURL) {
		t.Errorf("GetLocks with corrupted session.url = %v, want ErrRAIllegalURL", lockErr)
	}
	if _, _, repErr := sess.replayRequest(ctx, 2, 0, true, true); !errors.Is(repErr, svn.ErrRAIllegalURL) {
		t.Errorf("replayRequest with corrupted session.url = %v, want ErrRAIllegalURL", repErr)
	}
	badCommit, err := sess.GetCommitEditor(ctx, nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, openErr := badCommit.OpenRoot(ctx, 2); !errors.Is(openErr, svn.ErrRAIllegalURL) {
		t.Errorf("OpenRoot with corrupted session.url = %v, want ErrRAIllegalURL", openErr)
	}
}

func TestHostileServerReportAndNopEditorStatusSafety(t *testing.T) {
	ctx := t.Context()
	var reportXML atomic.Value
	session, srv, _ := newMockDAVSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "REPORT" {
			w.Header().Set("Content-Type", contentXML)
			_, _ = io.WriteString(w, reportXML.Load().(string))
			return
		}
		if r.Method == "MERGE" {
			w.Header().Set("Content-Type", contentXML)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><D:merge-response xmlns:D="DAV:"><D:updated-set><D:response><D:propstat><D:status>HTTP/1.1 200 OK</D:status><D:prop><D:version-name>-1</D:version-name></D:prop></D:propstat></D:response></D:updated-set></D:merge-response>`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	for _, payload := range []string{
		`<S:update-report xmlns:S="svn:"><S:open-directory rev="1"><S:add-file name=".."/></S:open-directory></S:update-report>`,
		`<S:update-report xmlns:S="svn:"><S:open-directory rev="1"><S:add-file name="ok" copyfrom-path="/../etc/passwd" copyfrom-rev="1"/></S:open-directory></S:update-report>`,
		`<S:update-report xmlns:S="svn:"><S:open-directory rev="1"><S:add-directory name="ok" copyfrom-path="/trunk/a/../b" copyfrom-rev="1"/></S:open-directory></S:update-report>`,
	} {
		reportXML.Store(payload)
		rep, err := session.DoUpdate(ctx, 4, "", svn.DepthInfinity, true, false, delta.NewTreeBuilder())
		if err != nil {
			t.Fatal(err)
		}
		if err := rep.SetPath(ctx, "", 1, svn.DepthInfinity, false, ""); err != nil {
			t.Fatal(err)
		}
		if err := rep.FinishReport(ctx); !errors.Is(err, svn.ErrRADAVMalformedData) {
			t.Fatalf("FinishReport(%s) = %v, want ErrRADAVMalformedData", payload, err)
		}
	}

	// Skelta DoStatus / DoDiff(textDeltas=false) with an editor returning (nil, nil)
	// from ApplyTextDelta must not panic in finishFile.
	reportXML.Store(`<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1"><S:add-file name="added.txt"><D:checked-in><D:href>/repo/!svn/rvr/4/trunk/added.txt</D:href></D:checked-in></S:add-file></S:open-directory></S:update-report>`)
	statusRep, err := session.DoStatus(ctx, "", 4, svn.DepthInfinity, nilDeltaEditor{})
	if err != nil {
		t.Fatal(err)
	}
	if setErr := statusRep.SetPath(ctx, "", 1, svn.DepthInfinity, false, ""); setErr != nil {
		t.Fatal(setErr)
	}
	if finErr := statusRep.FinishReport(ctx); finErr != nil {
		t.Fatalf("DoStatus with nilDeltaEditor failed: %v", finErr)
	}

	diffRep, err := session.DoDiff(ctx, 4, "", svn.DepthInfinity, false, false, srv.URL+"/repo/trunk", nilDeltaEditor{})
	if err != nil {
		t.Fatal(err)
	}
	if setErr := diffRep.SetPath(ctx, "", 1, svn.DepthInfinity, false, ""); setErr != nil {
		t.Fatal(setErr)
	}
	if finErr := diffRep.FinishReport(ctx); finErr != nil {
		t.Fatalf("DoDiff(textDeltas=false) with nilDeltaEditor failed: %v", finErr)
	}

	// Negative version-name in MERGE response must fail with ErrRADAVMalformedData.
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0"?><D:merge-response xmlns:D="DAV:"><D:updated-set><D:response><D:propstat><D:status>HTTP/1.1 200 OK</D:status><D:prop><D:version-name>-5</D:version-name></D:prop></D:propstat></D:response></D:updated-set></D:merge-response>`)),
	}
	if _, err := parseMergeResponse(resp, srv.URL+"/repo"); !errors.Is(err, svn.ErrRADAVMalformedData) {
		t.Fatalf("negative MERGE version-name = %v, want ErrRADAVMalformedData", err)
	}
}

func TestGetDirBoundedInitialCapacityAndLargeDirectory(t *testing.T) {
	ctx := t.Context()
	var mode atomic.Int32
	session, _, _ := newMockDAVSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		if mode.Load() == 0 {
			// 2,000 empty <D:response/> elements (> maxInitialGetDirCap) must fail
			// cleanly on the first child without huge upfront slice allocation.
			_, _ = io.WriteString(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`+strings.Repeat(`<D:response/>`, 2000)+`</D:multistatus>`)
			return
		}
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
		b.WriteString(propResponseXML(r.URL.Path, `<D:resourcetype><D:collection/></D:resourcetype>`))
		for i := range maxInitialGetDirCap + 44 {
			childHref := r.URL.Path + "/item-" + strconv.Itoa(i)
			b.WriteString(propResponseXML(childHref, `<D:resourcetype/><D:getcontentlength>3</D:getcontentlength><D:version-name>4</D:version-name>`))
		}
		b.WriteString(`</D:multistatus>`)
		_, _ = io.WriteString(w, b.String())
	})

	if _, _, _, err := session.GetDir(ctx, "", 4, svn.DirentAll); !errors.Is(err, svn.ErrRADAVMalformedData) {
		t.Fatalf("GetDir empty <D:response/> flood = %v, want ErrRADAVMalformedData", err)
	}

	mode.Store(1)
	entries, rev, _, err := session.GetDir(ctx, "", 4, svn.DirentAll)
	if err != nil || rev != 4 || len(entries) != maxInitialGetDirCap+44 {
		t.Fatalf("GetDir > maxInitialGetDirCap = (len=%d, rev=%d, err=%v), want len=%d", len(entries), rev, err, maxInitialGetDirCap+44)
	}
}

func TestGetDirAndListRejectUnsafePropfindChildHrefs(t *testing.T) {
	ctx := t.Context()
	var childHref atomic.Value
	session, srv, _ := newMockDAVSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		selfXML := propResponseXML(r.URL.Path, `<D:resourcetype><D:collection/></D:resourcetype><D:version-name>4</D:version-name>`)
		if r.Header.Get("Depth") == "0" {
			_, _ = io.WriteString(w, multistatusXML(selfXML))
			return
		}
		childXML := propResponseXML(childHref.Load().(string), `<D:resourcetype><D:collection/></D:resourcetype><D:version-name>4</D:version-name>`)
		_, _ = io.WriteString(w, multistatusXML(selfXML+childXML))
	})

	const secret = "href-s3cr3t"
	for _, unsafeHref := range []string{
		"",
		"/",
		"/repo/!svn/rvr/4/trunk/.",
		"/repo/!svn/rvr/4/trunk/%2e",
		"/repo/!svn/rvr/4/trunk/..",
		"/repo/!svn/rvr/4/trunk/%2e%2e",
		"/repo/!svn/rvr/4/trunk/bad%00name",
		"/repo/!svn/rvr/4/trunk/sub%2fname",
		"/repo/!svn/rvr/4/trunk/sub%2Fname",
		"/repo/!svn/rvr/4/trunk/a/b",
		"/repo/!svn/rvr/4/other/sibling",
		"http://other.example/repo/!svn/rvr/4/trunk/file.txt",
		"//other.example/repo/!svn/rvr/4/trunk/file.txt",
		strings.Replace(srv.URL, "http://", "https://", 1) + "/repo/!svn/rvr/4/trunk/file.txt",
		strings.Replace(srv.URL, "http://", "http://alice:"+secret+"@", 1) + "/repo/!svn/rvr/4/trunk/file.txt",
		"/repo/!svn/rvr/4/trunk/file.txt?q=" + secret,
		"/repo/!svn/rvr/4/trunk/file.txt#" + secret,
		"http://evil.invalid/%zz",
	} {
		childHref.Store(unsafeHref)
		_, _, _, dirErr := session.GetDir(ctx, "", 4, svn.DirentAll)
		if !errors.Is(dirErr, svn.ErrRADAVMalformedData) {
			t.Errorf("GetDir(href=%q) = %v, want ErrRADAVMalformedData", unsafeHref, dirErr)
		}
		if dirErr != nil && strings.Contains(dirErr.Error(), secret) {
			t.Errorf("GetDir(href=%q) leaked secret: %v", unsafeHref, dirErr)
		}
		if listErr := session.List(ctx, "", 4, nil, svn.DepthInfinity, svn.DirentKind, nil); !errors.Is(listErr, svn.ErrRADAVMalformedData) {
			t.Errorf("List(href=%q) = %v, want ErrRADAVMalformedData (no recursion loop)", unsafeHref, listErr)
		}
	}

	// Both absolute-path hrefs (with spaces/trailing slash) and same-origin
	// absolute-URI hrefs must succeed.
	for _, validHref := range []string{
		"/repo/!svn/rvr/4/trunk/my%20dir/",
		srv.URL + "/repo/!svn/rvr/4/trunk/my%20dir/",
	} {
		childHref.Store(validHref)
		entries, _, _, err := session.GetDir(ctx, "", 4, svn.DirentAll)
		if err != nil || len(entries) != 1 || entries[0].Path != "my dir" || entries[0].Kind != svn.NodeDir {
			t.Fatalf("GetDir(%q) = (%+v, %v), want [\"my dir\" dir]", validHref, entries, err)
		}
	}
}

func TestPropertyNameBoundsAndInvalidInheritance(t *testing.T) {
	ctx := t.Context()
	session, _, hits := newMockDAVSession(t, nil)

	if _, err := session.GetMergeinfo(ctx, []string{"README.txt"}, 4, mergeinfo.Inheritance(99), false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("out-of-range mergeinfo.Inheritance = %v, want ErrIncorrectParams", err)
	}
	if err := session.List(ctx, "", 4, nil, svn.DepthExclude, svn.DirentKind, nil); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("List(DepthExclude) = %v, want ErrReposBadArgs", err)
	}

	for _, badProp := range []string{
		"",
		"foo/bar",
		"svn:",
		"svn:1bad",
		"svn:-bad",
		"svn:.bad",
		"svn:·bad",
		"1start",
		"-start",
		".start",
		"·bad",
		"a<b>",
		"a\x00b",
		"bad\xffutf8",
		"a" + strings.Repeat(":", 170000),
		strings.Repeat("a", davxml.MaxPropertyTagRawBytes),
	} {
		if _, err := propertyUpdateXML(svn.Props{badProp: []byte("v")}, nil); !errors.Is(err, svn.ErrBadPropertyValue) {
			t.Errorf("propertyUpdateXML(%q) = %v, want ErrBadPropertyValue", badProp, err)
		}
		if err := session.ChangeRevProp(ctx, 4, badProp, []byte("v"), nil, true); badProp != "" && !errors.Is(err, svn.ErrBadPropertyValue) {
			t.Errorf("ChangeRevProp(%q) = %v, want ErrBadPropertyValue", badProp, err)
		}
		for _, createWithProps := range []bool{false, true} {
			commitSess := &Session{
				info: ServerInfo{
					MeResource:     "http://example.test/repo/!svn/me",
					TxnRootStub:    "http://example.test/repo/!svn/txr",
					TxnStub:        "http://example.test/repo/!svn/txn",
					SupportedPosts: map[string]bool{"create-txn-with-props": createWithProps},
				},
			}
			_, commitErr := commitSess.GetCommitEditor(ctx, svn.Props{badProp: []byte("v")}, nil, false, nil)
			wantReject := !createWithProps || badProp == "" || strings.IndexByte(badProp, 0) >= 0
			if wantReject && !errors.Is(commitErr, svn.ErrBadPropertyValue) {
				t.Errorf("GetCommitEditor(withProps=%v, %q) = %v, want ErrBadPropertyValue", createWithProps, badProp, commitErr)
			}
			if !wantReject && commitErr != nil {
				t.Errorf("GetCommitEditor(withProps=true, skel %q) = %v, want nil", badProp, commitErr)
			}
		}
		dir := &commitDir{properties: make(svn.Props)}
		if err := dir.ChangeProp(ctx, badProp, []byte("v")); !errors.Is(err, svn.ErrBadPropertyValue) {
			t.Errorf("commitDir.ChangeProp(%q) = %v, want ErrBadPropertyValue", badProp, err)
		}
		file := &commitFile{properties: make(svn.Props)}
		if err := file.ChangeProp(ctx, badProp, []byte("v")); !errors.Is(err, svn.ErrBadPropertyValue) {
			t.Errorf("commitFile.ChangeProp(%q) = %v, want ErrBadPropertyValue", badProp, err)
		}
	}

	// Valid Subversion multi-colon and Unicode property names (including
	// "foo::bar", "foo:1bar", ":lead", "trail:", "svn::bar", "svn:foo:1bar",
	// and "über:1café") must pass client validation and round-trip through
	// propertyUpdateXML + PropertyDecoder.
	for _, goodProp := range []string{
		"über",
		"über:café",
		"über:1café",
		"svn:über",
		"svn:über:café",
		"custom:multi:part",
		"foo::bar",
		"foo:1bar",
		"foo:-bar",
		"foo:.bar",
		":lead",
		"trail:",
		"svn::bar",
		"svn:foo::bar",
		"svn:foo:1bar",
	} {
		dir := &commitDir{properties: make(svn.Props)}
		if err := dir.ChangeProp(ctx, goodProp, []byte("val")); err != nil {
			t.Fatalf("commitDir.ChangeProp(%q) = %v, want nil", goodProp, err)
		}
		file := &commitFile{properties: make(svn.Props)}
		if err := file.ChangeProp(ctx, goodProp, []byte("val")); err != nil {
			t.Fatalf("commitFile.ChangeProp(%q) = %v, want nil", goodProp, err)
		}
		xmlBody, err := propertyUpdateXML(svn.Props{goodProp: []byte("val")}, nil)
		if err != nil {
			t.Fatalf("propertyUpdateXML(%q) = %v, want nil", goodProp, err)
		}
		var doc struct {
			Prop struct {
				Items []struct {
					XMLName xml.Name
					Text    string `xml:",chardata"`
				} `xml:",any"`
			} `xml:"set>prop"`
		}
		if decErr := davxml.PropertyDecoder(xmlBody).Decode(&doc); decErr != nil || len(doc.Prop.Items) != 1 || davxml.PropertyName(doc.Prop.Items[0].XMLName) != goodProp {
			t.Fatalf("round-trip propertyUpdateXML(%q): err=%v items=%+v", goodProp, decErr, doc.Prop.Items)
		}
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("validation failures triggered %d HTTP requests, want 0", got)
	}
	if confErr := illegalRepositoryURL("https://alice:s3cr3t@example.test/outside?tok=q"); !errors.Is(confErr, svn.ErrRAIllegalURL) ||
		!strings.Contains(confErr.Error(), "is invalid or outside the repository") ||
		strings.Contains(confErr.Error(), "s3cr3t") || strings.Contains(confErr.Error(), "tok=") {
		t.Fatalf("illegalRepositoryURL diagnostic = %q", confErr.Error())
	}
}

func TestNilReceiversAndContextsPanicSafety(t *testing.T) {
	ctx := t.Context()
	var nilSession *Session
	emptySession := &Session{}

	if nilSession.URL() != "" || nilSession.RedirectedURL() != "" {
		t.Fatal("nil session accessors returned non-empty string")
	}
	if err := nilSession.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	if err := emptySession.Close(); err != nil {
		t.Fatalf("empty Close = %v", err)
	}

	if err := nilSession.Reparent(ctx, "http://example.test/repo"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil Reparent = %v", err)
	}
	if _, err := nilSession.RepositoryRoot(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil RepositoryRoot = %v", err)
	}
	if _, err := nilSession.UUID(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil UUID = %v", err)
	}
	if _, err := nilSession.HasCapability(ctx, ra.CapabilityDepth); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil HasCapability = %v", err)
	}

	for _, s := range []*Session{nilSession, emptySession} {
		if _, err := s.LatestRevision(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("LatestRevision = %v", err)
		}
		if _, err := s.DatedRevision(ctx, time.Now()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("DatedRevision = %v", err)
		}
		if _, err := s.RevProps(ctx, 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("RevProps = %v", err)
		}
		if err := s.ChangeRevProp(ctx, 1, "svn:log", []byte("x"), nil, true); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("ChangeRevProp = %v", err)
		}
		if _, err := s.CheckPath(ctx, "", 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("CheckPath = %v", err)
		}
		if _, err := s.Stat(ctx, "", 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Stat = %v", err)
		}
		if _, _, err := s.GetFile(ctx, "", 1, nil, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetFile = %v", err)
		}
		if _, _, _, err := s.GetDir(ctx, "", 1, 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetDir = %v", err)
		}
		if err := s.List(ctx, "", 1, nil, svn.DepthEmpty, 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("List = %v", err)
		}
		if err := s.Log(ctx, ra.LogOptions{}, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Log = %v", err)
		}
		if _, err := s.GetLocations(ctx, "", 1, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocations = %v", err)
		}
		if err := s.GetLocationSegments(ctx, "", 1, 1, 1, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocationSegments = %v", err)
		}
		if err := s.GetFileRevs(ctx, "", 1, 1, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetFileRevs = %v", err)
		}
		if _, err := s.GetDeletedRev(ctx, "", 1, 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetDeletedRev = %v", err)
		}
		if _, err := s.GetMergeinfo(ctx, nil, 1, mergeinfo.InheritanceExplicit, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetMergeinfo = %v", err)
		}
		if _, err := s.GetInheritedProps(ctx, "", 1); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetInheritedProps = %v", err)
		}
		if _, err := s.GetLocks(ctx, "", svn.DepthEmpty); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("GetLocks = %v", err)
		}
		if err := s.Lock(ctx, nil, "", false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Lock = %v", err)
		}
		if err := s.Unlock(ctx, nil, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Unlock = %v", err)
		}
		if err := s.Replay(ctx, 1, 0, false, nilDeltaEditor{}); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("Replay = %v", err)
		}
		if err := s.ReplayRange(ctx, 1, 1, 0, false,
			func(svn.Revnum, svn.Props) (delta.Editor, error) { return nilDeltaEditor{}, nil },
			func(svn.Revnum, svn.Props, delta.Editor) error { return nil },
		); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Errorf("ReplayRange = %v", err)
		}
	}
	if _, err := nilSession.DoUpdate(ctx, 1, "", svn.DepthEmpty, false, false, nilDeltaEditor{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil DoUpdate = %v", err)
	}
	if _, err := nilSession.GetCommitEditor(ctx, nil, nil, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil GetCommitEditor = %v", err)
	}
	if emptyRep, err := emptySession.DoUpdate(ctx, 1, "", svn.DepthEmpty, false, false, nilDeltaEditor{}); err != nil {
		t.Errorf("empty DoUpdate = %v", err)
	} else if finishErr := emptyRep.FinishReport(ctx); !errors.Is(finishErr, svn.ErrIncorrectParams) {
		t.Errorf("empty FinishReport = %v, want ErrIncorrectParams", finishErr)
	}
	if _, err := emptySession.GetCommitEditor(ctx, nil, nil, false, nil); !errors.Is(err, svn.ErrUnsupportedFeature) {
		t.Errorf("empty GetCommitEditor = %v, want ErrUnsupportedFeature", err)
	}

	var nilRep *updateReporter
	if err := nilRep.SetPath(ctx, "", 1, svn.DepthEmpty, false, ""); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil SetPath = %v", err)
	}
	if err := nilRep.LinkPath(ctx, "a", "http://example.test/repo/a", 1, svn.DepthEmpty, false, ""); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil LinkPath = %v", err)
	}
	if err := nilRep.DeletePath(ctx, "a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil DeletePath = %v", err)
	}
	if err := nilRep.AbortReport(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil AbortReport = %v", err)
	}
	if err := nilRep.FinishReport(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil FinishReport = %v", err)
	}

	var nilEditor *commitEditor
	if err := nilEditor.AbortEdit(ctx); err != nil {
		t.Errorf("nil AbortEdit = %v", err)
	}
	if err := nilEditor.CloseEdit(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil CloseEdit = %v", err)
	}
	var nilDir *commitDir
	if err := nilDir.Close(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil commitDir.Close = %v", err)
	}
	var nilFile *commitFile
	if err := nilFile.Close(ctx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Errorf("nil commitFile.Close = %v", err)
	}
	var nilDelta *commitDelta
	if err := nilDelta.Window(nil); err == nil {
		t.Error("nil commitDelta.Window succeeded")
	}
	if err := nilDelta.Close(); err == nil {
		t.Error("nil commitDelta.Close succeeded")
	}

	live, _, _ := newMockDAVSession(t, nil)
	if rev, ctxErr := live.LatestRevision(nil); ctxErr != nil || rev != 4 { //nolint:staticcheck // intentionally testing graceful nil context normalization
		t.Fatalf("LatestRevision(nil) = (%d, %v), want (4, nil)", rev, ctxErr)
	}
	rep, err := live.DoUpdate(nil, 4, "", svn.DepthEmpty, false, false, nilDeltaEditor{}) //nolint:staticcheck // intentionally testing graceful nil context normalization
	if err != nil {
		t.Fatal(err)
	}
	if ctxErr := rep.SetPath(nil, "", 1, svn.DepthEmpty, false, ""); ctxErr != nil { //nolint:staticcheck // intentionally testing graceful nil context normalization
		t.Fatalf("SetPath(nil) = %v, want nil", ctxErr)
	}
	_ = rep.AbortReport(nil) //nolint:staticcheck // intentionally testing graceful nil context normalization
}
