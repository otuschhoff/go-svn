package radav

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestHTTPv1BaselineDiscovery(t *testing.T) {
	var rootPropfinds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case "OPTIONS":
		case "PROPFIND":
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusMultiStatus)
			switch request.URL.Path {
			case "/repo":
				rootPropfinds.Add(1)
				_, _ = io.WriteString(writer, multistatusXML(propResponseXML("/repo", `<D:version-controlled-configuration><D:href>/repo/!svn/vcc/default</D:href></D:version-controlled-configuration><V:repository-uuid>legacy-uuid</V:repository-uuid><V:baseline-relative-path></V:baseline-relative-path>`)))
			case "/repo/!svn/vcc/default":
				if request.Header.Get("Label") == "4" {
					_, _ = io.WriteString(writer, multistatusXML(propResponseXML("/repo/!svn/bln/4", `<D:version-name>4</D:version-name><D:baseline-collection><D:href>/repo/!svn/bc/4/</D:href></D:baseline-collection>`)))
					return
				}
				if request.Header.Get("Label") == "3" {
					_, _ = io.WriteString(writer, multistatusXML(propResponseXML("/repo/!svn/bln/3", `<C:id>three</C:id>`)))
					return
				}
				_, _ = io.WriteString(writer, multistatusXML(propResponseXML(request.URL.Path, `<D:checked-in><D:href>/repo/!svn/bln/4</D:href></D:checked-in>`)))
			case "/repo/!svn/bln/4":
				_, _ = io.WriteString(writer, multistatusXML(propResponseXML(request.URL.Path, `<D:version-name>4</D:version-name><D:baseline-collection><D:href>/repo/!svn/bc/4</D:href></D:baseline-collection>`)))
			case "/repo/!svn/bc/4/file":
				_, _ = io.WriteString(writer, multistatusXML(propResponseXML(request.URL.Path, `<D:resourcetype/><D:version-name>4</D:version-name>`)))
			default:
				t.Fatalf("PROPFIND path=%q", request.URL.Path)
			}
		case "REPORT":
			if request.URL.Path != "/repo" {
				t.Errorf("REPORT %s", request.URL)
			}
			_, _ = io.WriteString(writer, `<editor-report xmlns="svn:"><target-revision rev="3"/></editor-report>`)
		case "GET":
			if request.URL.Path != "/repo/!svn/bc/4/file" {
				t.Fatalf("GET path=%q", request.URL.Path)
			}
			_, _ = io.WriteString(writer, "content")
		default:
			t.Fatalf("method=%s", request.Method)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	ctx := t.Context()
	root, err := session.RepositoryRoot(ctx)
	if err != nil || root != server.URL+"/repo" {
		t.Fatalf("root=%q error=%v", root, err)
	}
	uuid, err := session.UUID(ctx)
	if err != nil || uuid != "legacy-uuid" {
		t.Fatalf("uuid=%q error=%v", uuid, err)
	}
	latest, err := session.LatestRevision(ctx)
	if err != nil || latest != 4 {
		t.Fatalf("latest=%d error=%v", latest, err)
	}
	err = session.ReplayRange(ctx, 3, 3, 0, true, func(_ svn.Revnum, p svn.Props) (delta.Editor, error) {
		if string(p["id"]) != "three" {
			t.Fatalf("labelled revprops: %v", p)
		}
		return delta.Noop(), nil
	}, func(svn.Revnum, svn.Props, delta.Editor) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	revision, _, err := session.GetFile(ctx, "file", svn.InvalidRevnum, &output, false)
	if err != nil || revision != 4 || output.String() != "content" {
		t.Fatalf("revision=%d output=%q error=%v", revision, output.String(), err)
	}
	if got := rootPropfinds.Load(); got != 1 {
		t.Fatalf("HTTPv1 root PROPFIND count = %d, want 1 (cached VCC)", got)
	}
}

func TestHTTPv1SubpathDiscoveryAndHrefConfinement(t *testing.T) {
	t.Parallel()
	var (
		vccHref      atomic.Value
		blnHref      atomic.Value
		bcHref       atomic.Value
		skeltaHref   atomic.Value
		outsideHits  atomic.Int64
		stubOverride atomic.Value
	)
	vccHref.Store("/repo/!svn/vcc/default")
	blnHref.Store("/repo/!svn/bln/4")
	bcHref.Store("/repo/!svn/bc/4/")
	skeltaHref.Store("/repo/!svn/ver/4/trunk/f.txt")
	stubOverride.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			if stub := stubOverride.Load().(string); stub != "" {
				w.Header().Set("SVN-Repository-Root", "/repo")
				w.Header().Set("SVN-Me-Resource", stub)
				w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			}
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/repo") {
			outsideHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", contentXML)
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "/repo/trunk":
				_, _ = io.WriteString(w, multistatusXML(propResponseXML("/repo/trunk",
					`<D:version-controlled-configuration><D:href>`+vccHref.Load().(string)+`</D:href></D:version-controlled-configuration>`+
						`<V:repository-uuid>v1-uuid</V:repository-uuid>`+
						`<V:baseline-relative-path>trunk</V:baseline-relative-path>`)))
			case "/repo/!svn/vcc/default":
				if r.Header.Get("Label") != "" {
					_, _ = io.WriteString(w, multistatusXML(propResponseXML(blnHref.Load().(string),
						`<D:version-name>4</D:version-name><D:baseline-collection><D:href>`+bcHref.Load().(string)+`</D:href></D:baseline-collection>`)))
					return
				}
				_, _ = io.WriteString(w, multistatusXML(propResponseXML(r.URL.Path, `<D:checked-in><D:href>`+blnHref.Load().(string)+`</D:href></D:checked-in>`)))
			case "/repo/!svn/bln/4":
				_, _ = io.WriteString(w, multistatusXML(propResponseXML(r.URL.Path, `<D:version-name>4</D:version-name>`)))
			}
		case "REPORT":
			w.Header().Set("Content-Type", contentXML)
			_, _ = io.WriteString(w, `<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1"><S:add-file name="f.txt"><D:checked-in><D:href>`+skeltaHref.Load().(string)+`</D:href></D:checked-in></S:add-file></S:open-directory></S:update-report>`)
		case http.MethodGet:
			_, _ = io.WriteString(w, "v1-data")
		}
	}))
	defer srv.Close()

	// 1) Advertised HTTPv2 stub escaping SVN-Repository-Root (/repo vs /private) must fail at open time.
	for _, badStub := range []string{"/private/!svn/me", "/repo/../../private"} {
		stubOverride.Store(badStub)
		if _, _, err := openSession(t.Context(), mustURL(t, srv.URL+"/repo/trunk"), &ra.Callbacks{}); !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Fatalf("out-of-root stub %q err = %v, want ErrRAIllegalURL", badStub, err)
		}
	}
	stubOverride.Store("")

	// 2) Valid HTTPv1 subpath session (/repo/trunk -> discovered root /repo) allows /repo/!svn/ver/... skelta GETs,
	//    while rejecting /repo/../../private and /private.
	sess := openTestSession(t, srv.URL+"/repo/trunk")
	ed := &recordingDAVEditor{}
	rep, err := sess.DoUpdate(t.Context(), 4, "", svn.DepthInfinity, false, false, ed)
	if err != nil {
		t.Fatal(err)
	}
	_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
	if finishErr := rep.FinishReport(t.Context()); finishErr != nil {
		t.Fatalf("valid HTTPv1 subpath skelta update failed: %v", finishErr)
	}
	for _, badSkelta := range []string{"/repo/../../private", "/private"} {
		skeltaHref.Store(badSkelta)
		rep, err = sess.DoUpdate(t.Context(), 4, "", svn.DepthInfinity, false, false, &recordingDAVEditor{})
		if err != nil {
			t.Fatal(err)
		}
		_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
		if finishErr := rep.FinishReport(t.Context()); !errors.Is(finishErr, svn.ErrRAIllegalURL) {
			t.Fatalf("HTTPv1 bad skelta %q err = %v, want ErrRAIllegalURL", badSkelta, finishErr)
		}
	}

	// 3) Out-of-collection HTTPv1 VCC, checked-in baseline, and baseline-collection hrefs fail closed.
	for _, badHref := range []string{"/repo/../../private", "/private"} {
		blnHref.Store(badHref)
		if _, revErr := sess.LatestRevision(t.Context()); !errors.Is(revErr, svn.ErrRAIllegalURL) {
			t.Fatalf("HTTPv1 bad checked-in baseline %q err = %v, want ErrRAIllegalURL", badHref, revErr)
		}
		blnHref.Store("/repo/!svn/bln/4")
		bcHref.Store(badHref)
		if _, _, getErr := sess.GetFile(t.Context(), "f.txt", 4, io.Discard, false); !errors.Is(getErr, svn.ErrRAIllegalURL) {
			t.Fatalf("HTTPv1 bad baseline-collection %q err = %v, want ErrRAIllegalURL", badHref, getErr)
		}
		bcHref.Store("/repo/!svn/bc/4/")
		vccHref.Store(badHref)
		badVCCSession := openTestSession(t, srv.URL+"/repo/trunk")
		if _, vccErr := badVCCSession.LatestRevision(t.Context()); !errors.Is(vccErr, svn.ErrRAIllegalURL) {
			t.Fatalf("HTTPv1 bad VCC %q err = %v, want ErrRAIllegalURL", badHref, vccErr)
		}
		vccHref.Store("/repo/!svn/vcc/default")
	}
	if got := outsideHits.Load(); got != 0 {
		t.Fatalf("HTTPv1 confinement allowed %d requests outside /repo", got)
	}

	// 4) Root-mounted ("/") HTTPv1 repository opened both WITHOUT trailing slash
	//    (http://host, parsed.Path == "") and WITH trailing slash (http://host/)
	//    must normalize RepositoryRoot identically without producing "http://host/.".
	rootMountedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodOptions:
		case "PROPFIND":
			w.Header().Set("Content-Type", contentXML)
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "", "/":
				_, _ = io.WriteString(w, multistatusXML(propResponseXML("/",
					`<D:version-controlled-configuration><D:href>/!svn/vcc/default</D:href></D:version-controlled-configuration>`+
						`<V:repository-uuid>root-v1-uuid</V:repository-uuid>`+
						`<V:baseline-relative-path></V:baseline-relative-path>`)))
			case "/!svn/vcc/default":
				_, _ = io.WriteString(w, multistatusXML(propResponseXML(r.URL.Path, `<D:checked-in><D:href>/!svn/bln/7</D:href></D:checked-in>`)))
			case "/!svn/bln/7":
				_, _ = io.WriteString(w, multistatusXML(propResponseXML(r.URL.Path, `<D:version-name>7</D:version-name>`)))
			}
		}
	}))
	defer rootMountedSrv.Close()

	for _, openURL := range []string{rootMountedSrv.URL, rootMountedSrv.URL + "/"} {
		rootSess := openTestSession(t, openURL)
		gotRoot, rootErr := rootSess.RepositoryRoot(t.Context())
		if rootErr != nil || gotRoot != rootMountedSrv.URL {
			t.Fatalf("open(%q) RepositoryRoot = (%q, %v), want (%q, nil)", openURL, gotRoot, rootErr, rootMountedSrv.URL)
		}
		gotRev, revErr := rootSess.LatestRevision(t.Context())
		if revErr != nil || gotRev != 7 {
			t.Fatalf("open(%q) LatestRevision = (%d, %v), want (7, nil)", openURL, gotRev, revErr)
		}
	}
}
